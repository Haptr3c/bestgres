package controllers

import (
	"cmp"
	"context"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/certs"
	"bestgres/pgbouncer"
	"bestgres/sso"
	"bestgres/vault"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	tlsVolume = "tls"

	// tlsGroupLabel is on the Secrets of all servers that verify each other: those of one cluster, or
	// of all members of a sharded cluster
	tlsGroupLabel = "bestgres.io/tls-group"
	// tlsKindLabel tells what is in such a Secret
	tlsKindLabel = "bestgres.io/tls"
	tlsServed    = "served" // what the pods use, written by the operator
	tlsIssued    = "issued" // written by cert-manager
	// tlsServerLabel is the server that an issued certificate is for
	tlsServerLabel = "bestgres.io/tls-server"

	trustAddedAnnotation = "bestgres.io/trust-added-at"
	tlsChangedAnnotation = "bestgres.io/changed-at"

	// plaintextAnnotation on the pod template restarts the pods when the TLS mode changes
	plaintextAnnotation = "bgcluster.bestgres.io/plaintext"

	// tlsOriginAnnotation tells which PKI engine and role a certificate is from
	tlsOriginAnnotation = "bestgres.io/issued-by"
	// vaultMinCertificateLifetime leaves time for a new CA to arrive everywhere
	vaultMinCertificateLifetime = 2 * time.Hour

	tlsGatePollInterval = 10 * time.Second
)

//+kubebuilder:rbac:groups=cert-manager.io,resources=certificates,verbs=get;create;update;delete,namespace="{{ .Release.Namespace }}"

var certificateKind = schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "Certificate"}

// tlsState is the result of reconcileTLS
type tlsState struct {
	// problem is why there is no new certificate. The instances keep the one they have.
	problem string
	// missing is true if they have none
	missing bool
	// verify tells whether all instances have a certificate that can be verified
	verify bool
	// wait is when to look again
	wait time.Duration
}

// tlsServer is something that clients connect to: the instances, or the poolers
type tlsServer struct {
	name     string
	services []string
	labels   map[string]string
	database bool
}

func servedSecretName(server string) string { return server + "-server-tls" }
func issuedSecretName(server string) string { return server + "-issued-tls" }

// vaultSecretName is not the Secret of cert-manager, which could still write to that one after a change
func vaultSecretName(server string) string { return server + "-vault-tls" }

// sourceSecretName is the Secret that an issuer's certificate goes through, or empty without an issuer
func sourceSecretName(spec *bestgresv1.TLSSpec, server string) string {
	switch {
	case spec != nil && spec.IssuerRef != nil:
		return issuedSecretName(server)
	case spec != nil && spec.Vault != nil:
		return vaultSecretName(server)
	}
	return ""
}

// managesCertificates is false for images like Spilo. They run Postgres as a user that could not read
// the key, and create a certificate themselves that cannot be verified.
func managesCertificates(bgCluster *bestgresv1.BGCluster) bool {
	return !bgCluster.Spec.Image.RunAsRoot
}

func tlsServers(bgCluster *bestgresv1.BGCluster) []tlsServer {
	servers := []tlsServer{}
	if managesCertificates(bgCluster) {
		servers = append(servers, tlsServer{
			name: bgCluster.Name, services: []string{bgCluster.Name, bgCluster.Name + "-repl"}, labels: labelsForBGCluster(bgCluster), database: true,
		})
	}
	if bgCluster.Spec.Pooler != nil {
		name := pgbouncer.Name(bgCluster.Name)
		servers = append(servers, tlsServer{name: name, services: []string{name}, labels: poolerLabels(bgCluster)})
	}
	return servers
}

func serviceHost(service, namespace string) string { return service + "." + namespace + ".svc" }

// requiredNames are those that Bestgres itself connects to
func (s tlsServer) requiredNames(namespace string) []string {
	names := []string{}
	for _, service := range s.services {
		names = append(names, serviceHost(service, namespace))
	}
	return names
}

