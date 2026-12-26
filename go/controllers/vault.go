package controllers

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"bestgres/access"
	bestgresv1 "bestgres/api/v1"
	"bestgres/vault"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	// vaultPollInterval is how often the operator looks for new passwords
	vaultPollInterval = time.Minute
	// vaultAnswerWait is when to look for the answer to a request
	vaultAnswerWait = 2 * time.Second
	// vaultOutageTolerance is how long Vault may be unreachable before the status shows it
	vaultOutageTolerance = 10 * time.Minute
	// vaultConnectionInterval is how often the connection of the database engine is written again, in case
	// somebody changed it
	vaultConnectionInterval = time.Hour

	vaultRetryInterval    = 30 * time.Second
	vaultMaxRetryInterval = 5 * time.Minute
	vaultJobTimeout       = 30 * time.Second
	vaultMaxJobs          = 32
	// vaultForgetTime is how long answers stay in memory when nobody asks for them
	vaultForgetTime = 2 * time.Hour
	// vaultTokenLifetime is the shortest that Kubernetes allows
	vaultTokenLifetime = 10 * time.Minute
)

//+kubebuilder:rbac:groups=core,resources=serviceaccounts/token,verbs=create,namespace="{{ .Release.Namespace }}"

var errVaultPending = errors.New("waiting for an answer from Vault")

// Vault sends the requests of all clusters to their Vault servers. Reconcilers never wait for a server,
// because one that does not answer would then hold up all other clusters. They get the last answer, and
// come back for the next one.
type Vault struct {
	client.Client

	mu     sync.Mutex
	tasks  map[string]*vaultTask
	logins map[string]*vaultLogin
	jobs   int
	// synchronous is for tests
	synchronous bool
}

// vaultTask is a request and its last answer
type vaultTask struct {
	running, answered bool
	answer            any
	// answeredAt is when the answer came, and err why there is no newer one
	answeredAt, triedAt, usedAt time.Time
	err                         error
	failures                    int
}

type vaultLogin struct {
	mu      sync.Mutex
	client  *vault.Client
	expires time.Time
	usedAt  time.Time
}

// NewVault creates what the reconcilers share. This client creates the tokens to log in with.
func NewVault(c client.Client) *Vault {
	return &Vault{Client: c, tasks: map[string]*vaultTask{}, logins: map[string]*vaultLogin{}}
}

// vaultSession is the access of one cluster
type vaultSession struct {
	vault     *Vault
	spec      *bestgresv1.VaultSpec
	namespace string
	account   string
	ca        []byte
	err       error
}

// vaultAccountName has a dot, so that it is never the ServiceAccount of the pods of a cluster
func vaultAccountName(cluster string) string { return cluster + ".vault" }

func (r *BGClusterReconciler) vaultSession(ctx context.Context, bgCluster *bestgresv1.BGCluster) *vaultSession {
	return newVaultSession(ctx, r.Client, r.Vault, bgCluster.Spec.Vault, bgCluster.Namespace,
		cmp.Or(bgCluster.Labels[bgClusterPartOfLabel], bgCluster.Name))
}

func (r *BGShardedClusterReconciler) vaultSession(ctx context.Context, sharded *bestgresv1.BGShardedCluster) *vaultSession {
	return newVaultSession(ctx, r.Client, r.Vault, sharded.Spec.Vault, sharded.Namespace, sharded.Name)
}

func newVaultSession(ctx context.Context, c client.Client, v *Vault, spec *bestgresv1.VaultSpec, namespace, cluster string) *vaultSession {
	session := &vaultSession{vault: v, spec: spec, namespace: namespace, account: vaultAccountName(cluster)}
	if spec == nil || v == nil {
		session.err = errors.New("spec.vault is not set")
		return session
	}
	configMap := &corev1.ConfigMap{}
	key := cmp.Or(spec.CAConfigMap.Key, "ca.crt")
	if err := c.Get(ctx, client.ObjectKey{Name: spec.CAConfigMap.Name, Namespace: namespace}, configMap); client.IgnoreNotFound(err) != nil {
		session.err = err
	} else if err != nil || configMap.Data[key] == "" {
		session.err = fmt.Errorf("the ConfigMap %s with the CA of Vault does not exist or has no key %q", spec.CAConfigMap.Name, key)
	}
	session.ca = []byte(configMap.Data[key])
	return session
}

