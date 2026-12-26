package controllers

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"time"

	"bestgres/access"
	bestgresv1 "bestgres/api/v1"
	"bestgres/certs"
	"bestgres/pgbouncer"
	"bestgres/topology"
	"bestgres/vault"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// userLabel on a Secret names the database user that it is for, and userOwnerLabel its cluster
const (
	userLabel      = "bestgres.io/user"
	userOwnerLabel = "bestgres.io/user-of"
)

// userManager turns spec.users into the Secret that the pods create the roles from, and gives every user
// a Secret to log in with.
//
// A role has one password, so changing it locks out every client until it has the new one. So a user
// with a generated password has two logins that act as the same role, and a rotation goes in steps:
//  1. The other login gets a new password.
//  2. When all primaries have it, the user's Secret changes to that login. Both work now.
//  3. After the grace period, the previous login is closed.
type userManager struct {
	client.Client
	live   client.Reader
	scheme *runtime.Scheme

	owner client.Object
	users []bestgresv1.UserSpec
	// rolesSecret is the Secret for the pods
	rolesSecret string
	// members are the clusters that must have the roles. In a sharded cluster there are several.
	members []string
	sharded bool
	// following is set for a standby, which gets the roles of its source until the promotion
	following bool

	// vault has passwords, or gets a connection. trust is the ConfigMap with the CA of the cluster.
	vault *vaultSession
	trust string

	host, poolerHost, database string
	now                        time.Time
}

const waitingForPrimaries = "waiting until every primary has the user"

func rolesSecretName(credentialsSecret string) string { return credentialsSecret + "-roles" }

func (r *BGClusterReconciler) reconcileUsers(ctx context.Context, bgCluster *bestgresv1.BGCluster) ([]bestgresv1.UserStatus, time.Duration, error) {
	if bgCluster.Labels[bgClusterPartOfLabel] != "" {
		return nil, 0, nil
	}
	m := &userManager{
		Client: r.Client, live: r.uncached(), scheme: r.Scheme, owner: bgCluster, users: bgCluster.Spec.Users,
		rolesSecret: rolesSecretName(credentialsSecretName(bgCluster)), members: []string{bgCluster.Name},
		following: followsSource(bgCluster), database: "postgres", now: time.Now(),
		vault: r.vaultSession(ctx, bgCluster),
	}
	if managesCertificates(bgCluster) {
		m.trust = trustConfigMapName(bgCluster)
	}
	m.setHosts(bgCluster.Name, bgCluster.Spec.Pooler != nil)
	return m.reconcile(ctx)
}

func (r *BGShardedClusterReconciler) reconcileUsers(ctx context.Context, sharded *bestgresv1.BGShardedCluster) ([]bestgresv1.UserStatus, time.Duration, error) {
	coordinator := topology.CoordinatorName(sharded.Name)
	m := &userManager{
		Client: r.Client, live: r.uncached(), scheme: r.Scheme, owner: sharded, users: sharded.Spec.Users,
		rolesSecret: rolesSecretName(shardedCredentialsSecretName(sharded.Name)), members: []string{coordinator}, sharded: true,
		following: followsShardedSource(sharded), database: sharded.Spec.GetDatabase(), now: time.Now(),
		vault: r.vaultSession(ctx, sharded),
	}
	for index := range int(sharded.Spec.Shards) {
		m.members = append(m.members, topology.WorkerName(sharded.Name, index))
	}
	m.setHosts(coordinator, sharded.Spec.Coordinator.Pooler != nil)
	return m.reconcile(ctx)
}

func (m *userManager) setHosts(cluster string, pooler bool) {
	m.host = fmt.Sprintf("%s.%s.svc", cluster, m.owner.GetNamespace())
	if pooler {
		m.poolerHost = fmt.Sprintf("%s.%s.svc", pgbouncer.Name(cluster), m.owner.GetNamespace())
	}
}

