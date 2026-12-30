#!/bin/bash
# Usage: verify.sh <image> <workflow>
#
# Checks that the workflow, for example image.yml, built the image on main and
# signed that, and that each platform has a signed SBOM. Looks at the copies at
# GitHub and in the registry. Needs gh with a login, docker buildx and jq.
set -euo pipefail

image=$1
repository=${GITHUB_REPOSITORY:-Haptr3c/bestgres}
name=${image%@*}
[[ "${name##*/}" != *:* ]] || name=${name%:*}

verify() { # <digest> <predicate type>
  local source attempt
  for source in '' --bundle-from-oci; do
    # New statements can take a moment to appear
    for attempt in 1 2 3 4 5; do
      gh attestation verify "oci://$name@$1" --repo "$repository" --predicate-type "$2" $source \
        --signer-workflow "$repository/.github/workflows/$workflow" --source-ref refs/heads/main && break
      [ "$attempt" != 5 ] || return 1
      sleep "${RETRY_DELAY:-10}"
    done
  done
  echo "$name@$1: $2"
}
workflow=$2

index=$(docker buildx imagetools inspect "$image" --format '{{json .Manifest}}')
verify "$(jq -r .digest <<< "$index")" https://slsa.dev/provenance/v1
for arch in amd64 arm64; do
  verify "$(jq -er --arg arch "$arch" '.manifests[] | select(.platform.architecture == $arch).digest' <<< "$index")" \
    https://spdx.dev/Document/v2.3
done
