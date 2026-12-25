#!/usr/bin/env bash
# Runs the commands of the README quickstart, as they are written, against the cluster of the
# current kubectl context. CHART replaces the published chart, for example with a path.
set -euo pipefail
cd "$(dirname "$0")/../.."

PUBLISHED=oci://ghcr.io/haptr3c/bestgres/charts/bestgres-operator
CHART="${CHART:-$PUBLISHED}"

commands="$(awk '/^## /{section=$0} section=="## Quickstart" && /^```bash$/{code=1; next} /^```$/{code=0} code' README.md)"
grep -qF "$PUBLISHED" <<<"$commands" || { echo "FAILED: the README does not install $PUBLISHED" >&2; exit 1; }

out="$(mktemp)"
trap 'rm -f "$out"' EXIT
start=$SECONDS
bash -exo pipefail -c "${commands//"$PUBLISHED"/$CHART}" 2>&1 | tee "$out"

# The commands show what they should, so a reader sees that too
expect() { # <times> <pattern>
  [[ "$(grep -cE "$2" "$out")" == "$1" ]] || { echo "FAILED: the output does not have '$2' $1 times" >&2; exit 1; }
}
expect 1 '^ PostgreSQL 18'
expect 1 '^INSERT 0 1000$'
expect 2 '\| +16$'
echo; echo "The quickstart works and took $((SECONDS - start)) seconds"
