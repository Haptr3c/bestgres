# Security policy

## Report a vulnerability

Report it privately with [GitHub's form](https://github.com/Haptr3c/bestgres/security/advisories/new), not in a public issue. Only the maintainers can see it. Please include:

- the version of the operator and the database image
- what an attacker needs, and what they get
- the steps, or a manifest, that show it

We confirm the report there, tell you what we find, and agree with you on when to publish. We credit you in the advisory, unless you prefer not to be named. There is no guaranteed response time and no bug bounty.

**What counts:** the operator, the Helm chart, the images published from this repository, and the workflows that build them. For a flaw in PostgreSQL, Citus, Patroni, pgBackRest or PgBouncer itself, please tell that project first, and tell us too if a Bestgres image has it. [Known gaps](docs/security/controls.md#gaps) are public, so you do not have to report them, but a new way to use one is welcome.

## Supported versions

Only the newest release gets fixes. Bestgres is before version 1.0, so a fix can come with other changes.

## How fixes reach you

| Part | How it is updated |
|---|---|
| Operator and chart | A new release. [Upgrade](docs/install.md#upgrade) with Helm |
| Database image | Rebuilt and scanned every Monday and on every change. **Running clusters do not get a new build by themselves:** the chart names one dated build. Set `databaseImage` in the chart, or `spec.image.tag` of a cluster, to a newer [dated tag](images/postgres/README.md#published-image), or upgrade to the next release |
| Extension images | The same, with the image of each entry in `spec.extensions` |

Vulnerabilities in Bestgres itself are published as [GitHub security advisories](https://github.com/Haptr3c/bestgres/security/advisories). To hear about them, choose *Watch*, *Custom*, *Security alerts* on the repository.

## More

- [Threat model](docs/security/threat-model.md): what Bestgres protects against, and what it does not
- [Controls](docs/security/controls.md): how it relates to CIS, STIG, SOC 2, HIPAA and PCI DSS, with the gaps
- [Verify where an image came from](docs/install.md#verify-where-an-image-came-from)