// reconcile returns the state of the users and when to look again
func (m *userManager) reconcile(ctx context.Context) ([]bestgresv1.UserStatus, time.Duration, error) {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: m.rolesSecret, Namespace: m.owner.GetNamespace()}}
	err := m.Get(ctx, client.ObjectKeyFromObject(secret), secret)
	if client.IgnoreNotFound(err) != nil {
		return nil, 0, err
	}
	exists := err == nil
	if !exists && len(m.users) == 0 {
		return nil, 0, nil
	}
	if exists && !metav1.IsControlledBy(secret, m.owner) {
		return nil, 0, fmt.Errorf("the Secret %s already exists and does not belong to this cluster", secret.Name)
	}
	if err := checkUserNames(m.users); err != nil {
		return nil, 0, err
	}
	current := []access.Role{}
	if exists {
		if err := json.Unmarshal(secret.Data[access.RolesKey], &current); err != nil {
			return nil, 0, fmt.Errorf("reading the Secret %s: %w", secret.Name, err)
		}
	}
	applied, problems, err := m.applied(ctx, secret)
	if err != nil {
		return nil, 0, err
	}

	wanted, statuses, next := []access.Role{}, []bestgresv1.UserStatus{}, time.Duration(0)
	userSecrets, originals := map[string]*corev1.Secret{}, map[string]*corev1.Secret{}
	nodePasswordChanged := false
	for i := range m.users {
		user := &m.users[i]
		before := findRole(current, user.Name)
		status := bestgresv1.UserStatus{Name: user.Name}
		role := roleOf(user)
		if before != nil {
			role.Password, role.Logins, role.Published, role.PublishedAt, role.Revoke =
				before.Password, append([]access.Login(nil), before.Logins...), before.Published, before.PublishedAt, before.Revoke
		}

		switch {
		case !user.HasPassword():
			role.Password, role.Logins, role.Published, role.PublishedAt, role.Revoke = "", nil, "", nil, false
			role.NodeCertificate = m.sharded && role.Login
		case user.PasswordSecret != nil:
			password, err := m.givenPassword(ctx, user.PasswordSecret)
			if err != nil {
				return nil, 0, err
			}
			status.Secret = user.PasswordSecret.Name
			if password == "" {
				// The user keeps the password it had
				status.Message = fmt.Sprintf("the Secret %s with the password does not exist or has no key %q", user.PasswordSecret.Name, cmp.Or(user.PasswordSecret.Key, "password"))
				role.Login, role.Nodes = before != nil && before.Login, before != nil && before.Nodes
				break
			}
			role.Password, role.Login, role.Nodes = password, true, m.sharded
			role.Logins, role.Published, role.PublishedAt, role.Revoke = nil, "", nil, false
		case user.Vault != nil:
			password, poll, err := m.vault.readPassword(user.Vault)
			next = soonest(next, poll)
			if err != nil {
				status.Message = err.Error()
				if before != nil && before.Password != "" && errors.Is(err, errVaultPending) {
					status.Message = "" // This only happens after a restart of the operator
				}
				role.Login, role.Nodes = before != nil && before.Login, before != nil && before.Nodes
				break
			}
			role.Password, role.Login, role.Nodes = password, true, m.sharded
			role.Logins, role.Published, role.PublishedAt, role.Revoke = nil, "", nil, false
		default:
			userSecret, err := m.userSecret(ctx, user.Name)
			if err != nil {
				return nil, 0, err
			}
			userSecrets[user.Name], originals[user.Name] = userSecret, userSecret.DeepCopy()
			wait, handled, err := m.rotate(user, &role, applied && problems[user.Name] == "", userSecret.Annotations[rotateAnnotation])
			if err != nil {
				return nil, 0, err
			}
			if handled {
				delete(userSecret.Annotations, rotateAnnotation)
			}
			next = soonest(next, wait)
			if before == nil || len(before.Logins) == 0 {
				role.Password = ""
			}
			if m.sharded && role.Password == "" {
				password, err := randomPassword()
				if err != nil {
					return nil, 0, err
				}
				role.Password = string(password)
			} else if !m.sharded {
				role.Password = ""
			}
			role.Login, role.Nodes = m.sharded, m.sharded
			if role.Published != "" {
				status.Secret = userSecret.Name
				if user.VaultConnection != nil && !m.following {
					poll, err := m.connectVault(ctx, user.VaultConnection, &role)
					next = soonest(next, poll)
					if err != nil {
						status.Message = err.Error()
					}
				}
			}
		}
		if before != nil && m.sharded && before.Password != "" && before.Password != role.Password {
			nodePasswordChanged = true
		}
		wanted = append(wanted, role)
		if status.Message == "" {
			status.Message = adminProblem(user, m.users)
		}

		unchanged := before != nil && encode(before) == encode(role)
		switch {
		case status.Message != "":
		case m.following:
			status.Message = "the user is created when this standby is promoted"
		case problems[user.Name] != "":
			status.Message = problems[user.Name]
		case !applied || !unchanged || role.Newest() != nil && role.Published != role.Newest().Name:
			status.Message = waitingForPrimaries
		default:
			status.Ready = true
		}
		statuses = append(statuses, status)
		if status.Message == waitingForPrimaries {
			next = soonest(next, accessPollInterval)
		} else if !status.Ready && !m.following {
			next = soonest(next, applyDelay)
		}
	}

	if !exists || encode(current) != encode(wanted) {
		secret.Data = map[string][]byte{access.RolesKey: []byte(encode(wanted))}
		if secret.Annotations == nil {
			secret.Annotations = map[string]string{}
		}
		if nodePasswordChanged {
			secret.Annotations[access.ApplyAtAnnotation] = m.now.Add(applyDelay).UTC().Format(time.RFC3339)
		}
		if err := m.save(ctx, secret, exists); err != nil {
			return nil, 0, err
		}
	}
	return statuses, next, m.publish(ctx, secret, wanted, userSecrets, originals)
}

