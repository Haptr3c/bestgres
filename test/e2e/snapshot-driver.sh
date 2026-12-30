#!/usr/bin/env bash
# Installs the snapshot controller and a storage driver that supports VolumeSnapshots, for the snapshot
# tests in kind. The driver only copies directories on the node, so it is for tests only.
set -euo pipefail

SNAPSHOTTER=v8.2.0
HOSTPATH=v1.17.0

base="https://raw.githubusercontent.com/kubernetes-csi/external-snapshotter/$SNAPSHOTTER"
for kind in volumesnapshotclasses volumesnapshotcontents volumesnapshots; do
  kubectl apply -f "$base/client/config/crd/snapshot.storage.k8s.io_$kind.yaml"
done
kubectl wait --for=condition=Established --timeout=60s crd/volumesnapshots.snapshot.storage.k8s.io
kubectl apply -f "$base/deploy/kubernetes/snapshot-controller/rbac-snapshot-controller.yaml" \
  -f "$base/deploy/kubernetes/snapshot-controller/setup-snapshot-controller.yaml"

driver="$(mktemp -d)"
trap 'rm -rf "$driver"' EXIT
git clone -q --depth 1 -b "$HOSTPATH" https://github.com/kubernetes-csi/csi-driver-host-path "$driver"
"$driver/deploy/kubernetes-latest/deploy.sh"
kubectl apply -f "$driver/examples/csi-storageclass.yaml"
kubectl annotate volumesnapshotclass csi-hostpath-snapclass snapshot.storage.kubernetes.io/is-default-class=true
# The controller does not notice this annotation on a class that it already knows
kubectl -n kube-system rollout restart deployment/snapshot-controller
kubectl -n kube-system rollout status deployment/snapshot-controller --timeout=180s
