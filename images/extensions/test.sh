#!/bin/bash
# Usage: test.sh <database image> <extension image> <SQL file>
#
# Runs the SQL in the database image, with the extension image mounted the way
# the operator does it. The file has to end with a query that returns "ok".
set -euo pipefail

database=$1 image=$2 sql=$3
dir=$(mktemp -d)
container=$(docker create "$image" none)
trap 'docker rm -f "$container" >/dev/null; rm -rf "$dir"' EXIT
docker cp -q "$container:/" "$dir/image"
cp "$sql" "$dir/test.sql"
cat > "$dir/run.sh" <<'E2'
set -eu
initdb -D /tmp/data -U postgres --locale-provider=builtin --builtin-locale=C.UTF-8 --locale=C.UTF-8 -E UTF8 >/dev/null
pg_ctl -D /tmp/data -s -w -l /tmp/log -o "-c listen_addresses= -c extension_control_path='\$system:/extensions/test/share' -c dynamic_library_path='\$libdir:/extensions/test/lib'" start
psql -U postgres -v ON_ERROR_STOP=1 -XAtqf /test.sql || { tail -20 /tmp/log >&2; exit 1; }
E2
chmod -R a+rX "$dir"
result=$(docker run --rm --read-only --cap-drop ALL --network none --tmpfs /tmp:mode=1777 --tmpfs /run/postgresql:mode=1777 \
  -v "$dir/image:/extensions/test:ro" -v "$dir/run.sh:/run.sh:ro" -v "$dir/test.sql:/test.sql:ro" \
  --entrypoint /usr/bin/sh "$database" /run.sh)
echo "$result"
[ "$(tail -1 <<<"$result")" = ok ] || { echo "$image does not work in $database" >&2; exit 1; }