// applied tells whether every primary has read this version of the Secret, and what went wrong with each user
func (m *userManager) applied(ctx context.Context, secret *corev1.Secret) (bool, map[string]string, error) {
	if secret.ResourceVersion == "" || m.following {
		return false, nil, nil
	}
	reports, complete, err := appliedByPrimaries(ctx, m.Client, m.owner.GetNamespace(), m.members)
	if err != nil || !complete {
		return false, nil, err
	}
	problems := map[string]string{}
	for _, report := range reports {
		if report.Roles != secret.ResourceVersion {
			return false, nil, nil
		}
		for user, problem := range report.Problems {
			problems[user] = problem
		}
	}
	return true, problems, nil
}

// connectVault lets Vault's database engine log in as this user
func (m *userManager) connectVault(ctx context.Context, connection *bestgresv1.VaultConnection, role *access.Role) (time.Duration, error) {
	address := cmp.Or(connection.Address, m.host+":5432")
	written := vault.DatabaseConnection{
		Mount: cmp.Or(connection.Mount, "database"), Name: connection.Name, AllowedRoles: connection.AllowedRoles,
		URL: "postgresql://{{username}}:{{password}}@" + address + "/" + m.database + "?sslmode=require",
	}
	if m.trust != "" {
		configMap := &corev1.ConfigMap{}
		if err := m.Get(ctx, client.ObjectKey{Name: m.trust, Namespace: m.owner.GetNamespace()}, configMap); err != nil {
			return vaultRetryInterval, client.IgnoreNotFound(err)
		}
		written.URL, written.CA = strings.TrimSuffix(written.URL, "require")+"verify-full", configMap.Data[certs.TrustKey]
	}
	for _, login := range role.Logins {
		if login.Name == role.Published {
			written.Username, written.Password = login.Name, login.Password
		}
	}
	return m.vault.writeConnection(written)
}

