#!/bin/bash
# Usage: scan.sh <image> [output directory] [component...]
#
# Writes an SPDX SBOM and scans the image with Trivy and Grype. Fails when a
# finding of any severity has a fix, because then a rebuild or a version bump
# removes it. Findings without a fix are listed but do not fail the scan.
#
# The scanners are downloaded from their GitHub releases and checked against the
# hashes below. The SBOM has to list the components, by default those of the
# database image. Set SCAN_CACHE to keep them between runs.
set -euo pipefail

image=$1
out=${2:-scan}
components=("${@:3}")
if [ ${#components[@]} = 0 ]; then
  components=(postgresql citus pgbackrest pgaudit pgbouncer patroni)
  # Later versions do not need it
  ! docker image inspect "$image" --format '{{.Config.Env}}' | grep -q 'PG_MAJOR=18' || components+=(pg_repack)
  ! docker image inspect "$image" --format '{{.Config.Env}}' | grep -q 'BESTGRES_FIPS=1' || components+=(openssl-fips-provider)
fi
cache=${SCAN_CACHE:-$(mktemp -d)}
mkdir -p "$out" "$cache"

case "$(uname -sm)" in
  'Linux x86_64')
    trivy=Linux-64bit anchore=linux_amd64
    trivy_sha=c9504e6ff8184b91e8e7266c84ad8538f76347f1e5488e07cb083855883cd9a6
    syft_sha=8bf6b1b9f1cd0b9eaca595f8f4b45f5d2815850a5b0f78d31fac0023772d24e8
    grype_sha=eac3d7bfde660dcf286c32da3e470e1dd957fe5fe31bf4b32967587b35fb28fe ;;
  'Linux aarch64')
    trivy=Linux-ARM64 anchore=linux_arm64
    trivy_sha=fd74c0251b136a68532f1cdbe38c3a52c2da1b4f11b0b81f643babfbc36ca595
    syft_sha=3d9c44f7ce58599d3bd81461dfec1db79d0df5590485376831b079896448b1e2
    grype_sha=aa47fcf12b17facbb55c7d620ce2eb819e2bc4a2fd3f1b5a67c416532cb5f145 ;;
  'Darwin arm64')
    trivy=macOS-ARM64 anchore=darwin_arm64
    trivy_sha=83a0ed9b360e31c07b9bdfed3dadea01136f83fbe3b7f6f57112b2aa033783c5
    syft_sha=24818be31c9473ad791e80802412e0942da8a2747facb53432b0c3053a699053
    grype_sha=0b7a3ebc5060c8b5d45c3f888c8d51c7d07b722326618c4bd3b1cfcffc5ed2e8 ;;
  *) echo "No scanner builds listed for $(uname -sm)" >&2; exit 2 ;;
esac

sha256() { if command -v sha256sum >/dev/null; then sha256sum "$1"; else shasum -a 256 "$1"; fi | cut -d' ' -f1; }

fetch() { # <name> <url> <sha256>
  [ -x "$cache/$1" ] && return
  curl -fsSL --retry 3 -o "$cache/$1.tar.gz" "$2"
  if [ "$(sha256 "$cache/$1.tar.gz")" != "$3" ]; then
    echo "$1: checksum does not match" >&2
    exit 2
  fi
  tar -xzf "$cache/$1.tar.gz" -C "$cache" "$1"
}
fetch trivy "https://github.com/aquasecurity/trivy/releases/download/v0.77.0/trivy_0.77.0_$trivy.tar.gz" "$trivy_sha"
fetch syft "https://github.com/anchore/syft/releases/download/v1.58.0/syft_1.58.0_$anchore.tar.gz" "$syft_sha"
fetch grype "https://github.com/anchore/grype/releases/download/v0.124.0/grype_0.124.0_$anchore.tar.gz" "$grype_sha"

# The sbom cataloger picks up /usr/share/sbom, where the image lists the parts
# that scanners do not recognise on their own.
"$cache/syft" -q "docker:$image" --select-catalogers +sbom-cataloger \
  -o "spdx-json=$out/sbom.spdx.json" -o "syft-json=$out/sbom.syft.json"

status=0
for name in "${components[@]}"; do
  grep -q "\"name\": *\"$name\"" "$out/sbom.spdx.json" || { echo "The SBOM does not list $name" >&2; status=1; }
done

"$cache/trivy" image -q --scanners vuln --format json -o "$out/trivy.json" "$image"
"$cache/trivy" convert --format table "$out/trivy.json" > "$out/trivy.txt"
"$cache/grype" -q "sbom:$out/sbom.syft.json" -o "json=$out/grype.json" -o "table=$out/grype.txt"

python3 - "$out" <<'P' || status=1
import collections, json, sys

out = sys.argv[1]
trivy = [
    (v["VulnerabilityID"], v["PkgName"], v["Severity"].title(), v.get("FixedVersion", ""))
    for result in json.load(open(f"{out}/trivy.json")).get("Results") or []
    for v in result.get("Vulnerabilities") or []
]
grype = [
    (m["vulnerability"]["id"], m["artifact"]["name"], m["vulnerability"]["severity"],
     ", ".join(m["vulnerability"]["fix"]["versions"]))
    for m in json.load(open(f"{out}/grype.json"))["matches"]
]
levels = ["Critical", "High", "Medium", "Low", "Negligible", "Unknown"]
print("| Scanner | " + " | ".join(levels) + " | Distinct CVEs | Fixable |")
print("|---" * (len(levels) + 3) + "|")
fixable = []
for name, found in (("Trivy", trivy), ("Grype", grype)):
    found = set(found)
    counts = collections.Counter(severity for _, _, severity, _ in found)
    with_fix = sorted(f for f in found if f[3])
    fixable += [(name, *f) for f in with_fix]
    print(f"| {name} | " + " | ".join(str(counts[level]) for level in levels)
          + f" | {len({f[0] for f in found})} | {len(with_fix)} |")
for name, cve, package, severity, version in fixable:
    print(f"\n- {name}: {cve} ({severity}) in {package} is fixed in {version}")
sys.exit(bool(fixable))
P
exit "$status"