// names are all names for a new certificate
func (s tlsServer) names(bgCluster *bestgresv1.BGCluster) []string {
	names := []string{}
	for _, service := range s.services {
		host := serviceHost(service, bgCluster.Namespace)
		names = append(names, service, service+"."+bgCluster.Namespace, host, host+".cluster.local")
	}
	if bgCluster.Spec.TLS != nil {
		for _, name := range bgCluster.Spec.TLS.DNSNames {
			if !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	return names
}

// tlsSource is the certificate that a server should have
type tlsSource struct {
	certs.Pair
	trust   []byte
	problem string
	// wait is when to look again for a new certificate
	wait time.Duration
}

// reconcileTLS brings certificates into the Secrets that the pods mount. It checks them before, and
// changes CAs in steps, so that connections between instances never fail.
func (r *BGClusterReconciler) reconcileTLS(ctx context.Context, bgCluster *bestgresv1.BGCluster) (state tlsState, err error) {
	servers := tlsServers(bgCluster)
	group := &corev1.SecretList{}
	if err := r.List(ctx, group, client.InNamespace(bgCluster.Namespace), client.MatchingLabels{tlsGroupLabel: patroniScope(bgCluster)}); err != nil {
		return state, err
	}
	if err := r.removeUnusedCertificates(ctx, bgCluster, servers, group); err != nil {
		return state, err
	}

	served, sources, trusted := map[string]certs.Served{}, map[string]tlsSource{}, [][]byte{}
	for _, server := range servers {
		secret := &corev1.Secret{}
		if err := r.Get(ctx, client.ObjectKey{Name: servedSecretName(server.name), Namespace: bgCluster.Namespace}, secret); client.IgnoreNotFound(err) != nil {
			return state, err
		}
		served[server.name] = readServed(secret)
		source, err := r.tlsSourceOf(ctx, bgCluster, server, served[server.name].Pair)
		if err != nil {
			return state, err
		}
		if source.problem != "" && state.problem == "" {
			state.problem = source.problem
		}
		if source.wait > 0 && (state.wait == 0 || source.wait < state.wait) {
			state.wait = source.wait
		}
		sources[server.name] = source
		trusted = append(trusted, source.trust)
	}
	if sourceSecretName(bgCluster.Spec.TLS, bgCluster.Name) != "" {
		// Other members can already have a certificate from a newer CA
		for i := range group.Items {
			if group.Items[i].Labels[tlsKindLabel] == tlsIssued {
				trusted = append(trusted, group.Items[i].Data[certs.TrustKey])
			}
		}
	}
	trust := certs.Bundle(trusted...)

	now, published := time.Now(), [][]byte{trust}
	soon := func(wait time.Duration) {
		if wait > 0 && (state.wait == 0 || wait < state.wait) {
			state.wait = wait
		}
	}
	for _, server := range servers {
		current, source, wanted := served[server.name], sources[server.name], trust
		if source.problem != "" {
			if len(current.Certificate) == 0 {
				state.missing = state.missing || server.database
				continue
			}
			// Others may have moved on to a new CA. Without knowing the own one, nothing may be removed.
			source.Pair, wanted = current.Pair, certs.Bundle(trust, current.Trust)
		}
		if server.database && len(current.Trust) == 0 {
			if ready, err := r.allPodsMountCertificates(ctx, bgCluster); err != nil {
				return state, err
			} else if !ready {
				wanted = nil
				soon(tlsGatePollInterval)
			}
		}
		next, wait := current.Next(source.Pair, wanted, othersInGroup(group, server, trust, now), now)
		soon(wait)
		if err := r.writeServed(ctx, bgCluster, server, next); err != nil {
			return state, err
		}
		if server.database {
			state.verify = len(next.Trust) > 0
		}
		published = append(published, next.Trust)
	}

	// For clients. The Secrets have the private key next to it.
	if bundle := certs.Bundle(published...); len(bundle) > 0 {
		configMap := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: trustConfigMapName(bgCluster), Namespace: bgCluster.Namespace}}
		if err := r.apply(ctx, bgCluster, configMap, func() {
			configMap.Labels = labelsForBGCluster(bgCluster)
			configMap.Data = map[string]string{certs.TrustKey: string(bundle)}
		}); err != nil {
			return state, err
		}
	}
	return state, nil
}

func trustConfigMapName(bgCluster *bestgresv1.BGCluster) string { return bgCluster.Name + "-ca" }

