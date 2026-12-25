# syntax=docker/dockerfile:1
#
# Extension images: only the files of one extension, for one PostgreSQL major
# version. The operator mounts them read-only next to the database image, so
# nothing in them is ever run on its own. See README.md for the layout.
#
# Built with docker-bake.hcl, which passes in the build stage of the database
# image as "postgres". That way headers, compiler, flags and Ubuntu packages are
# the ones the server was built with.

# Each version is a git tag. The --checksum on its ADD line is the commit that
# the tag must point to, so change the two together.
ARG PGVECTOR_VERSION=1.0.0
ARG POSTGIS_VERSION=3.7.1
ARG GEOS_VERSION=3.15.1
ARG PROJ_VERSION=9.9.1
ARG SQLITE_VERSION=3.55.0

########################################################################
FROM postgres AS pgvector-build
ARG PGVECTOR_VERSION
ADD --checksum=5ffa949c3f286ec8fe3b37ec4c17dd24d2522afc https://github.com/pgvector/pgvector.git#v${PGVECTOR_VERSION} /src/pgvector
# OPTFLAGS replaces -march=native, which would tie the image to the build machine
RUN make -s -C /src/pgvector -j"$(nproc)" OPTFLAGS="" \
 && make -s -C /src/pgvector install DESTDIR=/out
COPY package.sh /src/
RUN bash /src/package.sh /out /rootfs \
      "pgvector ${PGVECTOR_VERSION} pgvector:pgvector pgvector/pgvector v${PGVECTOR_VERSION}"

FROM scratch AS pgvector
COPY --from=pgvector-build /rootfs/ /

########################################################################
# PostGIS without raster, because GDAL would add dozens of libraries that parse
# untrusted files. GEOS and PROJ are linked into the PostGIS libraries. libxml2
# and the C and C++ runtimes come from the database image.
FROM postgres AS postgis-libs
RUN apt-get install -y --no-install-recommends \
      autoconf automake cmake g++ libgmp-dev libjson-c-dev libprotobuf-c-dev libtool \
      libtool-bin ninja-build patchelf protobuf-c-compiler
ENV CXXFLAGS="-O2 -g0 -fPIC -fvisibility=hidden -fstack-protector-strong -D_FORTIFY_SOURCE=3"

FROM postgis-libs AS geos
ARG GEOS_VERSION
ADD --checksum=355bdf141fbe22ba87d80c8324fc23213bfe7bcd https://github.com/libgeos/geos.git#${GEOS_VERSION} /src/geos
RUN cmake -S /src/geos -B /build -G Ninja -DCMAKE_BUILD_TYPE=None -DCMAKE_INSTALL_PREFIX=/opt/gis \
      -DCMAKE_INSTALL_LIBDIR=lib -DBUILD_SHARED_LIBS=OFF -DBUILD_TESTING=OFF -DBUILD_GEOSOP=OFF \
 && ninja -C /build install

# PROJ reads its coordinate systems with SQLite. Only what that takes is built in.
FROM postgis-libs AS sqlite
ARG SQLITE_VERSION
ADD --checksum=65ceee7c97b1ec3db2c2e76a78f3c254abc1d473 https://github.com/sqlite/sqlite.git#version-${SQLITE_VERSION} /src/sqlite
RUN cd /src/sqlite \
 && CFLAGS="${CFLAGS} -fPIC -fvisibility=hidden -DSQLITE_DQS=0 -DSQLITE_OMIT_LOAD_EXTENSION -DSQLITE_OMIT_DEPRECATED" \
      ./configure --prefix=/opt/gis --disable-shared --disable-tcl --disable-readline --disable-load-extension \
 && make -s -j"$(nproc)" \
 && make -s install

FROM postgis-libs AS proj
COPY --from=sqlite /opt/gis/ /opt/gis/
ARG PROJ_VERSION
ADD --checksum=d1010a905d16ba495afd2c0f2c5af871cf1210e2 https://github.com/OSGeo/PROJ.git#${PROJ_VERSION} /src/proj
# The coordinate system database is embedded, so there is no data directory to find
RUN PATH="/opt/gis/bin:${PATH}" cmake -S /src/proj -B /build -G Ninja -DCMAKE_PREFIX_PATH=/opt/gis -DCMAKE_BUILD_TYPE=None -DCMAKE_INSTALL_PREFIX=/opt/gis \
      -DCMAKE_INSTALL_LIBDIR=lib -DBUILD_SHARED_LIBS=OFF -DBUILD_TESTING=OFF -DBUILD_APPS=OFF \
      -DENABLE_CURL=OFF -DENABLE_TIFF=OFF -DEMBED_RESOURCE_FILES=ON -DUSE_ONLY_EMBEDDED_RESOURCE_FILES=ON \
 && ninja -C /build install

FROM postgis-libs AS postgis-build
ARG POSTGIS_VERSION GEOS_VERSION PROJ_VERSION SQLITE_VERSION
ADD --checksum=34d97bf76f9b9ce8f86c996f8a913f9a1fed56fd https://github.com/postgis/postgis.git#${POSTGIS_VERSION} /src/postgis
COPY --from=geos /opt/gis/ /opt/gis/
COPY --from=proj /opt/gis/ /opt/gis/
# --static lists what the static GEOS and PROJ need themselves
RUN cd /src/postgis \
 && ./autogen.sh \
 && PKG_CONFIG="pkg-config --static" PKG_CONFIG_PATH=/opt/gis/lib/pkgconfig \
    LDFLAGS="${LDFLAGS} -L/opt/gis/lib -Wl,--exclude-libs,ALL" \
      ./configure --without-raster --without-sfcgal --without-gui --without-interrupt-tests \
 && make -s -j"$(nproc)" \
 && make -s install DESTDIR=/out
COPY package.sh /src/
RUN rm -f /out/usr/lib/postgresql/*/share/extension/{address_standardizer,postgis_tiger_geocoder}* \
 && bash /src/package.sh /out /rootfs \
      "postgis ${POSTGIS_VERSION} postgis:postgis postgis/postgis ${POSTGIS_VERSION}" \
      "geos ${GEOS_VERSION} libgeos:geos libgeos/geos ${GEOS_VERSION}" \
      "proj ${PROJ_VERSION} osgeo:proj OSGeo/PROJ ${PROJ_VERSION}" \
      "sqlite ${SQLITE_VERSION} sqlite:sqlite sqlite/sqlite version-${SQLITE_VERSION}" \
      -- libgmp10 libjson-c5 libprotobuf-c1
# README.md says that findings in FTS5, the full-text search of SQLite, do not apply
RUN if grep -qi fts5 /rootfs/lib/*; then echo "SQLite was built with FTS5" >&2; exit 1; fi

FROM scratch AS postgis
COPY --from=postgis-build /rootfs/ /
