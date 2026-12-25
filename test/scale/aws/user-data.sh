#!/usr/bin/env bash
# Runs the scale test on one EC2 instance and then terminates it. launch.sh fills in the @values@.
# Nothing here waits for anybody: the instance stops itself, and stopping terminates it.
shutdown -h "+@MAX_MINUTES@" "scale test time limit"
set -xeuo pipefail
exec > >(tee -a /var/log/scale-test.log) 2>&1

BUCKET="@BUCKET@"
REGION="@REGION@"
export HOME=/root RESULTS=/data/results
finish() {
  local status=$?
  set +e
  echo "exit status $status" >> /var/log/scale-test.log
  kubectl get pods,bgclusters,bgshardedclusters,bgbackups -A -o wide > "$RESULTS/objects.txt" 2>&1
  for pod in $(kubectl get pods -l application=spilo -o name); do
    kubectl logs "$pod" 2>&1 | gzip > "$RESULTS/$(basename "$pod").log.gz"
    kubectl exec "$pod" -- /usr/lib/postgresql/18/bin/pg_controldata /home/postgres/pgdata/pgroot/data > "$RESULTS/$(basename "$pod").control.txt" 2>&1
    kubectl exec "$pod" -- python3 -c 'import os; d = "/home/postgres/pgdata/pgroot/data/"; print([f for f in os.listdir(d) if "signal" in f]); [print(f.stat().st_mtime, f.stat().st_size, f.name) for f in sorted(os.scandir(d + "pg_wal"), key=lambda f: f.name)]' > "$RESULTS/$(basename "$pod").wal.txt" 2>&1
    kubectl logs "$pod" --previous 2>&1 | gzip > "$RESULTS/$(basename "$pod").previous.log.gz"
  done
  kubectl logs deployment/bestgres-operator > "$RESULTS/operator.log" 2>&1
  iostat -xm > "$RESULTS/iostat.txt" 2>&1
  aws s3 cp --recursive "$RESULTS" "s3://$BUCKET/results/" --region "$REGION"
  aws s3 cp /var/log/scale-test.log "s3://$BUCKET/results/scale-test.log" --region "$REGION"
  shutdown -h now
}
trap finish EXIT

# Show progress to the outside every minute, because nobody can log in
(while sleep 60; do
  aws s3 cp /var/log/scale-test.log "s3://$BUCKET/results/scale-test.log" --region "$REGION" --only-show-errors || true
  aws s3 cp "$RESULTS/results.jsonl" "s3://$BUCKET/results/" --region "$REGION" --only-show-errors || true
done) >/dev/null 2>&1 &

dnf install -y docker git python3 sysstat mdadm xfsprogs openssl tar gzip

# Put all local NVMe disks together
mkdir -p /data
mapfile -t disks < <(lsblk -dno NAME,MODEL | awk '/Instance Storage/ { print "/dev/" $1 }')
if ((${#disks[@]} > 1)); then
  mdadm --create /dev/md0 --run --level=0 --raid-devices=${#disks[@]} "${disks[@]}"
  disks=(/dev/md0)
fi
mkfs.xfs -f "${disks[0]}"
mount -o noatime "${disks[0]}" /data
mkdir -p "$RESULTS" /data/docker /data/volumes
df -h /data

mkdir -p /etc/docker
echo '{"data-root": "/data/docker"}' > /etc/docker/daemon.json
systemctl enable --now docker
mkdir -p /usr/local/lib/docker/cli-plugins
curl -sSfL -o /usr/local/lib/docker/cli-plugins/docker-buildx https://github.com/docker/buildx/releases/download/v0.30.1/buildx-v0.30.1.linux-amd64
curl -sSfL -o /usr/local/bin/kind https://github.com/kubernetes-sigs/kind/releases/download/v0.30.0/kind-linux-amd64
curl -sSfL -o /usr/local/bin/kubectl https://dl.k8s.io/release/v1.34.1/bin/linux/amd64/kubectl
chmod +x /usr/local/lib/docker/cli-plugins/docker-buildx /usr/local/bin/kind /usr/local/bin/kubectl
curl -sSfL https://get.helm.sh/helm-v3.19.0-linux-amd64.tar.gz | tar xz -C /usr/local/bin --strip-components=1 linux-amd64/helm

git clone https://github.com/Haptr3c/bestgres.git /data/bestgres
cd /data/bestgres
git checkout "@COMMIT@"
# The Docker of Amazon Linux is too old for ADD --checksum with git, so bring a current builder
docker buildx create --use
docker buildx build --load --progress=plain --provenance=false -t docker.io/bestgres/operator:e2e --build-arg BUILDPLATFORM=linux/amd64 go >/data/results/build-operator.log 2>&1 &
docker buildx build --load --progress=plain --provenance=false -t bestgres/postgres:e2e images/postgres >/data/results/build-postgres.log 2>&1
wait $!

# etcd gets the root disk. On the data disks, a full scan can make it wait until the Kubernetes API stops answering.
mkdir -p /var/lib/kind-etcd
cat > /tmp/kind.yaml <<YAML
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
- role: control-plane
  kubeadmConfigPatches: ["{kind: KubeletConfiguration, containerLogMaxSize: 200Mi}"]
  extraMounts:
  - {hostPath: /data/volumes, containerPath: /var/local-path-provisioner}
  - {hostPath: /var/lib/kind-etcd, containerPath: /var/lib/etcd}
YAML
kind create cluster --config /tmp/kind.yaml --wait 180s
kind load docker-image docker.io/bestgres/operator:e2e bestgres/postgres:e2e
helm install bestgres-operator go/deploy/helm/bestgres-operator --set image.repository=docker.io/bestgres/operator,image.tag=e2e
kubectl rollout status deployment/bestgres-operator --timeout=180s

iostat -xmt 30 > "$RESULTS/iostat-during.txt" &
export S3_BUCKET="$BUCKET" S3_REGION="$REGION"
env @SETTINGS@ test/scale/run.sh
