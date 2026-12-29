# Comparison with StackGres

[StackGres](https://stackgres.io) also runs sharded Citus on Kubernetes. It has more features, such as a web console. Bestgres aims for a smaller attack surface.

| | Bestgres | StackGres 1.19.8 |
|---|---|---|
| Base of the database image | Ubuntu 26.04 LTS packages, no distribution base image | Red Hat Enterprise Linux 8.10 |
| Critical / high findings in the database image | 0 / 0 | 0 / 204 |
| Critical / high findings in the operator image | 0 / 0 | 0 / 20 |
| Findings with a fix, database / operator image | 0 / 0 | 54 / 57 |
| Permissions of the operator | Role in one namespace | ClusterRole, including `pods/exec` |
| Admission webhooks | none | validating and mutating |

<sub>Default installations on 2026-12-25, both scanned with Trivy 0.77.0. The database images are `ghcr.io/haptr3c/bestgres/postgres` and `quay.io/ongres/patroni:v4.1.5-pg18.7-build-6.60`. Scan results change daily, so scan the versions you compare.</sub>
