# FIPS 140-3

```bash
helm upgrade --install bestgres-operator oci://ghcr.io/haptr3c/bestgres/charts/bestgres-operator -n bestgres \
  --reset-then-reuse-values --set fips=true
```

This selects images with `-fips` at the end of their tags. In them, validated modules do the cryptography:

| Module | Certificate | Used by |
|---|---|---|
| OpenSSL FIPS Provider 3.5.9 | [5586](https://csrc.nist.gov/projects/cryptographic-module-validation-program/certificate/5586), active until November 12, 2031 | PostgreSQL, Citus, PgBouncer, pgBackRest, Patroni |
| Go Cryptographic Module v1.26.0 | [5581](https://csrc.nist.gov/projects/cryptographic-module-validation-program/certificate/5581), active until November 12, 2031 | Operator, and its part in each database and pooler pod |

Both have overall level 1. They are open source and need no subscription. The status was checked on December 26, 2026. Check it again before you rely on it.

## What you can claim

**Accurate:** "Bestgres can be run in a mode where it uses the FIPS 140-3 validated modules OpenSSL FIPS Provider 3.5.9 (certificate 5586) and Go Cryptographic Module v1.26.0 (certificate 5581), with the exceptions listed below."

**Not accurate:** "Bestgres is FIPS 140-3 validated", "certified" or "compliant". NIST validates modules, not the products that use them. Bestgres has no certificate of its own, and no laboratory has reviewed how it uses the modules.

**Your platform matters.** A certificate lists the systems on which the module was tested. Our images use packages of Ubuntu 26.04, which neither certificate lists. The OpenSSL one lists Ubuntu 22.04 and 24.04 and Debian 11 and 12, all on x86-64, and no Linux on arm64. The Go one lists several Linux systems on both. The [CMVP Management Manual](https://csrc.nist.gov/csrc/media/Projects/cryptographic-module-validation-program/documents/fips%20140-3/FIPS-140-3-CMVP%20Management%20Manual.pdf), section 7.9.2, lets a user affirm that an unmodified level 1 module keeps its validation on another compatible system, but NIST then makes no statement about its correct operation or the strength of generated keys. Whether that is enough is for your assessor to decide.

Both modules are built from unmodified source with the commands of their security policies. The checksum file of the OpenSSL provider is made when the image is built, with `openssl fipsinstall -pedantic`. It holds no self-test results, so the module tests itself whenever a program loads it. The policy asks for the installation "on each platform", so tell your assessor that it happens once per image.

## What is not covered

- **Encryption of backups by pgBackRest** (`encryptionSecret`). AES-256 runs in the module, but the key is derived from the passphrase with a method that FIPS does not approve. Do not count it as FIPS encryption. Let the object storage encrypt the backups with validated cryptography, for example with [a KMS key](backup-protection.md), and use its FIPS endpoint, such as `s3-fips.us-east-1.amazonaws.com`.
- **Data on volumes.** PostgreSQL does not encrypt its files. Use a storage class that does so with a validated module.
- **Connections without TLS.** PostgreSQL and the pooler refuse them, unless you set [`spec.tls.mode: optional`](tls.md). Patroni's API between pods uses TLS once all instances of a cluster trust its CA, which takes some minutes after an upgrade.
- **`hmac()` and the `pgp_` functions of pgcrypto.** The hashes and ciphers come from the module, but pgcrypto combines them and derives keys itself.
- **Password logins.** PostgreSQL's SCRAM uses PBKDF2, HMAC and SHA-256 of the module, with a 128-bit salt and at least 1,000 iterations. NIST approves PBKDF2 for protecting stored data, so an assessor may question its use for logins.
- **Random numbers** are seeded by the kernel of the node. Run the nodes in FIPS mode too.
- **Your own images:** Spilo, other database or pooler images, and libraries in [extension images](extensions.md). A database or pooler pod whose OpenSSL has more than the FIPS provider does not start.
- **Clients.** They need their own validated cryptography.

MD5, SHA-1 and XXH3 still occur where they protect nothing, such as checksums of backup files and the `Content-MD5` header of S3.

## What changes

- `md5()` fails, also in indexes, generated columns and functions. Look for it before you switch. `sha256()` works.
- Roles with an MD5 password cannot log in. Find them with `SELECT rolname FROM pg_authid WHERE rolpassword LIKE 'md5%'` and set their passwords again.
- `scram_iterations` below 1,000 is refused.
- In pgcrypto, `crypt()`, `gen_salt()`, Blowfish, CAST5, and other algorithms that FIPS does not allow fail. So does `uuid_generate_v3()` of uuid-ossp.
- TLS uses P-256 and P-384 instead of X25519, and no ChaCha20. TLS 1.2 clients need the Extended Master Secret extension, which very old clients lack.
- RSA keys need at least 2,048 bits, and certificates cannot be signed with SHA-1.
- Each new program tests its module first, which takes a few milliseconds. Each new connection with TLS and a password took 5.4 instead of 5.1 ms in our test.

Switching on FIPS mode restarts the database pods like [any other image change](install.md#upgrade). Clusters with `spec.image.tag` need a tag with `-fips` first, or their pods stop with an explanation in the log. `databaseImage` cannot be a digest, because `-fips` is added to it.

## Check a running cluster

```bash
kubectl logs deployment/bestgres-operator -n bestgres | grep fipsMode
kubectl logs <database pod> | grep 'FIPS mode'
kubectl exec <database pod> -- openssl list -providers
```

The last one must show `fips` and `base`, and no `default`. The base provider reads and writes key files and has no cryptography of its own. In SQL, `SELECT fips_mode()` of pgcrypto returns true.

## Security fixes

The modules are frozen, because a changed module would no longer be the validated one. OpenSSL around the provider, with TLS and certificate parsing, still gets all fixes of Ubuntu. OpenSSL lists [the vulnerabilities in its validated providers](https://www.openssl-library.org/news/fips-cve/), and Go fixes its module [in new versions](https://go.dev/doc/security/fips140). If you do not need FIPS mode, leave it off to get every fix first.
