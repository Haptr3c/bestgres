# Extension images

Images with the files of one extension and nothing else. The operator mounts them next to the [database image](../postgres/README.md), see [the guide](../../docs/extensions.md).

```bash
make extension-images                                       # bestgres/pgvector:18 and bestgres/postgis:18
images/extensions/test.sh bestgres/postgres:18 bestgres/postgis:18 images/extensions/tests/postgis.sql
images/postgres/scan.sh bestgres/postgis:18 scan postgis    # SBOM, Trivy and Grype
```

They follow the approach of the database image:

- **Built with the server.** `docker-bake.hcl` compiles them in the build stage of the database image, so headers, compiler flags and Ubuntu packages match.
- **Only what is used.** PostGIS has no raster support, because GDAL would add dozens of libraries that parse untrusted files. GEOS, PROJ and SQLite are compiled from source and linked in, and the coordinate systems are embedded.
- **Nothing is hidden from scanners.** `package.sh` writes an SBOM of what was compiled, and keeps the metadata of the Ubuntu packages.
- **Checked before publishing.** CI uses each extension in the database image and fails if a finding, whatever its severity, already has a fix. It runs on each change and every Monday.

## Known findings

Grype lists five findings for SQLite 3.55.0 in the PostGIS image, two of them high: CVE-2026-152923 and CVE-2026-154739 to CVE-2026-154742. No release has the fixes yet. All five are in FTS5, the full-text search of SQLite, which is not compiled in, and the build fails if it ever is. PROJ uses SQLite only to read its embedded coordinate systems. The findings stay in the scan report until there is a fixed release.

## Published tags

| Tag | |
|---|---|
| `18` | Latest build for PostgreSQL 18, moves with every publish |
| `18-<version>-<date>.<run>.<attempt>` | One build, never reused. Use this or a digest in production |

They are signed and have a signed SBOM, [like the database image](../postgres/README.md#published-image).

## Making your own

| Path in the image | |
|---|---|
| `/share/extension/` | Control and SQL files |
| `/lib/` | The library of the extension, and every library it needs that the database image does not have. Link it with `-Wl,-rpath,'$ORIGIN'` so that they are found |

An extension in plain C needs little more than this:

```dockerfile
FROM <image with PostgreSQL 18 and its headers> AS build
COPY . /src
RUN make -C /src && make -C /src install DESTDIR=/out

FROM scratch
COPY --from=build /out/usr/lib/postgresql/18/lib/ /lib/
COPY --from=build /out/usr/lib/postgresql/18/share/extension/ /share/extension/
```

To add one to this directory, add a stage to `Dockerfile`, a target to `docker-bake.hcl`, a file to `tests/`, and its name to the lists in `.github/workflows/extensions.yml`.

## Updating

Change the version and the commit in `Dockerfile`.
