#!/usr/bin/env bash
# Checks the TLA+ models with TLC. Needs Java 11 or newer.
#   check.sh            all scenarios except the deep ones
#   check.sh deep       only the deep ones
#   check.sh NAME...    these, and print the counterexample if there is one
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
version=1.7.4
sha256=936a262061c914694dfd669a543be24573c45d5aa0ff20a8b96b23d01e050e88
jar=${TLA_TOOLS:-$here/.tools/tla2tools-$version.jar}

if [ ! -f "$jar" ]; then
  mkdir -p "$(dirname "$jar")"
  curl -fsSL -o "$jar.part" "https://github.com/tlaplus/tlaplus/releases/download/v$version/tla2tools.jar"
  echo "$sha256  $jar.part" | sha256sum -c - >/dev/null
  mv "$jar.part" "$jar"
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
trim() { local s=$1; s=${s#"${s%%[![:space:]]*}"}; printf '%s' "${s%"${s##*[![:space:]]}"}"; }

failed=0 ran=0
while IFS='|' read -r name module expected constants checks; do
  name=$(trim "$name")
  case $name in ''|'#'*) continue ;; esac
  module=$(trim "$module") expected=$(trim "$expected")
  case "$*" in
    '') [ "$expected" != deep ] || continue ;;
    deep) [ "$expected" = deep ] || continue ;;
    *) [[ " $* " == *" $name "* ]] || continue ;;
  esac
  [ "$expected" != deep ] || expected=holds

  dir=$work/$name
  mkdir "$dir"
  cp "$here/$module.tla" "$dir"
  {
    echo "SPECIFICATION Spec"
    echo "CHECK_DEADLOCK FALSE"
    ! grep -q '^Symmetry ==' "$here/$module.tla" || echo "SYMMETRY Symmetry"
    echo "CONSTANTS"
    ! grep -q '^MCWorkers ==' "$here/$module.tla" || echo "  Workers <- MCWorkers"
    for constant in $constants; do echo "  ${constant/=/ = }"; done
    for check in $checks; do
      if [[ $check = GetsThere || $check = NothingAfterClearing || $check = OpenAgain ]]; then echo "PROPERTY $check"; else echo "INVARIANT $check"; fi
    done
  } >"$dir/$module.cfg"

  code=0
  (cd "$dir" && java -XX:+UseParallelGC ${TLC_JAVA_OPTS:-} -cp "$jar" tlc2.TLC -workers auto "$module" >out 2>&1) || code=$?
  # 0: no violation. 12: an invariant is violated. 13: a liveness property is violated
  case $code in 0) result=holds ;; 12|13) result=breaks ;; *) result="error $code" ;; esac
  states=$(grep -o '[0-9,]* distinct states found' "$dir/out" | tail -1 || true)
  verdict=ok
  if [ "$result" != "$expected" ]; then verdict="WRONG, expected: $expected"; failed=$((failed + 1)); fi
  printf '%-26s %-8s %-32s %s\n' "$name" "$result" "$states" "$verdict"
  if [ "$verdict" != ok ] || { [ $# -gt 0 ] && [ "$result" = breaks ]; }; then
    sed -n '/^Error/,/states generated/p' "$dir/out" | head -400 || true
    [[ $result != error* ]] || tail -20 "$dir/out"
  fi
  ran=$((ran + 1))
done <"$here/scenarios"

[ "$ran" -gt 0 ] || { echo "no such scenario: $*" >&2; exit 2; }
[ "$failed" -eq 0 ] || { echo "$failed of $ran scenarios did not give the expected result" >&2; exit 1; }
