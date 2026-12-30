# Bestgres database image

PostgreSQL 18 or 19, Citus, Patroni, pgBackRest, pgAudit, pg_repack and PgBouncer, without a package manager, bash, coreutils, perl or pip. It runs as uid and gid 999 with a read-only root filesystem and no capabilities.

```bash
make postgres-image                                # bestgres/postgres:18
images/postgres/scan.sh bestgres/postgres:18 scan  # SBOM, Trivy and Grype
# PostgreSQL 19
docker build $(sed 's/^/--build-arg /' images/postgres/versions/19.env) -t bestgres/postgres:19 images/postgres
```

## How findings stay low

- **Compiled for what we use.** PostgreSQL has no LDAP, GSSAPI, PAM, XML or LLVM JIT support, and Citus has no libcurl. Contrib extensions are included, except those that need Perl, Python or XML.
- **Assembled from scratch.** `packages.txt` lists every Ubuntu 26.04 LTS package in the image and what needs it. The build fails if a program needs a library that is missing.
- **Nothing is hidden from scanners.** Package metadata is kept, and `sbom.cdx.json` declares Citus, pgBackRest, pgAudit, pg_repack and PgBouncer, which scanners cannot recognise. The scan also checks that the SBOM lists all main components.
- **Rebuilt every week.** CI scans on each change and every Monday, and fails if any finding, whatever its severity, already has a fix. Findings without a fix are reported in the job summary and do not fail the build.

## FIPS image

`--target fips` builds the same image, except that OpenSSL can use nothing but the validated OpenSSL FIPS Provider. [docs/fips.md](../../docs/fips.md) says what that covers. `tests/fips.sh <image>` checks it.

The provider stays at the version of its certificate when OpenSSL is updated, so change `FIPS_PROVIDER_VERSION` only to another validated version. Scanners cannot tell which findings in OpenSSL apply to the provider, so the SBOM lists it as `openssl-fips-provider`, which they do not match. OpenSSL has [a list of those that do](https://www.openssl-library.org/news/fips-cve/).

## Published image

Every change on `main` and every Monday run publishes the scanned image for amd64 and arm64 to `ghcr.io/haptr3c/bestgres/postgres`. Nothing is published if the scan fails.

| Tag | |
|---|---|
| `18`, `19` | Latest build of a major version, moves with every publish |
| `18.7-<date>.<run>.<attempt>` | One build, never reused. Use this or a digest in production |
| Each of these with `-fips` | The [FIPS image](#fips-image) of the same build |

Each image has a signed statement of how it was built, and a signed SBOM for each platform. The major version only moves to a new build after both were checked. See [how to verify them](../../docs/install.md#verify-where-an-image-came-from). The scan reports are attached to the workflow run.

## Contract with the operator

| | |
|---|---|
| Entrypoint | `/launch.sh init` writes the Patroni configuration and runs Patroni |
| Data | `$PGROOT/data`, by default `/home/postgres/pgdata/pgroot/data` |
| Writable mounts | `/home/postgres/pgdata`, `/run/postgresql` and `/tmp` |
| Required variables | `SCOPE`, `POD_NAME`, `POD_IP`, `PGPASSWORD_SUPERUSER`, `PGPASSWORD_STANDBY` |
| Optional variables | `POD_NAMESPACE`, `PGROOT`, `PGUSER_ADMIN` with `PGPASSWORD_ADMIN`, `PGUSER_SUPERUSER`, `PGUSER_STANDBY`, `KUBERNETES_*` |
| Extra configuration | `SPILO_CONFIGURATION`, YAML that is merged over the generated Patroni configuration. `PATRONI_*` variables win over both |
| TLS | Required for network connections. Self-signed certificate by default, set `SSL_CERTIFICATE_FILE` and `SSL_PRIVATE_KEY_FILE` to use another one, as the operator does. `SSL_CA_FILE` is the CA for client certificates |
| Access | Local socket as `postgres` by peer authentication, everything else by SCRAM password. `sso_hba.conf` and `sso_ident.conf` in `/run/postgresql` can add [rules](../../docs/single-sign-on.md) before these |
| OAuth | The library `bestgres_oauth` asks a program at the socket `/run/postgresql/.bestgres-oauth` about each token, see [its source](validator/bestgres_oauth.c) |
| Patroni API | Calls that change the cluster need a password that is derived from the superuser's, and all but `/failsafe` must come from a cluster member. With a certificate in `PATRONI_RESTAPI_CERTFILE`, as the operator sets it, reads need the password too. `patronictl` inside the pod sends it by itself |

The variable names follow Spilo, but data directories do not carry over from a Spilo cluster. Move data with `pg_dump` or logical replication.

## Updating

- PostgreSQL, Citus, pgBackRest, pgAudit, pg_repack, PgBouncer: change the version and the commit in `Dockerfile`, and in `versions` for the other major versions. The image for 19 has no pg_repack, because PostgreSQL has its own `REPACK` command since then. The build fails if one of [the patches](patches) for PostgreSQL, Citus or PgBouncer no longer applies. Each one describes its problem. Remove it once upstream has fixed that.
- Patroni: change `requirements.in` and compile it with the command written there. The build fails if one of [its patches](patches) no longer applies.
- Ubuntu packages: rebuild with `--no-cache`.
- Scanners: change the version and the hashes in `scan.sh`.

To build behind a proxy that re-signs TLS, add `--secret id=ca_bundle,src=<CA file>`.
