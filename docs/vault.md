# HashiCorp Vault

Bestgres can talk to Vault directly, without another operator in between. All of this is optional. Without Vault, Bestgres [generates and rotates passwords itself](users.md).

| From Vault | Setting |
|---|---|
| Passwords that you keep in a key-value engine | `users[].vault` and `credentials.vault` |
| Short-lived users from the database engine | `users[].vaultConnection` |
| Server certificates from a PKI engine | `tls.vault` |

You can mix them with everything else. For example, one user can have a password from Vault, and another one a password that Bestgres rotates.

## Connect to Vault

The operator logs in with Vault's Kubernetes authentication, as the ServiceAccount `<cluster>.vault` that it creates for every cluster. So a policy in Vault can give each cluster only its own secrets, and the database pods get no access at all.

```bash
vault auth enable kubernetes
vault write auth/kubernetes/config kubernetes_host=https://kubernetes.default.svc
vault policy write shop - <<'HCL'
path "secret/data/shop/*" { capabilities = ["read"] }
HCL
vault write auth/kubernetes/role/shop audience=vault token_policies=shop token_ttl=10m \
  bound_service_account_names=shop.vault bound_service_account_namespaces=team-a

kubectl create configmap vault-ca -n team-a --from-file=ca.crt=vault-ca.pem
```

```yaml
apiVersion: bestgres.io/v1
kind: BGCluster
metadata: {name: shop, namespace: team-a}
spec:
  vault:
    address: https://vault.vault.svc:8200
    role: shop
    caConfigMap: {name: vault-ca}   # the CA of Vault's own certificate
    # authMount: kubernetes         # these are the defaults
    # audience: vault
    # namespace: team-a             # only in Vault Enterprise
```

- Set `audience` in the role. Vault then accepts only tokens that were made for it, and not the one that a pod has.
- Vault itself needs the right to check tokens, which is the ClusterRole `system:auth-delegator`. See [Vault's documentation](https://developer.hashicorp.com/vault/docs/auth/kubernetes).
- The address has to start with `https`. If a server answers with a redirect, use the address that forwards to the active one.

## Passwords

```yaml
spec:
  credentials:
    vault: {path: shop/builtin}     # any of superuser-password, replication-password and admin-password
  users:
    - name: reporting
      vault: {path: shop/reporting, key: password}
      # mount: secret and version: 2 are the defaults
```

- Bestgres looks for changes every minute. A new password then replaces the old one in the database without a grace period, and without a restart.
- Rotate these passwords in Vault. For a rotation that never interrupts an application, use a user without `vault` and set `rotateEvery`, or use short-lived users.
- If a secret disappears, or Vault does not answer, the database keeps the last password. The status of the cluster shows why after about 10 minutes, or at once if Vault refuses.
- **A copy of each password is in a Kubernetes Secret**, because the database pods read it from there. Keep these Secrets [protected](users.md#where-passwords-are).

## Short-lived users

With Vault's database engine, every application instance gets its own database user, which Vault deletes after a while. Bestgres creates the user that Vault needs for that, writes the connection to Vault, and updates it after each rotation.

```yaml
spec:
  users:
    - {name: app, login: none}        # holds the rights
    - name: vault
      createRole: true
      adminOf: [app]                  # can give app to others, but has no rights of it
      rotateEvery: 720h
      vaultConnection: {name: shop, allowedRoles: [shop-app]}
```

Add `path "database/config/shop" { capabilities = ["create", "update"] }` to the policy, and create the role in Vault:

```bash
vault secrets enable database
vault write database/roles/shop-app db_name=shop default_ttl=1h max_ttl=24h creation_statements="
  CREATE ROLE \"{{name}}\" LOGIN PASSWORD '{{password}}' VALID UNTIL '{{expiration}}' IN ROLE app;
  ALTER ROLE \"{{name}}\" SET role = 'app';"
vault read database/creds/shop-app
```

- `SET role` makes the tables that a short-lived user creates belong to `app`. Otherwise Vault cannot delete the user.
- Vault gets a certificate check and only sends hashes of passwords to PostgreSQL. The logins work through the [pooler](pooling.md) too.
- Do not use `rotate-root` in Vault. Bestgres rotates this password, and would set it back.
- Vault has to reach the primary on port 5432. Add it to [`networkPolicy.clients`](network.md). If it runs outside the Kubernetes cluster, set `vaultConnection.address`, and add that name to `tls.dnsNames`.
- If you take a role out of `adminOf`, the short-lived users lose it too.
- This does not work with a `BGShardedCluster`.

## Certificates

```yaml
spec:
  tls:
    vault: {mount: pki-databases, role: db}
```

Add `path "pki-databases/sign/db" { capabilities = ["create", "update"] }` to the policy. For the cluster `shop` in the namespace `team-a`, the role can be:

```bash
vault write pki-databases/roles/db key_type=ec key_bits=256 ttl=720h max_ttl=720h \
  allow_bare_domains=true allow_glob_domains=true \
  allowed_domains='shop,shop-*,*.team-a,*.team-a.svc,*.team-a.svc.cluster.local'
```

- **Use a PKI engine that is only for the servers of databases.** The members of a cluster recognise each other by the CA, so anyone who can get a certificate from it can pose as one of them. Do not use it for client certificates either.
- The private key is created in the operator and never sent to Vault.
- The operator renews a certificate after two thirds of its lifetime, without a restart. It has to be valid for at least 2 hours.
- PostgreSQL clients need the root CA. If the engine has only an intermediate one, import the root next to it: `vault write pki-databases/issuers/import/cert pem_bundle=@root.pem`.

## Sharded clusters

Set `spec.vault` on the `BGShardedCluster`. All members share the ServiceAccount `<name>.vault`. Passwords and certificates work as above, and all members change a password at the same moment.

## If something does not work

`kubectl get bgcluster` shows the reason that Vault gives. For the users, see `.status.users`. The operator tries again after 30 seconds, then less often, up to every 5 minutes.

Tested with Vault 2.2.3. Not tested: Vault Enterprise with namespaces, and OpenBao.