// tlsSourceOf returns the certificate that a server should have, from where the specification says
func (r *BGClusterReconciler) tlsSourceOf(ctx context.Context, bgCluster *bestgresv1.BGCluster, server tlsServer, current certs.Pair) (tlsSource, error) {
	spec := bgCluster.Spec.TLS
	switch {
	case spec != nil && spec.SecretName != "":
		return r.readSource(ctx, bgCluster, server, spec.SecretName, "it does not exist")
	case spec != nil && spec.IssuerRef != nil:
		waiting, err := r.requestCertificate(ctx, bgCluster, server)
		if err != nil {
			return tlsSource{problem: "cannot request a certificate from cert-manager: " + err.Error()}, ignoreRefusal(err)
		}
		return r.readSource(ctx, bgCluster, server, issuedSecretName(server.name), waiting)
	case spec != nil && spec.Vault != nil:
		return r.vaultSource(ctx, bgCluster, server)
	}

	now := time.Now()
	ca, err := r.ensureCA(ctx, bgCluster, now)
	if err != nil {
		return tlsSource{}, err
	}
	names := server.names(bgCluster)
	if current.NeedsRenewal(names, now) || current.Check(ca.Certificate, nil, now) != nil {
		if current, err = ca.Issue(names, now); err != nil {
			return tlsSource{}, err
		}
	}
	return tlsSource{Pair: current, trust: certs.Bundle(ca.Certificate)}, nil
}

// readSource reads a certificate from a Secret that somebody else writes
func (r *BGClusterReconciler) readSource(ctx context.Context, bgCluster *bestgresv1.BGCluster, server tlsServer, name, missing string) (tlsSource, error) {
	secret := &corev1.Secret{}
	err := r.Get(ctx, client.ObjectKey{Name: name, Namespace: bgCluster.Namespace}, secret)
	if errors.IsNotFound(err) {
		return tlsSource{problem: fmt.Sprintf("waiting for the certificate in Secret %s: %s", name, missing)}, nil
	} else if err != nil {
		return tlsSource{}, err
	}
	source := tlsSource{
		Pair:  certs.Pair{Certificate: secret.Data[certs.CertificateKey], Key: secret.Data[certs.PrivateKeyKey]},
		trust: certs.Bundle(secret.Data[certs.TrustKey]),
	}
	if err := source.Check(source.trust, server.requiredNames(bgCluster.Namespace), time.Now()); err != nil {
		return tlsSource{problem: fmt.Sprintf("cannot use the certificate in Secret %s: %v", name, err)}, nil
	}
	return source, nil
}

// vaultSource returns the certificate from Vault's PKI engine, and gets a new one in time. Until there is
// one, it keeps the previous.
func (r *BGClusterReconciler) vaultSource(ctx context.Context, bgCluster *bestgresv1.BGCluster, server tlsServer) (tlsSource, error) {
	issuer, session := bgCluster.Spec.TLS.Vault, r.vaultSession(ctx, bgCluster)
	if session.spec == nil {
		return tlsSource{problem: "tls.vault needs spec.vault"}, nil
	}
	mount, names, now := cmp.Or(issuer.Mount, "pki"), server.names(bgCluster), time.Now()
	origin := digest(mount, issuer.Role, session.spec.Address, session.spec.Namespace)

	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: vaultSecretName(server.name), Namespace: bgCluster.Namespace}}
	if err := r.Get(ctx, client.ObjectKeyFromObject(secret), secret); client.IgnoreNotFound(err) != nil {
		return tlsSource{}, err
	}
	current := certs.Pair{Certificate: secret.Data[certs.CertificateKey], Key: secret.Data[certs.PrivateKeyKey]}
	renewal := current.RenewalTime(names, now)
	if secret.Annotations[tlsOriginAnnotation] != hex.EncodeToString([]byte(origin)) {
		renewal = now
	}
	problem, wait := "", renewal.Sub(now)
	if !now.Before(renewal) {
		// The key has the current certificate, so that this asks once for every renewal
		key := strings.Join(append([]string{"sign", mount, issuer.Role, server.name, digest(string(current.Certificate))}, names...), " ")
		signed, next, err := askVault(session, key, vaultForgetTime, func(ctx context.Context, c *vault.Client) (tlsSource, error) {
			return signWithVault(ctx, c, mount, issuer.Role, names, server.requiredNames(bgCluster.Namespace))
		})
		if err != nil {
			problem, wait = err.Error(), next
		} else {
			if err := r.apply(ctx, bgCluster, secret, func() {
				secret.Type = corev1.SecretTypeTLS
				secret.Labels = map[string]string{tlsGroupLabel: patroniScope(bgCluster), tlsKindLabel: tlsIssued, tlsServerLabel: server.name}
				secret.Annotations = map[string]string{tlsOriginAnnotation: hex.EncodeToString([]byte(origin))}
				secret.Data = map[string][]byte{certs.CertificateKey: signed.Certificate, certs.PrivateKeyKey: signed.Key, certs.TrustKey: signed.trust}
			}); err != nil {
				return tlsSource{}, err
			}
			wait = max(signed.RenewalTime(names, now).Sub(now), vaultAnswerWait)
		}
	}
	source, err := r.readSource(ctx, bgCluster, server, secret.Name, cmp.Or(problem, "it is new"))
	if source.problem == "" && problem != "" && problem != errVaultPending.Error() {
		source.problem = "the certificate cannot be renewed: " + problem
	}
	source.wait = wait
	return source, err
}