// reconcileVaultAccount creates the ServiceAccount that the operator logs in to Vault as
func reconcileVaultAccount(ctx context.Context, c client.Client, scheme *runtime.Scheme, owner client.Object, spec *bestgresv1.VaultSpec) error {
	account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: vaultAccountName(owner.GetName()), Namespace: owner.GetNamespace()}}
	if spec == nil {
		if err := c.Get(ctx, client.ObjectKeyFromObject(account), account); err != nil || !metav1.IsControlledBy(account, owner) {
			return client.IgnoreNotFound(err)
		}
		return client.IgnoreNotFound(c.Delete(ctx, account))
	}
	_, err := controllerutil.CreateOrUpdate(ctx, c, account, func() error {
		account.AutomountServiceAccountToken = ptr.To(false)
		return ctrl.SetControllerReference(owner, account, scheme)
	})
	return err
}

// askVault returns the last answer to a request, and when to ask again. It sends the request if that answer
// is older than maxAge. The key has to name everything that the request depends on.
func askVault[T any](s *vaultSession, key string, maxAge time.Duration, request func(context.Context, *vault.Client) (T, error)) (T, time.Duration, error) {
	var none T
	if s.err != nil {
		return none, vaultRetryInterval, s.err
	}
	answer, wait, err := s.vault.ask(s, s.key()+digest(key), maxAge, func(ctx context.Context, c *vault.Client) (any, error) {
		return request(ctx, c)
	})
	if err != nil {
		return none, wait, err
	}
	return answer.(T), wait, nil
}

// key identifies the login. It has everything that decides what the cluster can see in Vault.
func (s *vaultSession) key() string {
	return digest(s.namespace, s.account, s.spec.Address, s.spec.Namespace, s.spec.AuthMount, s.spec.Role, s.spec.Audience, string(s.ca))
}

// digest is a key for the memory of the operator that does not hold passwords
func digest(parts ...string) string {
	hash := sha256.New()
	for _, part := range parts {
		fmt.Fprintf(hash, "%d:%s", len(part), part)
	}
	return string(hash.Sum(nil))
}

func (v *Vault) ask(s *vaultSession, key string, maxAge time.Duration, request func(context.Context, *vault.Client) (any, error)) (any, time.Duration, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	now := time.Now()
	v.forget(now)
	task := v.tasks[key]
	if task == nil {
		task = &vaultTask{}
		v.tasks[key] = task
	}
	task.usedAt = now

	due := task.answeredAt.Add(maxAge)
	if task.err != nil {
		due = task.triedAt.Add(min(vaultRetryInterval<<min(task.failures-1, 8), vaultMaxRetryInterval))
	}
	if !task.running && !now.Before(due) && v.jobs < vaultMaxJobs {
		task.running = true
		v.jobs++
		run := func() {
			answer, err := v.run(s, request)
			v.mu.Lock()
			defer v.mu.Unlock()
			v.jobs--
			task.running, task.triedAt, task.err = false, time.Now(), err
			if err != nil {
				task.failures++
				return
			}
			task.answer, task.answered, task.answeredAt, task.failures = answer, true, task.triedAt, 0
		}
		if v.synchronous {
			v.mu.Unlock()
			run()
			v.mu.Lock()
			due = task.triedAt.Add(maxAge)
		} else {
			go run()
		}
	}

	wait := max(due.Sub(now), vaultAnswerWait)
	switch {
	case task.err == nil && !task.answered:
		return nil, wait, errVaultPending
	case task.err == nil, task.answered && vault.Unreachable(task.err) && now.Before(task.answeredAt.Add(maxAge+vaultOutageTolerance)):
		return task.answer, wait, nil
	}
	return nil, wait, task.err
}

// run sends a request, and logs in before if necessary
func (v *Vault) run(s *vaultSession, request func(context.Context, *vault.Client) (any, error)) (any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), vaultJobTimeout)
	defer cancel()
	c, fresh, err := v.login(ctx, s)
	if err != nil {
		return nil, err
	}
	answer, err := request(ctx, c)
	if vault.Refused(err) {
		// The token may have been revoked, or be from before a change of its policies
		v.logout(s)
		if !fresh {
			if c, _, err = v.login(ctx, s); err == nil {
				answer, err = request(ctx, c)
			}
		}
	}
	return answer, err
}

