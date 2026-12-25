#!/bin/bash
# Usage: build-rootfs.sh <packages.txt> <rootfs>   unpack packages into rootfs
#        build-rootfs.sh --check <rootfs>          verify linking in rootfs
#
# Packages are unpacked without running maintainer scripts. Their metadata goes
# to /var/lib/dpkg/status.d, the layout that distroless images use and that
# Trivy, Grype and Syft read.
set -euo pipefail

if [ "$1" = --check ]; then
  root=$2
  # Optional Python modules whose libraries are left out on purpose.
  skip='/lib-dynload/_(sqlite3|dbm|gdbm|curses|curses_panel|tkinter)\.'
  loader=$(cd "$root" && find usr/lib usr/lib64 -name 'ld-linux-*.so.*' | head -1)
  failed=0
  while read -r f; do
    [ "$(head -c4 "$f" | tr -d '\0')" = $'\x7fELF' ] || continue
    if ! out=$(chroot "$root" "/$loader" --list "${f#"$root"}" 2>&1) || grep -q 'not found' <<<"$out"; then
      # Static programs have nothing to resolve.
      grep -q 'statically linked' <<<"$out" && continue
      printf '%s: %s\n' "${f#"$root"}" "$(grep -E 'not found|cannot open' <<<"$out" || echo "$out")" >&2
      failed=1
    fi
  done < <(find "$root/usr" "$root/opt" -type f \( -perm -u+x -o -name '*.so*' \) | grep -Ev "$skip")
  [ "$failed" = 0 ] || { echo 'Libraries are missing from the image' >&2; exit 1; }
  exit 0
fi

list=$1 root=$2
mapfile -t packages < <(sed 's/#.*//' "$list" | xargs -n1)

work=$(mktemp -d)
cd "$work"
apt-get download "${packages[@]}"

mkdir -p "$root/var/lib/dpkg/status.d"
# base-files first: it owns the /bin, /lib and /sbin links into /usr.
for deb in base-files_*.deb $(ls ./*.deb | grep -v '/base-files_'); do
  name=$(dpkg-deb -f "$deb" Package)
  dpkg-deb --fsys-tarfile "$deb" | tar -x -C "$root" --keep-directory-symlink
  dpkg-deb -f "$deb" > "$root/var/lib/dpkg/status.d/$name"
  dpkg-deb --ctrl-tarfile "$deb" | tar -xO ./md5sums > "$root/var/lib/dpkg/status.d/$name.md5sums"
done

cd "$root"
rm -rf usr/share/{doc,man,info,lintian,bug,locale,doc-base,bash-completion,menu,pixmaps,applications} \
  usr/share/gcc usr/share/gdb usr/lib/systemd etc/{cron*,init.d,update-motd.d,systemd} \
  usr/lib/python3.14/{ensurepip,idlelib,turtledemo,tkinter,test,pydoc_data}
# Nothing in the image may gain privileges.
find . -xdev -perm /6000 -type f -exec chmod a-s {} +

# What the maintainer scripts would have created.
ln -sf dash usr/bin/sh
ln -sf python3.14 usr/bin/python3
mkdir -p etc/ssl/certs etc/ld.so.conf.d
cp -L /etc/ssl/certs/ca-certificates.crt etc/ssl/certs/ca-certificates.crt
[ -e etc/ld.so.conf ] || echo 'include /etc/ld.so.conf.d/*.conf' > etc/ld.so.conf

cat > etc/passwd <<'P'
root:x:0:0:root:/root:/usr/sbin/nologin
postgres:x:999:999:PostgreSQL:/home/postgres:/bin/sh
nobody:x:65534:65534:nobody:/nonexistent:/usr/sbin/nologin
P
cat > etc/group <<'P'
root:x:0:
postgres:x:999:
nogroup:x:65534:
P
mkdir -p home/postgres/pgdata run/postgresql tmp
[ -e var/run ] || ln -s /run var/run
chmod 1777 tmp
chown -R 999:999 home/postgres run/postgresql
rm -rf "$work"
