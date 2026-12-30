# syntax=docker/dockerfile:1
#
# Bestgres database image: PostgreSQL, Citus, Patroni, pgBackRest, pgAudit,
# pg_repack and PgBouncer.
#
# PostgreSQL, Citus, pgBackRest, pgAudit, pg_repack and PgBouncer are
# compiled with only the features we use.
# The final image starts from scratch and holds a short list of Ubuntu LTS
# packages, unpacked with their dpkg metadata so vulnerability scanners still
# see them. There is no package manager, bash, coreutils, perl or pip.
# See README.md for how it is configured.

ARG UBUNTU=ubuntu:26.04@sha256:a8417def3fc37c2d8cf513fe69ef871d415a45a27847779fae461c5047710edd

# Each version is a git tag, and the commit that the tag must point to. For another major version of
# PostgreSQL, pass the arguments in versions/<major>.env, see README.md.
ARG PG_MAJOR=18
ARG POSTGRES_TAG=REL_18_7
ARG POSTGRES_COMMIT=f5c41f6681c910b3f69951bf6fb97c6d74605d25
ARG CITUS_VERSION=14.4.1
ARG CITUS_COMMIT=94c54d66c241023b4233bf4572cac6f2ed88c229
ARG PGBACKREST_VERSION=2.60.2
ARG PGBOUNCER_TAG=pgbouncer_1_26_2
ARG PGAUDIT_VERSION=18.1
ARG PGAUDIT_COMMIT=91b7db030d44c1b5585f851de1923eeec1b2d625
ARG PG_REPACK_VERSION=1.5.3
# pg_repack is only needed before PostgreSQL 19, which can do the same itself
ARG WITH_PG_REPACK=yes
# Only in the FIPS image, see the stage openssl-fips
ARG FIPS_PROVIDER_VERSION=3.5.9

########################################################################
FROM ${UBUNTU} AS base
SHELL ["/bin/bash", "-euo", "pipefail", "-c"]
ENV DEBIAN_FRONTEND=noninteractive LC_ALL=C.UTF-8

RUN apt-get update \
 && apt-get dist-upgrade -y \
 && apt-get install -y --no-install-recommends \
      bison ca-certificates flex gcc libbz2-dev libc6-dev libevent-dev libicu-dev liblz4-dev \
      libreadline-dev libssl-dev libxml2-dev libzstd-dev make meson patch perl \
      pkgconf python3-dev python3-venv python3-yaml uuid-dev zlib1g-dev

ARG PG_MAJOR
ENV PG_PREFIX=/usr/lib/postgresql/${PG_MAJOR}
ENV PATH=${PG_PREFIX}/bin:${PATH} \
    CFLAGS="-O2 -g0 -fstack-protector-strong -D_FORTIFY_SOURCE=3" \
    LDFLAGS="-Wl,-z,relro,-z,now"

########################################################################
# PostgreSQL
FROM base AS postgres
ARG POSTGRES_TAG POSTGRES_COMMIT
ADD --checksum=${POSTGRES_COMMIT} https://github.com/postgres/postgres.git#${POSTGRES_TAG} /src/postgres
COPY patches/postgres-*.patch /src/patches/
RUN cd /src/postgres \
 && patch -p1 --fuzz=0 < /src/patches/postgres-scram-from-openssl.patch \
 && sed -i 's|^#define DEFAULT_PGSOCKET_DIR .*|#define DEFAULT_PGSOCKET_DIR "/run/postgresql"|' src/include/pg_config_manual.h \
 && grep -q '"/run/postgresql"' src/include/pg_config_manual.h \
 && ./configure --prefix="${PG_PREFIX}" \
      --with-icu --with-lz4 --with-openssl --with-uuid=e2fs --with-zstd \
      --with-system-tzdata=/usr/share/zoneinfo \
 && make -s -j"$(nproc)" MAKELEVEL=0 \
 && make -s install \
 && make -s -j"$(nproc)" -C contrib \
 && make -s -C contrib install

########################################################################
# Citus. libcurl is only used for anonymous usage statistics.
FROM postgres AS citus
ARG CITUS_VERSION CITUS_COMMIT
ADD --checksum=${CITUS_COMMIT} https://github.com/citusdata/citus.git#v${CITUS_VERSION} /src/citus
# A git checkout sets file times in no particular order. If configure ends up
# older than configure.ac, make tries to regenerate it with autoconf.
# The step from Citus 14.4 to 15 goes through the downgrade scripts to 14.0.
# The headers of PostgreSQL 19 use the C23 name of typeof_unqual, but Citus is compiled as C99.
COPY patches/citus-*.patch /src/patches/
RUN cd /src/citus \
 && for patch in /src/patches/citus-*.patch; do patch -p1 --fuzz=0 < "$patch" || exit 1; done \
 && touch configure \
 && ./configure --without-libcurl CPPFLAGS=-Dtypeof_unqual=__typeof_unqual__ \
 && make -s -j"$(nproc)" extension \
 && make -s install-extension DESTDIR=/out \
 && make -s install-downgrades DESTDIR=/out

