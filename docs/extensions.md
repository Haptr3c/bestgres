# Extensions

Add an extension to a cluster by naming an image that has its files. The operator mounts the image next to the database, so the database image stays small and does not have to be rebuilt.

```yaml
apiVersion: bestgres.io/v1
kind: BGCluster
metadata:
  name: app
spec:
  extensions:
  - name: pgvector
    image: ghcr.io/haptr3c/bestgres/pgvector:18
    create: [vector]
  - name: postgis
    image: ghcr.io/haptr3c/bestgres/postgis:18
    create: [postgis, postgis_topology]
    databases: [gis]
```

`kubectl get bgcluster app -o jsonpath='{.status.extensions}'` shows whether each one is ready, or what is wrong.

## Requirements

- PostgreSQL 18 or later, as in the Bestgres database image
- Kubernetes 1.35 or later, with containerd 2.1 or CRI-O 1.31 or later
- An extension image for the same PostgreSQL major version, Linux distribution and architecture as the database image

## Fields

| Field | |
|---|---|
| `name` | Unique in the cluster. The image is mounted at `/extensions/<name>`, read-only |
| `image` | Use a dated tag or a digest in production, so that restarts do not change the version |
| `imagePullPolicy` | `Always`, `IfNotPresent` or `Never`, as for containers |
| `create` | Extensions to create. Without it, run `CREATE EXTENSION` yourself |
| `databases` | Where to create them. The default is `postgres`, or `spec.database` in a sharded cluster. A database that does not exist yet gets them once it does |
| `sharedPreloadLibraries` | Libraries that Postgres has to load when it starts, for extensions that ask for it |

`bootstrapSQL` runs after the extensions are created, so it can use them.

## Changes to a running cluster

Every change to the images restarts the instances one after the other. With one instance, the database is down for that time.

- **Update:** change `image`. When all instances have the new image, the operator runs `ALTER EXTENSION ... UPDATE` for everything in `create`.
- **Wrong image name:** the update stops at the first instance and the others keep running. The status names the image that cannot be pulled. Correct it, and the update continues.
- **New PostgreSQL major version:** change `spec.image` and the extension images in one step, see [the guide](./operations.md#upgrade-to-a-new-major-version).
- **Remove:** run `DROP EXTENSION` first, then remove the entry. The operator never drops an extension, because that deletes the columns that use it. If you remove only the entry, queries that need the extension fail until you add it again.
- **Restore from a backup:** give the new cluster the same extensions as the source.

## Sharded clusters

Set `spec.extensions` on the `BGShardedCluster`, not on the coordinator or the workers. All members mount the images. The extensions are created on the coordinator, and Citus creates them on the workers, including workers that are added later.

A change restarts the members one after the other, the coordinator first. After each one, Citus can take up to two minutes to find it again, and the status can show errors about nodes that are out of sync until it has.

## Available images

| Image | Contents |
|---|---|
| `ghcr.io/haptr3c/bestgres/pgvector` | [pgvector](https://github.com/pgvector/pgvector) |
| `ghcr.io/haptr3c/bestgres/postgis` | [PostGIS](https://postgis.net) with topology. Raster, SFCGAL, the address standardizer and the TIGER geocoder are left out |

See [images/extensions](../images/extensions/README.md) for how they are built and how to make your own.
