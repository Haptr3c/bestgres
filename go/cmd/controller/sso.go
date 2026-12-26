package controller

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/oauth"
	"bestgres/sso"
	"bestgres/topology"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

const ssoInterval = 5 * time.Second

// ssoManager lets the users of the BGCluster log in with certificates and OAuth. PostgreSQL knows only
// one method for each user, so the rules name every user, and follow changes without a restart.
type ssoManager struct {
	client  client.Client
	cluster client.ObjectKey
	sharded bool
	worker  bool

	loaded   string // hash of what PostgreSQL has read
	problem  string // what the pod says is wrong
	reported bool
	nodes    string // the statement for Citus that was run since this pod became the primary

	mutex    sync.RWMutex
	users    []sso.User
	verifier *oauth.Verifier
	noTokens error // why there is no verifier

	// Replaced in tests
	secretDir, rulesFile, identitiesFile string
	query                                func(ctx context.Context, database, sql string) (string, error)
	isPrimary                            func() bool
	report                               func(problem string) error
}

func newSSOManager(c client.Client, bgCluster *bestgresv1.BGCluster) *ssoManager {
	sharded := isPartOfShardedCluster(bgCluster)
	return &ssoManager{
		client:         c,
		cluster:        client.ObjectKeyFromObject(bgCluster),
		sharded:        sharded,
		worker:         sharded && !isCoordinatorNode(bgCluster),
		noTokens:       errors.New("OAuth is not configured"),
		secretDir:      sso.Dir,
		rulesFile:      sso.RulesFile,
		identitiesFile: sso.IdentitiesFile,
		query:          queryPsql,
		isPrimary:      func() bool { return patroniAnswersOK("/primary") },
		report: func(problem string) error {
			return updateAnnotations(c, podName, namespace, map[string]string{topology.LoginErrorAnnotation: problem})
		},
	}
}

// start writes the rules before PostgreSQL starts, and answers its questions about tokens
func (m *ssoManager) start(bgCluster *bestgresv1.BGCluster) {
	if bgCluster.Spec.Image.RunAsRoot {
		return // Spilo does not read the files
	}
	if _, err := m.write(bgCluster); err != nil {
		log.Printf("Single sign-on: %v", err)
	}
	listener, err := oauth.Listen(oauth.SocketPath)
	if err != nil {
		log.Printf("Single sign-on: no logins with OAuth: %v", err)
	} else {
		go oauth.Serve(listener, m.authorize)
	}
	go func() {
		for {
			m.step(context.Background())
			time.Sleep(ssoInterval)
		}
	}()
}

// authorize decides whether a token lets somebody log in as a role
func (m *ssoManager) authorize(ctx context.Context, role, token string) (string, error) {
	m.mutex.RLock()
	users, verifier, noTokens := m.users, m.verifier, m.noTokens
	m.mutex.RUnlock()
	if verifier == nil {
		return "", noTokens
	}
	identity, err := verifier.Verify(ctx, token)
	if err == nil && !sso.Allows(users, role, identity) {
		err = fmt.Errorf("%q is not one of the identities of this user", identity)
	}
	return identity, err
}

func (m *ssoManager) step(ctx context.Context) {
	bgCluster := &bestgresv1.BGCluster{}
	if err := m.client.Get(ctx, m.cluster, bgCluster); err != nil {
		// Everybody who can log in now still can
		log.Printf("Single sign-on: reading the cluster: %v", err)
		return
	}
	hash, err := m.write(bgCluster)
	if err == nil && hash != m.loaded {
		if err = m.load(ctx); err == nil {
			m.loaded = hash
		} else if errors.Is(err, errNotRunning) {
			return
		}
	}
	if err == nil {
		err = m.checkIssuer(ctx, bgCluster)
	}
	if err == nil && m.sharded {
		err = m.allowNodes(ctx, mainDatabase(bgCluster))
	}

	problem := ""
	if err != nil {
		problem = err.Error()
	}
	if m.reported && problem == m.problem || !m.reported && problem == "" && bgCluster.Spec.Authentication == nil {
		return
	}
	if problem != "" {
		log.Printf("Single sign-on: %s", problem)
	}
	if err := m.report(problem); err != nil {
		log.Printf("Single sign-on: failed to report the state: %v", err)
		return
	}
	m.reported, m.problem = true, problem
}

// write brings the files and the settings for tokens up to date. It returns a hash of everything that
// PostgreSQL has to read again after a change.
func (m *ssoManager) write(bgCluster *bestgresv1.BGCluster) (string, error) {
	secret := map[string][]byte{}
	for _, key := range []string{sso.CAKey, sso.CertificateKey, sso.NamesKey, sso.IssuerCAKey} {
		data, err := os.ReadFile(filepath.Join(m.secretDir, key))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		secret[key] = data
	}

	users := sso.Users(&bgCluster.Spec)
	// PostgreSQL has the CA only if the pod was started with it
	instance := sso.Instance{HasCA: os.Getenv("SSL_CA_FILE") != "" && len(secret[sso.CAKey]) > 0, Citus: m.sharded, Worker: m.worker}
	instance.NodeNames, instance.PoolerNames = sso.ReadPodNames(secret[sso.NamesKey])
	var settings *bestgresv1.OAuthSpec
	if bgCluster.Spec.Authentication != nil {
		settings = bgCluster.Spec.Authentication.OAuth
	}
	if settings != nil {
		instance.Issuer, instance.Scope = settings.Issuer, strings.Join(settings.Scopes, " ")
	}
	m.configureTokens(users, settings, string(secret[sso.IssuerCAKey]))

	// The identities first, because the rules need them
	files := []struct{ path, content string }{
		{m.identitiesFile, sso.Identities(users, instance)},
		{m.rulesFile, sso.Rules(users, instance)},
	}
	hash := sha256.New()
	fmt.Fprintf(hash, "%q%q", secret[sso.CAKey], secret[sso.CertificateKey])
	for _, file := range files {
		if err := replaceFile(file.path, file.content); err != nil {
			return "", err
		}
		fmt.Fprintf(hash, "%q", file.content)
	}
	return string(hash.Sum(nil)), nil
}

