#!/usr/bin/env bash
# Gives every worker of a kind cluster small disks of its own: ext4 file systems in files, as local
# volumes with the storage class "disk". Only such volumes can lose power or fill up in a test. The node
# itself is a directory of this machine, and filling that would fill the machine.
#
# volumes.sh [<instances per worker>] [<size in MiB>]
set -euo pipefail
kind="${KIND:-kind}" count="${1:-1}" size="${2:-1500}"

kubectl apply -f - <<YAML
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata: {name: disk}
provisioner: kubernetes.io/no-provisioner
volumeBindingMode: WaitForFirstConsumer
YAML
for node in $(kind get nodes --name "$kind" | grep worker | sort); do
  for ((n = 0; n < count; n++)); do
    # Every instance has a volume for its data and one for the controller. The capacity steers which is which
    for volume in "data $size 1Gi" "controller 150 100Mi"; do
      read -r name megabytes capacity <<<"$volume"
      docker exec "$node" bash -ec "
        mkdir -p /var/disks /mnt/disks/$name-$n
        for i in {0..63}; do [ -e /dev/loop\$i ] || mknod /dev/loop\$i b 7 \$i; done
        truncate -s ${megabytes}M /var/disks/$name-$n
        mkfs.ext4 -q -m 0 /var/disks/$name-$n
        mount -o loop /var/disks/$name-$n /mnt/disks/$name-$n"
      kubectl apply -f - <<YAML
apiVersion: v1
kind: PersistentVolume
metadata: {name: $node-$name-$n}
spec:
  capacity: {storage: $capacity}
  accessModes: [ReadWriteOnce]
  persistentVolumeReclaimPolicy: Retain
  storageClassName: disk
  local: {path: /mnt/disks/$name-$n}
  nodeAffinity:
    required:
      nodeSelectorTerms: [{matchExpressions: [{key: kubernetes.io/hostname, operator: In, values: [$node]}]}]
YAML
    done
  done
done
