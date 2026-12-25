#!/usr/bin/env bash
# Prints what is needed to understand a failed test: diagnostics.sh <namespace>
set -uo pipefail
kubectl config set-context --current --namespace "$1"
kubectl get pods,pvc,svc,bgclusters,bgshardedclusters -o wide
kubectl get events --sort-by=.lastTimestamp | tail -40
kubectl logs deployment/bestgres-operator --tail=150
for pod in $(kubectl get pods -l 'app.kubernetes.io/managed-by=bestgres-operator' -o name) $(kubectl get pods -l application=spilo -o name); do
  echo "--- $pod"
  kubectl logs "$pod" --tail=100
done