// adminProblem finds roles in adminOf that Bestgres does not manage. It could not take those away again,
// because it cannot tell them from the roles that the user created itself.
func adminProblem(user *bestgresv1.UserSpec, users []bestgresv1.UserSpec) string {
	for _, name := range user.AdminOf {
		if !slices.ContainsFunc(users, func(other bestgresv1.UserSpec) bool { return other.Name == name }) {
			return fmt.Sprintf("adminOf has %s, which is not in spec.users", name)
		}
	}
	return ""
}

// roleOf returns the role without its passwords
func roleOf(user *bestgresv1.UserSpec) access.Role {
	return access.Role{
		Name: user.Name, Login: user.Login != bestgresv1.LoginNone, MemberOf: user.MemberOf, AdminOf: user.AdminOf,
		CreateDatabase: user.CreateDatabase, CreateRole: user.CreateRole, Replication: user.Replication, ConnectionLimit: user.ConnectionLimit,
	}
}

// rotate moves the logins of a user one step on. applied tells whether the primaries have the logins it has now.
// request is the annotation that asks for a rotation, and handled tells that it can be removed.
func (m *userManager) rotate(user *bestgresv1.UserSpec, role *access.Role, applied bool, request string) (next time.Duration, handled bool, err error) {
	if newest := role.Newest(); newest != nil && newest.Name != role.Published {
		role.Revoke = role.Revoke || request == rotateRevoke
		if !applied {
			return 0, true, nil
		}
		role.Published, role.PublishedAt = role.Newest().Name, &metav1.Time{Time: m.now.UTC().Truncate(time.Second)}
		request = "" // This rotation is what was asked for
	}

	if len(role.Logins) > 1 {
		expires := role.PublishedAt.Add(user.GetGracePeriod())
		if !role.Revoke && request != rotateRevoke && m.now.Before(expires) {
			return expires.Sub(m.now), request == "", nil
		}
		role.Logins = role.Logins[1:]
	}
	due := time.Duration(0)
	if every := user.GetRotateEvery(); every > 0 && role.PublishedAt != nil {
		due = role.PublishedAt.Add(every).Sub(m.now)
	}
	if role.Newest() != nil && request == "" && (user.GetRotateEvery() == 0 || due > 0) {
		role.Revoke = false
		return due, true, nil
	}

	password, err := randomPassword()
	if err != nil {
		return 0, false, err
	}
	role.Logins = append(role.Logins, access.Login{Name: nextLogin(role), Password: string(password)})
	role.Revoke = request == rotateRevoke
	return accessPollInterval, true, nil
}

// nextLogin is <name>_1 and <name>_2 in turns
func nextLogin(role *access.Role) string {
	if newest := role.Newest(); newest != nil && newest.Name == role.Name+"_1" {
		return role.Name + "_2"
	}
	return role.Name + "_1"
}

// checkUserNames finds users with the name of a login of another user
func checkUserNames(users []bestgresv1.UserSpec) error {
	names := map[string]bool{}
	for i := range users {
		names[users[i].Name] = true
	}
	for i := range users {
		for _, suffix := range []string{"_1", "_2"} {
			if names[users[i].Name+suffix] {
				return fmt.Errorf("spec.users cannot have both %s and %s, because %s logs in with that name", users[i].Name, users[i].Name+suffix, users[i].Name)
			}
		}
	}
	return nil
}

func findRole(roles []access.Role, name string) *access.Role {
	for i := range roles {
		if roles[i].Name == name {
			return &roles[i]
		}
	}
	return nil
}

// encode makes roles comparable. Decoded ones can differ in empty lists and time zones.
func encode(value any) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