########################################################################
# pgBackRest
FROM postgres AS pgbackrest
ARG PGBACKREST_VERSION
ADD --checksum=82d723fd00c246b7339e1d51285785d907a404cc https://github.com/pgbackrest/pgbackrest.git#release/${PGBACKREST_VERSION} /src/pgbackrest
RUN PKG_CONFIG_PATH="${PG_PREFIX}/lib/pkgconfig" \
      meson setup /src/pgbackrest-build /src/pgbackrest \
        -Dlibssh2=disabled -Dlibsystemd=disabled -Dlibzstd=enabled \
 && ninja -C /src/pgbackrest-build src/pgbackrest \
 && install -D -m 0755 /src/pgbackrest-build/src/pgbackrest /out/usr/bin/pgbackrest

########################################################################
# PgBouncer. It runs in pods of its own, from the same image.
FROM base AS pgbouncer
ARG PGBOUNCER_TAG
ADD --checksum=b346c7d623d50fd0e681ef4b9fded0da249a2d78 https://github.com/pgbouncer/pgbouncer.git#${PGBOUNCER_TAG} /src/pgbouncer
COPY patches/pgbouncer-*.patch /src/patches/
RUN patch -d /src/pgbouncer -p1 --fuzz=0 < /src/patches/pgbouncer-crypto-from-openssl.patch \
 && meson setup /src/pgbouncer-build /src/pgbouncer \
        -Dcares=disabled -Dldap=disabled -Dopenssl=enabled -Dpam=disabled -Dsystemd=disabled \
 && ninja -C /src/pgbouncer-build pgbouncer \
 && install -D -m 0755 /src/pgbouncer-build/pgbouncer /out/usr/bin/pgbouncer

########################################################################
# pgAudit. Only loaded in clusters that turn audit logging on.
FROM postgres AS pgaudit
ARG PGAUDIT_VERSION PGAUDIT_COMMIT
ADD --checksum=${PGAUDIT_COMMIT} https://github.com/pgaudit/pgaudit.git#${PGAUDIT_VERSION} /src/pgaudit
RUN make -s -C /src/pgaudit USE_PGXS=1 \
 && make -s -C /src/pgaudit install USE_PGXS=1 DESTDIR=/out

########################################################################
# pg_repack
FROM postgres AS pgrepack
ARG PG_REPACK_VERSION WITH_PG_REPACK
ADD --checksum=6902ab313aeb49227867087dca99cf107f7be23b https://github.com/reorg/pg_repack.git#ver_${PG_REPACK_VERSION} /src/pg_repack
RUN mkdir -p /out \
 && if [ "${WITH_PG_REPACK}" = yes ]; then \
      make -s -C /src/pg_repack && make -s -C /src/pg_repack install DESTDIR=/out; fi

########################################################################
# Our library for OAuth logins. It asks the controller in the pod about each token.
FROM postgres AS validator
COPY validator/ /src/validator/
RUN make -s -C /src/validator CFLAGS="${CFLAGS} -Wall -Werror" with_llvm=no install DESTDIR=/out

########################################################################
# Patroni, with every dependency pinned by hash. To build behind a proxy that
# re-signs TLS, pass its CA with --secret id=ca_bundle,src=<file>.
FROM postgres AS patroni
COPY requirements.txt /src/requirements.txt
COPY patches/patroni-*.patch /src/patches/
RUN --mount=type=secret,id=ca_bundle \
    if [ -f /run/secrets/ca_bundle ]; then export PIP_CERT=/run/secrets/ca_bundle; fi \
 && python3 -m venv /src/pip \
 && /usr/bin/python3.14 -m venv --without-pip /opt/patroni \
 && LD_LIBRARY_PATH="${PG_PREFIX}/lib" /src/pip/bin/pip --python /opt/patroni/bin/python install \
      --no-cache-dir --no-compile --require-hashes --no-binary psycopg2 -r /src/requirements.txt \
 && for name in failsafe-only-without-api late-lease-update citus-events-from-new-pods reads-need-password limit-stop-before-rewind; do \
      patch -d /opt/patroni/lib/python3.14/site-packages -p1 --fuzz=0 < "/src/patches/patroni-$name.patch"; \
    done

########################################################################
# Unpack the runtime packages into an empty root filesystem.
FROM postgres AS rootfs
COPY packages.txt build-rootfs.sh /src/
RUN bash /src/build-rootfs.sh /src/packages.txt /rootfs

COPY --from=citus /out/ /out/
COPY --from=pgbackrest /out/ /out/
COPY --from=pgbouncer /out/ /out/
COPY --from=pgaudit /out/ /out/
COPY --from=pgrepack /out/ /out/
COPY --from=validator /out/ /out/
COPY --from=patroni /opt/patroni/ /out/opt/patroni/
RUN cp -a "${PG_PREFIX}"/{bin,lib,share} "/out${PG_PREFIX}/" \
 && cd "/out${PG_PREFIX}" \
 && rm -rf include lib/pgxs lib/pkgconfig share/doc share/man bin/{ecpg,pg_config} \
 && find lib -name '*.a' -delete \
 && find /out -type f \( -name '*.so*' -o -path '*/bin/*' \) \
      -exec sh -c 'if head -c4 "$1" | grep -q ELF; then strip --strip-unneeded "$1"; fi' _ {} \; \
 && find /out -name __pycache__ -prune -exec rm -rf {} + \
 && cp -a /out/. /rootfs/
