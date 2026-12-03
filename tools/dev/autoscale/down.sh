#!/usr/bin/env bash
# pnpm dev:k8s:down: deletes the dev-hpa objects (the namespace dticket with its Secrets and the dev CA ConfigMap).
# Kubernetes only: the compose stack, its containers and volumes are not touched; metrics-server (a cluster add-on)
# stays for the next run.
set -euo pipefail
cd "$(dirname "$0")/../../.."
CTX=orbstack
kubectl config get-contexts "$CTX" >/dev/null 2>&1 || { echo "dev:k8s:down: no kube context '$CTX'" >&2; exit 1; }
kubectl --context "$CTX" delete -k deploy/k8s/overlays/dev-hpa --ignore-not-found --wait=true
kubectl --context "$CTX" get namespace dticket >/dev/null 2>&1 && kubectl --context "$CTX" delete namespace dticket --wait=true || true
echo "dev-hpa down"
