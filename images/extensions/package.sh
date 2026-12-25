#!/bin/bash
# Usage: package.sh <installed files> <rootfs> <component>... [-- <Ubuntu package>...]
#
# Turns the output of "make install DESTDIR=..." into the root filesystem of an
# extension image. Shared libraries of the given Ubuntu packages are put next to
# the extension, with their dpkg metadata for vulnerability scanners. Scanners
# cannot recognise what was compiled from source, so an SBOM declares it.
#
# A component is "name version CPE-vendor:product GitHub-repository tag".
set -euo pipefail

out=$1 root=$2
shift 2
components=()
while [ $# -gt 0 ] && [ "$1" != -- ]; do components+=("$1"); shift; done
[ $# = 0 ] || shift

mkdir -p "$root"/{lib,share/extension,usr/share/sbom,var/lib/dpkg/status.d,etc}
cp -a "$out$PG_PREFIX"/lib/*.so "$root/lib/"
cp -a "$out$PG_PREFIX"/share/extension/. "$root/share/extension/"
strip --strip-unneeded "$root"/lib/*.so

[ $# = 0 ] || for library in "$root"/lib/*.so; do patchelf --set-rpath '$ORIGIN' "$library"; done

# Which release the packages are from
cp -L /etc/os-release "$root/etc/os-release"
for package in "$@"; do
  dpkg-query -L "$package" | grep -E '/lib[^/]*\.so\.[0-9]+$' | while read -r library; do
    cp -L "$library" "$root/lib/"
  done
  dpkg-query -s "$package" > "$root/var/lib/dpkg/status.d/$package"
done

python3 - "${components[@]}" > "$root/usr/share/sbom/bestgres.cdx.json" <<'P'
import json, sys

components = []
for component in sys.argv[1:]:
    name, version, cpe, repository, tag = component.split()
    components.append({
        "type": "application", "name": name, "version": version,
        "cpe": f"cpe:2.3:a:{cpe}:{version}:*:*:*:*:*:*:*",
        "purl": f"pkg:github/{repository.lower()}@{tag}",
    })
json.dump({"bomFormat": "CycloneDX", "specVersion": "1.6", "version": 1, "components": components},
          sys.stdout, indent=2)
P

# Anything else would be missing at run time
from_database_image='^(libc|libm|libstdc\+\+|libgcc_s|libxml2|libz|ld-linux-[a-z0-9-]+)\.so\.[0-9]+$'
for library in "$root"/lib/*; do
  while read -r needed; do
    [ -e "$root/lib/$needed" ] || grep -Eq "$from_database_image" <<<"$needed" \
      || { echo "$library needs $needed, which neither image has" >&2; exit 1; }
  done < <(readelf -d "$library" | sed -n 's/.*(NEEDED).*\[\(.*\)\]/\1/p')
done
