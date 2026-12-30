# Releasing

A release is a pull request that raises the version in
[Chart.yaml](../go/deploy/helm/bestgres-operator/Chart.yaml):

1. Set `version` and `appVersion` to the new version. Both must be the same.
2. Set `databaseImage` in [values.yaml](../go/deploy/helm/bestgres-operator/values.yaml) to the newest dated tag of the
   [database image](../images/postgres/README.md#published-image). Never use the moving `18` tag here, because nodes
   that pulled it at different times would run different images. Leave out `-fips`: the chart adds it to this tag, and the release fails if that image does not exist or if either one is not [signed](install.md#verify-where-an-image-came-from).
3. Describe the version, with its known issues, in `docs/release-notes/<version>.md`. It becomes the start of the release notes.
4. Set `FROM_VERSION` in [operator-upgrade.sh](../test/e2e/operator-upgrade.sh) to the last published version. CI upgrades from it under writes.
5. In the [README](../README.md#features), move the features of this version to the current release, and change the version in the link to the guides.
6. Merge it to `main` when CI passes.

The [Release workflow](../.github/workflows/release.yml) then builds the operator for amd64 and arm64, fails if a finding
has a fix, runs the README quickstart with these images, and publishes the operator image and the chart. Finally it runs the
quickstart again from the public registry without logging in, and creates the GitHub release and its tag.

If a run fails before the last step there is no release, and it is safe to run the workflow again.

Versions follow [semantic versioning](https://semver.org). Before 1.0, a minor version may change the API.