// signWithVault gets a certificate and makes sure that clients will accept it
func signWithVault(ctx context.Context, c *vault.Client, mount, role string, names, required []string) (tlsSource, error) {
	request, key, err := certs.NewRequest(names)
	if err != nil {
		return tlsSource{}, err
	}
	certificate, cas, err := c.SignCertificate(ctx, mount, role, request, certs.CommonName(names), names)
	if err != nil {
		return tlsSource{}, err
	}
	roots, intermediates, err := certs.SplitChain(cas)
	if err != nil {
		return tlsSource{}, fmt.Errorf("Vault's PKI engine %s gives no complete chain: %w. Import it there", mount, err)
	}
	signed := tlsSource{Pair: certs.Pair{Certificate: certs.Bundle(certificate, intermediates), Key: key}, trust: roots}
	from, to, err := certs.Validity(signed.Certificate)
	if err != nil {
		return tlsSource{}, fmt.Errorf("Vault's certificate: %w", err)
	}
	if to.Sub(from) < vaultMinCertificateLifetime {
		return tlsSource{}, fmt.Errorf("Vault's certificate is only valid for %s. Set a ttl of at least %s in the role %s", to.Sub(from).Round(time.Second), vaultMinCertificateLifetime, role)
	}
	if err := signed.Check(roots, required, time.Now()); err != nil {
		return tlsSource{}, fmt.Errorf("cannot use Vault's certificate: %w", err)
	}
	return signed, nil
}

// ensureCA returns the CA that the operator created for the cluster. All members of a sharded cluster
// share one. If somebody deletes it, all certificates are replaced.
func (r *BGClusterReconciler) ensureCA(ctx context.Context, bgCluster *bestgresv1.BGCluster, now time.Time) (certs.Pair, error) {
	name := patroniScope(bgCluster) + "-bestgres-ca"
	secret := &corev1.Secret{}
	err := r.Get(ctx, client.ObjectKey{Name: name, Namespace: bgCluster.Namespace}, secret)
	if client.IgnoreNotFound(err) != nil {
		return certs.Pair{}, err
	}
	ca := certs.Pair{Certificate: secret.Data[certs.CertificateKey], Key: secret.Data[certs.PrivateKeyKey]}
	if err == nil && certs.CAUsable(ca, now) {
		return ca, nil
	}
	created, caErr := certs.NewCA(patroniScope(bgCluster), now)
	if caErr != nil {
		return certs.Pair{}, caErr
	}
	data := map[string][]byte{certs.CertificateKey: created.Certificate, certs.PrivateKeyKey: created.Key}
	if err == nil {
		if secret.Labels[tlsGroupLabel] != patroniScope(bgCluster) {
			return certs.Pair{}, fmt.Errorf("the Secret %s already exists and does not belong to this cluster", name)
		}
		secret.Data = data
		return created, r.Update(ctx, secret)
	}
	secret = &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: bgCluster.Namespace, Labels: map[string]string{tlsGroupLabel: patroniScope(bgCluster)}},
		Type:       corev1.SecretTypeTLS, Data: data,
	}
	// It must outlive a member of a sharded cluster that is removed
	if owner := metav1.GetControllerOf(bgCluster); owner != nil && owner.Kind == "BGShardedCluster" {
		secret.OwnerReferences = []metav1.OwnerReference{*owner}
	} else if err := ctrl.SetControllerReference(bgCluster, secret, r.Scheme); err != nil {
		return certs.Pair{}, err
	}
	ctrl.LoggerFrom(ctx).Info("Creating a CA", "Secret.Name", name)
	return created, r.Create(ctx, secret)
}