COPY rootfs/ /rootfs/
# Scanners cannot recognise these binaries, so describe them in an SBOM fragment.
ARG CITUS_VERSION PGBACKREST_VERSION PG_REPACK_VERSION WITH_PG_REPACK PGBOUNCER_TAG PGAUDIT_VERSION
COPY sbom.cdx.json /src/
RUN mkdir -p /rootfs/usr/share/sbom \
 && pgbouncer_version=${PGBOUNCER_TAG#pgbouncer_} \
 && if [ "${WITH_PG_REPACK}" != yes ]; then python3 -c 'import json; p = "/src/sbom.cdx.json"; s = json.load(open(p)); s["components"] = [c for c in s["components"] if c["name"] != "pg_repack"]; json.dump(s, open(p, "w"))'; fi \
 && sed -e "s/@CITUS_VERSION@/${CITUS_VERSION}/g" -e "s/@PGBACKREST_VERSION@/${PGBACKREST_VERSION}/g" \
      -e "s/@PG_REPACK_VERSION@/${PG_REPACK_VERSION}/g" -e "s/@PGAUDIT_VERSION@/${PGAUDIT_VERSION}/g" \
      -e "s/@PGBOUNCER_VERSION@/${pgbouncer_version//_/.}/g" -e "s/@PGBOUNCER_TAG@/${PGBOUNCER_TAG}/g" /src/sbom.cdx.json > /rootfs/usr/share/sbom/bestgres.cdx.json

RUN chmod 0755 /rootfs/launch.sh \
 && echo "${PG_PREFIX}/lib" > /rootfs/etc/ld.so.conf.d/postgresql.conf \
 && ldconfig -r /rootfs \
 && bash /src/build-rootfs.sh --check /rootfs

########################################################################
# The OpenSSL FIPS Provider, FIPS 140-3 certificate 5586. The certificate covers this version only,
# built from the unmodified release with the commands in section 11 of its security policy. So do not
# update it with OpenSSL, set compiler flags, or strip it. See docs/fips.md.
FROM base AS openssl-fips
ARG FIPS_PROVIDER_VERSION
ADD --checksum=sha256:603f5602e2eef00d77fbd429d34dcd5822bb301757a1bc9cdb24c670f1eb859a https://github.com/openssl/openssl/releases/download/openssl-${FIPS_PROVIDER_VERSION}/openssl-${FIPS_PROVIDER_VERSION}.tar.gz /src/openssl.tar.gz
COPY fips/ /src/fips/
RUN unset CFLAGS LDFLAGS \
 && mkdir /src/openssl \
 && tar -xzf /src/openssl.tar.gz -C /src/openssl --strip-components=1 \
 && cd /src/openssl \
 && ./Configure enable-fips \
 && make -s -j"$(nproc)" install_fips
# -pedantic turns on every check that approved mode needs, and self-tests each time a program loads
# the module. Without the latter, the file would hold the result of a self-test on this machine.
RUN modules=/out/usr/lib/$(gcc -dumpmachine)/ossl-modules \
 && mkdir -p "$modules" /out/etc/ssl /out/usr/share/sbom \
 && cp "$(find /usr/local -name fips.so)" "$modules/" \
 && LD_LIBRARY_PATH=/src/openssl /src/openssl/apps/openssl fipsinstall -pedantic \
      -module "$modules/fips.so" -out /out/etc/ssl/fipsmodule.cnf \
 && ! grep -q install-status /out/etc/ssl/fipsmodule.cnf \
 && cp /src/fips/openssl.cnf /out/etc/ssl/openssl.cnf \
 && sed "s/@VERSION@/${FIPS_PROVIDER_VERSION}/g" /src/fips/sbom.cdx.json > /out/usr/share/sbom/openssl-fips-provider.cdx.json

########################################################################
FROM scratch AS standard
COPY --from=rootfs /rootfs/ /
ARG PG_MAJOR
ENV PG_MAJOR=${PG_MAJOR} \
    PATH=/usr/lib/postgresql/${PG_MAJOR}/bin:/opt/patroni/bin:/usr/bin \
    LANG=C.UTF-8 \
    PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    PATRONICTL_CONFIG_FILE=/run/postgresql/patroni.yaml
USER 999:999
WORKDIR /home/postgres
EXPOSE 5432 8008
VOLUME /home/postgres/pgdata
STOPSIGNAL SIGTERM
ENTRYPOINT ["/launch.sh"]
CMD ["init"]

########################################################################
# --target fips: the same image, where OpenSSL has no other cryptography than the FIPS provider
FROM standard AS fips
COPY --from=openssl-fips /out/ /
ENV BESTGRES_FIPS=1

########################################################################
# The last stage is the default
FROM standard