func (m *ssoManager) configureTokens(users []sso.User, settings *bestgresv1.OAuthSpec, ca string) {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	m.users = users
	if settings == nil {
		m.verifier, m.noTokens = nil, errors.New("OAuth is not configured")
		return
	}
	if settings.CASecret != nil && ca == "" {
		// Not with the public CAs instead
		m.verifier, m.noTokens = nil, errors.New("waiting for the CA of the OAuth issuer")
		return
	}
	if settings.CASecret == nil {
		ca = ""
	}
	config := oauth.Config{Issuer: settings.Issuer, Audience: settings.Audience, RequiredScopes: settings.RequiredScopes,
		UsernameClaim: settings.UsernameClaim, CA: ca}
	if m.verifier != nil && m.verifier.Matches(config) {
		return
	}
	m.verifier, m.noTokens = oauth.NewVerifier(config)
}

// replaceFile changes a file at once, so that PostgreSQL never reads half of it
func replaceFile(path, content string) error {
	if current, err := os.ReadFile(path); err == nil && string(current) == content {
		return nil
	}
	if err := os.WriteFile(path+".new", []byte(content), 0o600); err != nil {
		return err
	}
	return os.Rename(path+".new", path)
}

var errNotRunning = errors.New("PostgreSQL does not run yet")

// load makes PostgreSQL read the files again. It ignores all rules if one has an error, and keeps the
// ones that it had.
func (m *ssoManager) load(ctx context.Context) error {
	output, err := m.query(ctx, "postgres", fmt.Sprintf(`SELECT pg_reload_conf();
SELECT count(*) FILTER (WHERE file_name = %s), coalesce(min(error), '') FROM pg_hba_file_rules;
SELECT coalesce(min(error), '') FROM pg_ident_file_mappings`, quoteLiteral(m.rulesFile)))
	if err != nil {
		log.Printf("Single sign-on: %v", err)
		return errNotRunning
	}
	lines := strings.Split(strings.TrimSuffix(output, "\n"), "\n")
	if len(lines) != 3 {
		return fmt.Errorf("unexpected answer from PostgreSQL: %q", output)
	}
	count, problem, _ := strings.Cut(lines[1], "|")
	if problem == "" {
		problem = lines[2]
	}
	m.mutex.RLock()
	users := len(m.users)
	m.mutex.RUnlock()
	if found, err := strconv.Atoi(count); err != nil || problem != "" {
		return fmt.Errorf("PostgreSQL does not accept the login rules: %s", problem)
	} else if found == 0 && users > 0 {
		return errors.New("the database image is too old for users with the login certificate or oauth")
	}
	return nil
}

// checkIssuer fetches the keys of the issuer before somebody logs in
func (m *ssoManager) checkIssuer(ctx context.Context, bgCluster *bestgresv1.BGCluster) error {
	if bgCluster.Spec.Authentication == nil || bgCluster.Spec.Authentication.OAuth == nil {
		return nil
	}
	m.mutex.RLock()
	verifier, noTokens := m.verifier, m.noTokens
	m.mutex.RUnlock()
	if verifier == nil {
		return noTokens
	}
	return verifier.Refresh(ctx)
}

// allowNodes tells Citus to connect to other members with the certificate of the pod, for users that
// have no password. Every pod has it at the same path, so the entries also work after a failover.
func (m *ssoManager) allowNodes(ctx context.Context, database string) error {
	if !m.isPrimary() {
		m.nodes = ""
		return nil
	}
	m.mutex.RLock()
	names := []string{}
	for _, user := range m.users {
		names = append(names, quoteLiteral(user.Name))
	}
	m.mutex.RUnlock()
	statement := nodeCertificatesSQL(names)
	if statement == m.nodes {
		return nil
	}
	output, err := m.query(ctx, database, statement)
	if err != nil {
		return fmt.Errorf("letting users run queries on the other nodes: %w", err)
	}
	if strings.TrimSpace(output) == strconv.Itoa(len(names)) {
		m.nodes = statement
	}
	return nil
}

// nodeCertificatesSQL skips roles that do not exist yet, because Citus does not accept them. It returns
// how many exist.
func nodeCertificatesSQL(quotedNames []string) string {
	login := quoteLiteral(fmt.Sprintf("sslcert=%s/%s sslkey=%s/%s", sso.Dir, sso.CertificateKey, sso.Dir, sso.KeyKey))
	names := "ARRAY[" + strings.Join(quotedNames, ", ") + "]::name[]"
	return fmt.Sprintf(`BEGIN;
DELETE FROM pg_dist_authinfo WHERE nodeid = 0 AND authinfo = %[1]s AND rolename <> ALL (%[2]s);
INSERT INTO pg_dist_authinfo (nodeid, rolename, authinfo) SELECT 0, rolname, %[1]s FROM pg_roles WHERE rolname = ANY (%[2]s)
ON CONFLICT (nodeid, rolename) DO UPDATE SET authinfo = excluded.authinfo WHERE pg_dist_authinfo.authinfo <> excluded.authinfo;
COMMIT;
SELECT count(*) FROM pg_roles WHERE rolname = ANY (%[2]s)`, login, names)
}