// requestCertificate creates or updates the Certificate for cert-manager. It returns what cert-manager
// says about it.
func (r *BGClusterReconciler) requestCertificate(ctx context.Context, bgCluster *bestgresv1.BGCluster, server tlsServer) (string, error) {
	issuer := bgCluster.Spec.TLS.IssuerRef
	certificate := newCertificate(server.name, bgCluster.Namespace)
	names := []interface{}{}
	for _, name := range server.names(bgCluster) {
		names = append(names, name)
	}
	if err := r.apply(ctx, bgCluster, certificate, func() {
		// Field by field, because cert-manager can add others
		for field, value := range map[string]interface{}{
			"secretName": issuedSecretName(server.name),
			"dnsNames":   names,
			"usages":     []interface{}{"digital signature", "key encipherment", "server auth"},
			"privateKey": map[string]interface{}{"algorithm": "ECDSA", "size": int64(256), "rotationPolicy": "Always"},
			"issuerRef":  map[string]interface{}{"name": issuer.Name, "kind": defaultTo(issuer.Kind, "Issuer"), "group": defaultTo(issuer.Group, certificateKind.Group)},
			"secretTemplate": map[string]interface{}{"labels": map[string]interface{}{
				tlsGroupLabel: patroniScope(bgCluster), tlsKindLabel: tlsIssued, tlsServerLabel: server.name,
			}},
		} {
			_ = unstructured.SetNestedField(certificate.Object, value, "spec", field)
		}
	}); err != nil {
		return "", err
	}
	conditions, _, _ := unstructured.NestedSlice(certificate.Object, "status", "conditions")
	for _, condition := range conditions {
		if condition, ok := condition.(map[string]interface{}); ok && condition["type"] == "Ready" {
			return fmt.Sprint(condition["message"]), nil
		}
	}
	return "cert-manager has not answered yet", nil
}

func newCertificate(server, namespace string) *unstructured.Unstructured {
	certificate := &unstructured.Unstructured{}
	certificate.SetGroupVersionKind(certificateKind)
	certificate.SetName(servedSecretName(server))
	certificate.SetNamespace(namespace)
	return certificate
}