func (v *Vault) login(ctx context.Context, s *vaultSession) (c *vault.Client, fresh bool, err error) {
	v.mu.Lock()
	login := v.logins[s.key()]
	if login == nil {
		login = &vaultLogin{}
		v.logins[s.key()] = login
	}
	login.usedAt = time.Now()
	v.mu.Unlock()

	login.mu.Lock()
	defer login.mu.Unlock()
	if login.client != nil && time.Now().Before(login.expires) {
		return login.client, false, nil
	}
	c, err = vault.New(s.spec.Address, s.spec.Namespace, s.ca)
	if err != nil {
		return nil, false, err
	}
	account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: s.account, Namespace: s.namespace}}
	token := &authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{
		Audiences: []string{cmp.Or(s.spec.Audience, "vault")}, ExpirationSeconds: ptr.To(int64(vaultTokenLifetime.Seconds())),
	}}
	if err := v.SubResource("token").Create(ctx, account, token); err != nil {
		return nil, false, fmt.Errorf("creating a token for Vault: %w", err)
	}
	c, lifetime, err := c.Login(ctx, cmp.Or(s.spec.AuthMount, "kubernetes"), s.spec.Role, token.Status.Token)
	if err != nil {
		return nil, false, err
	}
	// Without a lifetime, the token never expires. Logging in again still shows whether it is allowed.
	login.client, login.expires = c, time.Now().Add(min(cmp.Or(lifetime, time.Hour), time.Hour)*2/3)
	return c, true, nil
}

func (v *Vault) logout(s *vaultSession) {
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.logins, s.key())
}

// forget removes what no cluster needs any more
func (v *Vault) forget(now time.Time) {
	for key, task := range v.tasks {
		if !task.running && now.After(task.usedAt.Add(vaultForgetTime)) {
			delete(v.tasks, key)
		}
	}
	for key, login := range v.logins {
		if now.After(login.usedAt.Add(vaultForgetTime)) {
			delete(v.logins, key)
		}
	}
}

// readSecret returns the fields of a secret in a key-value engine
func (s *vaultSession) readSecret(secret bestgresv1.VaultSecret) (map[string]string, time.Duration, error) {
	mount, version := cmp.Or(secret.Mount, "secret"), cmp.Or(secret.Version, 2)
	return askVault(s, fmt.Sprintf("read %d %s %s", version, mount, secret.Path), vaultPollInterval,
		func(ctx context.Context, c *vault.Client) (map[string]string, error) {
			return c.ReadSecret(ctx, mount, secret.Path, version)
		})
}

// readPassword returns a password that the user manages in Vault
func (s *vaultSession) readPassword(password *bestgresv1.VaultPassword) (string, time.Duration, error) {
	fields, wait, err := s.readSecret(password.VaultSecret)
	if err != nil {
		return "", wait, err
	}
	key := cmp.Or(password.Key, "password")
	if fields[key] == "" {
		return "", wait, fmt.Errorf("the secret %s in Vault has no text in %q", password.Path, key)
	}
	return fields[key], wait, nil
}

// readCredentials returns the passwords of the built-in users that are in Vault
func (s *vaultSession) readCredentials(secret bestgresv1.VaultSecret) (map[string][]byte, time.Duration, error) {
	fields, wait, err := s.readSecret(secret)
	if err != nil {
		return nil, wait, err
	}
	given := map[string][]byte{}
	for _, key := range sharedCredentialKeys {
		if fields[key] != "" {
			given[key] = []byte(fields[key])
		}
	}
	if len(given) == 0 {
		return nil, wait, fmt.Errorf("the secret %s in Vault has none of the keys %q, %q and %q", secret.Path,
			access.SuperuserKey, access.ReplicationKey, access.AdminKey)
	}
	return given, wait, nil
}

// writeConnection tells the database engine how to log in to the cluster
func (s *vaultSession) writeConnection(connection vault.DatabaseConnection) (time.Duration, error) {
	roles := slices.Clone(connection.AllowedRoles)
	slices.Sort(roles)
	connection.AllowedRoles = roles
	key := strings.Join([]string{"connection", connection.Mount, connection.Name,
		digest(connection.URL, connection.Username, connection.Password, connection.CA, digest(roles...))}, " ")
	_, wait, err := askVault(s, key, vaultConnectionInterval, func(ctx context.Context, c *vault.Client) (bool, error) {
		return true, c.WriteDatabaseConnection(ctx, connection)
	})
	return wait, err
}