// givenPassword reads a password that the user manages. It is empty if it is not there yet.
func (m *userManager) givenPassword(ctx context.Context, reference *bestgresv1.PasswordSecret) (string, error) {
	secret := &corev1.Secret{}
	err := m.Get(ctx, client.ObjectKey{Name: reference.Name, Namespace: m.owner.GetNamespace()}, secret)
	return string(secret.Data[cmp.Or(reference.Key, "password")]), client.IgnoreNotFound(err)
}

func (m *userManager) save(ctx context.Context, secret *corev1.Secret, exists bool) error {
	if err := ctrl.SetControllerReference(m.owner, secret, m.scheme); err != nil {
		return err
	}
	if exists {
		return m.Update(ctx, secret)
	}
	return m.Create(ctx, secret)
}

// userSecret returns the Secret that a user logs in with, or a new one that is not saved yet
func (m *userManager) userSecret(ctx context.Context, user string) (*corev1.Secret, error) {
	// Names of Kubernetes objects have no underscores, and names of users no dashes
	name := m.owner.GetName() + "-user-" + strings.ReplaceAll(user, "_", "-")
	if strings.HasSuffix(name, "-") {
		name += "0"
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: m.owner.GetNamespace()}}
	if err := m.Get(ctx, client.ObjectKeyFromObject(secret), secret); err != nil {
		return secret, client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(secret, m.owner) {
		return nil, fmt.Errorf("the Secret %s already exists and does not belong to this cluster", name)
	}
	return secret, nil
}

// publish writes the Secrets that users log in with, and deletes the ones that are not needed any more
func (m *userManager) publish(ctx context.Context, rolesSecret *corev1.Secret, roles []access.Role, secrets, originals map[string]*corev1.Secret) error {
	checked := false
	for i := range roles {
		role, secret := &roles[i], secrets[roles[i].Name]
		if secret == nil || role.Published == "" {
			continue
		}
		var login access.Login
		for _, candidate := range role.Logins {
			if candidate.Name == role.Published {
				login = candidate
			}
		}
		before := originals[role.Name]
		secret.Labels = map[string]string{userLabel: role.Name, userOwnerLabel: m.owner.GetName()}
		secret.Data = m.loginData(login)
		if reflect.DeepEqual(before, secret) {
			continue
		}
		// An old copy of the roles would bring back a login that may be closed already
		if !checked {
			current := &corev1.Secret{}
			if err := m.live.Get(ctx, client.ObjectKeyFromObject(rolesSecret), current); err != nil {
				return err
			}
			if current.ResourceVersion != rolesSecret.ResourceVersion {
				return apierrors.NewConflict(corev1.Resource("secrets"), rolesSecret.Name, fmt.Errorf("the cache is behind"))
			}
			checked = true
		}
		if err := m.save(ctx, secret, before.ResourceVersion != ""); err != nil {
			return err
		}
		ctrl.LoggerFrom(ctx).Info("Changed the Secret of a database user", "Secret.Name", secret.Name, "Login", login.Name)
	}

	existing := &corev1.SecretList{}
	if err := m.List(ctx, existing, client.InNamespace(m.owner.GetNamespace()), client.MatchingLabels{userOwnerLabel: m.owner.GetName()}); err != nil {
		return err
	}
	for i := range existing.Items {
		secret := &existing.Items[i]
		if secrets[secret.Labels[userLabel]] != nil || !metav1.IsControlledBy(secret, m.owner) {
			continue
		}
		if err := m.Delete(ctx, secret); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

// loginData is what an application needs to connect
func (m *userManager) loginData(login access.Login) map[string][]byte {
	address := url.URL{Scheme: "postgresql", User: url.UserPassword(login.Name, login.Password), Host: m.host + ":5432", Path: "/" + m.database}
	data := map[string][]byte{
		"username": []byte(login.Name), "password": []byte(login.Password),
		"host": []byte(m.host), "port": []byte("5432"), "database": []byte(m.database), "uri": []byte(address.String()),
	}
	if m.poolerHost != "" {
		data["pooler-host"] = []byte(m.poolerHost)
	}
	return data
}