func defaultTo(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

// ignoreRefusal keeps errors that a retry can solve. The others are only reported.
func ignoreRefusal(err error) error {
	if meta.IsNoMatchError(err) || errors.IsNotFound(err) || errors.IsForbidden(err) || errors.IsInvalid(err) {
		return nil
	}
	return err
}

// removeUnusedCertificates removes what is left from a pooler or an issuer that the specification no
// longer has
func (r *BGClusterReconciler) removeUnusedCertificates(ctx context.Context, bgCluster *bestgresv1.BGCluster, servers []tlsServer, group *corev1.SecretList) error {
	if bgCluster.Spec.Pooler == nil {
		name := metav1.ObjectMeta{Name: servedSecretName(pgbouncer.Name(bgCluster.Name)), Namespace: bgCluster.Namespace}
		if err := r.deleteOwned(ctx, bgCluster, &corev1.Secret{ObjectMeta: name}); err != nil {
			return err
		}
	}
	kept := []corev1.Secret{}
	for i := range group.Items {
		secret := &group.Items[i]
		server := secret.Labels[tlsServerLabel]
		own := server == bgCluster.Name || server == pgbouncer.Name(bgCluster.Name)
		wanted := secret.Name == sourceSecretName(bgCluster.Spec.TLS, server) && slices.ContainsFunc(servers, func(s tlsServer) bool { return s.name == server })
		if secret.Labels[tlsKindLabel] != tlsIssued || !own || wanted {
			kept = append(kept, *secret)
			continue
		}
		// cert-manager would create the Secret again as long as there is a Certificate
		if secret.Name == issuedSecretName(server) {
			certificate := newCertificate(server, bgCluster.Namespace)
			if err := r.deleteOwned(ctx, bgCluster, certificate); err != nil && !meta.IsNoMatchError(err) {
				return err
			}
		}
		if err := r.Delete(ctx, secret); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	group.Items = kept
	return nil
}

func readServed(secret *corev1.Secret) certs.Served {
	at := func(annotation string) time.Time {
		parsed, _ := time.Parse(time.RFC3339, secret.Annotations[annotation])
		return parsed
	}
	return certs.Served{
		Pair:       certs.Pair{Certificate: secret.Data[certs.CertificateKey], Key: secret.Data[certs.PrivateKeyKey]},
		Trust:      secret.Data[certs.TrustKey],
		Members:    len(secret.Data[certs.MembersKey]) > 0,
		TrustAdded: at(trustAddedAnnotation),
		Changed:    at(tlsChangedAnnotation),
	}
}

func (r *BGClusterReconciler) writeServed(ctx context.Context, bgCluster *bestgresv1.BGCluster, server tlsServer, served certs.Served) error {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: servedSecretName(server.name), Namespace: bgCluster.Namespace}}
	return r.apply(ctx, bgCluster, secret, func() {
		secret.Type = corev1.SecretTypeTLS
		secret.Labels = maps.Clone(server.labels)
		secret.Labels[tlsGroupLabel] = patroniScope(bgCluster)
		secret.Labels[tlsKindLabel] = tlsServed
		if secret.Annotations == nil {
			secret.Annotations = map[string]string{}
		}
		secret.Annotations[trustAddedAnnotation] = served.TrustAdded.UTC().Format(time.RFC3339)
		secret.Annotations[tlsChangedAnnotation] = served.Changed.UTC().Format(time.RFC3339)
		secret.Data = map[string][]byte{certs.CertificateKey: served.Certificate, certs.PrivateKeyKey: served.Key}
		if len(served.Trust) > 0 {
			secret.Data[certs.TrustKey] = served.Trust
		}
		if served.Members {
			secret.Data[certs.MembersKey] = []byte("true")
		}
	})
}

// othersInGroup sums up how far the other servers are. Those without a bundle verify nothing yet.
func othersInGroup(group *corev1.SecretList, server tlsServer, trust []byte, now time.Time) certs.Others {
	others := certs.Others{Trust: true, Members: true, Switched: true}
	for i := range group.Items {
		secret := &group.Items[i]
		if secret.Labels[tlsKindLabel] != tlsServed || secret.Name == servedSecretName(server.name) || secret.DeletionTimestamp != nil {
			continue
		}
		other := readServed(secret)
		others.Trust = others.Trust && (len(other.Trust) == 0 || other.Trusts(trust, now))
		// A new CA does not matter here, because no certificate is from it yet
		others.Members = others.Members && (other.Members || len(other.Trust) > 0 && other.Trusts(nil, now))
		others.Switched = others.Switched && other.Check(trust, nil, now) == nil
	}
	return others
}

// allPodsMountCertificates is false while instances of an older version of the operator run. Those have
// a certificate that nobody can verify, so verifying would cut them off.
func (r *BGClusterReconciler) allPodsMountCertificates(ctx context.Context, bgCluster *bestgresv1.BGCluster) (bool, error) {
	labels := labelsForBGCluster(bgCluster)
	if sharded := bgCluster.Labels[bgClusterPartOfLabel]; sharded != "" {
		labels = map[string]string{bgClusterPartOfLabel: sharded}
	}
	pods := &corev1.PodList{}
	if err := r.uncached().List(ctx, pods, client.InNamespace(bgCluster.Namespace), client.MatchingLabels(labels)); err != nil {
		return false, err
	}
	for i := range pods.Items {
		if !slices.ContainsFunc(pods.Items[i].Spec.Volumes, func(volume corev1.Volume) bool { return volume.Name == tlsVolume }) {
			return false, nil
		}
	}
	return true, nil
}

