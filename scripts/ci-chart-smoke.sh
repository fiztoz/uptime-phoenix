#!/usr/bin/env bash
# Always create an isolated local kind cluster. Never reuse a caller's kubeconfig.
set -euo pipefail
base=${1:?expected verified base commit}
[[ "$base" =~ ^[0-9a-f]{40}$ ]]
git cat-file -e "$base^{commit}"
tmp=$(mktemp -d)
export KUBECONFIG="$tmp/kubeconfig"
cluster="phx-chart-$(basename "$tmp" | tr -cd 'a-z0-9' | tail -c 12)"
owned=0
ctx="kind-$cluster"
ns=chart-smoke
cleanup() {
  local status=$?
  if [[ $owned == 1 ]]; then
    if [[ $status != 0 ]]; then
      # Report only phases and reasons, not Secrets, environment or kubeconfig.
      kubectl --context "$ctx" --request-timeout=8s -n "$ns" get pods \
        -o 'custom-columns=NAME:.metadata.name,PHASE:.status.phase,WAITING:.status.containerStatuses[*].state.waiting.reason' >&2 || true
    fi
    kind delete cluster --name "$cluster" >/dev/null || true
  fi
  rm -rf "$tmp"
}
trap cleanup EXIT
kind version
if kind get clusters | grep -Fxq "$cluster"; then echo "Cluster name already in use" >&2; exit 1; fi
kind create cluster --name "$cluster" --kubeconfig "$KUBECONFIG" --wait 120s
owned=1
[[ "$(kubectl config current-context)" == "$ctx" ]]
chart=charts/uptime-phoenix
git archive "$base" "$chart" | tar -x -C "$tmp"
mkdir "$tmp/package"
helm lint "$chart"
helm package "$chart" --destination "$tmp/package"
packages=("$tmp/package/"*.tgz)
[[ ${#packages[@]} == 1 && -f ${packages[0]} ]]
name=chart-smoke
# CI gates publication, so a candidate appVersion may not exist in GHCR.
# Keep the runtime fixed for this chart rollout test; full CI tests candidate
# app code and builds its images separately. Never stamp this into the package.
fixture_tag=0.6.4
opts=(--kube-context "$ctx" --namespace "$ns" --set "fullnameOverride=$name,mode=all,database.engine=sqlite,ingress.enabled=false" --set-string "image.tag=$fixture_tag" --wait --timeout 5m)
ready() {
  kubectl --context "$ctx" get --raw "/api/v1/namespaces/$ns/services/http:$name:http/proxy/api/health/ready" >/dev/null
}
helm install "$name" "$tmp/$chart" --create-namespace "${opts[@]}"
ready
# Exercise a real Pod rollout, not just a no-op Helm revision. This is a
# throwaway fixture key for the opt-in hub (no SSH, no production Secret).
openssl rand -out "$tmp/hub.key" 32
kubectl --context "$ctx" -n "$ns" create secret generic smoke-hub --from-file="installation-key=$tmp/hub.key" >/dev/null
helm upgrade "$name" "${packages[0]}" "${opts[@]}" --set probes.enabled=true,probes.secretName=smoke-hub
ready
helm history "$name" --kube-context "$ctx" -n "$ns" -o json | jq -e 'last | (.revision|tonumber)==2 and .status=="deployed"' >/dev/null