// clustersInTLSGroup finds the clusters that use the certificate or CA in a Secret
func clustersInTLSGroup(secret client.Object, clusters *bestgresv1.BGClusterList) []ctrl.Request {
	requests := []ctrl.Request{}
	group := secret.GetLabels()[tlsGroupLabel]
	for i := range clusters.Items {
		spec := clusters.Items[i].Spec.TLS
		if group != "" && patroniScope(&clusters.Items[i]) == group || spec != nil && spec.SecretName == secret.GetName() {
			requests = append(requests, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&clusters.Items[i])})
		}
	}
	return requests
}

// certificateVolume holds the certificate of a server. The key is only readable for the user of the pod.
func certificateVolume(server string) corev1.Volume {
	return corev1.Volume{Name: tlsVolume, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
		SecretName: servedSecretName(server), DefaultMode: ptr.To[int32](0440),
	}}}
}

var certificateVolumeMount = corev1.VolumeMount{Name: tlsVolume, MountPath: certs.Dir, ReadOnly: true}

// addTLS adds the rules for logins, and how the instances connect to each other. verify is false while
// some instances have no certificate that can be verified. They then use "require", which starts to
// verify as soon as the file with the CAs exists, so that they need no second restart.
//
// The addresses of instances change, so their certificates cannot have them. The CA tells whether a
// server belongs to the cluster.
func addTLS(config map[string]interface{}, bgCluster *bestgresv1.BGCluster, verify bool) {
	if !managesCertificates(bgCluster) {
		return // Spilo has such rules itself
	}
	network, mode := "hostssl", "require"
	if bgCluster.Spec.TLS.PlaintextAllowed() {
		network = "host"
	}
	if verify {
		mode = "verify-ca"
	}
	// For the API of the other Patronis. These read a certificate only for TLS, which they start with when
	// all members can verify it. With a client certificate, "insecure" leaves out only the names.
	config["ctl"] = map[string]interface{}{
		"insecure": true, "cacert": certs.TrustFile, "certfile": certs.CertificateFile, "keyfile": certs.PrivateKeyFile,
	}
	postgresql := section(config, "postgresql")
	// The first rule that matches a login counts. Keep them in line with the image's entrypoint.py.
	postgresql["pg_hba"] = []string{
		"local all postgres peer",
		"local all all scram-sha-256",
		network + " all all all scram-sha-256",
		"hostssl replication all all scram-sha-256",
		// Patroni asks its own instance over the socket how far it is, before it runs pg_rewind. That must not take
		// the password: an old primary that missed a rotation only knows the previous one until it was rewound.
		"local replication standby peer map=bestgres_local",
	}
	postgresql["pg_ident"] = []string{"include_if_exists " + sso.IdentitiesFile, "bestgres_local postgres standby"}
	postgresql["use_unix_socket_repl"] = true
	if bgCluster.Spec.Authentication != nil {
		// Users with single sign-on, before the rules for passwords
		postgresql["pg_hba"] = append([]string{"include_if_exists " + sso.RulesFile}, postgresql["pg_hba"].([]string)...)
	}
	for _, user := range []string{"superuser", "replication"} {
		login := section(section(postgresql, "authentication"), user)
		login["sslmode"], login["sslrootcert"] = mode, certs.TrustFile
	}
	if _, sharded := citusGroup(bgCluster); sharded {
		parameters := section(postgresql, "parameters")
		// The last one counts if the user set these too
		own, _ := parameters["citus.node_conninfo"].(string)
		parameters["citus.node_conninfo"] = strings.TrimSpace(own + " sslmode=" + mode + " sslrootcert=" + certs.TrustFile)
	}
}

// verifyEnv makes PostgreSQL clients in a pod verify the server
func verifyEnv() []corev1.EnvVar {
	return []corev1.EnvVar{{Name: "PGSSLMODE", Value: "verify-full"}, {Name: "PGSSLROOTCERT", Value: certs.TrustFile}}
}
