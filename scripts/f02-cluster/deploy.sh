#!/usr/bin/env bash
# Deploy Phoenix and both fixture receivers into a disposable namespace of
# the throwaway cluster created by provision-k3s-calico.sh.
#
# Usage: deploy.sh RUN_DIR IMAGES_DIR all|split
#   IMAGES_DIR holds images.tar and images.env from build-images.sh.
# Prints nothing secret. The generated bootstrap password is written to
# RUN_DIR/secrets/<mode>.env (mode 0600) for acceptance.py only.
set -euo pipefail

if [[ $# -ne 3 || ! $3 =~ ^(all|split)$ ]]; then
  sed -n '2,9p' "$0" >&2
  exit 2
fi
here=$(cd -- "$(dirname -- "$0")" && pwd -P)
root=$(cd -- "$here/../.." && pwd -P)
run_dir=$(cd -- "$1" && pwd -P)
images=$(cd -- "$2" && pwd -P)
mode=$3
umask 077
# shellcheck disable=SC1091
source "$run_dir/state.env"
# shellcheck disable=SC1091
source "$images/images.env"
export KUBECONFIG=$F02_KUBECONFIG
kc() { "$F02_K3S_BIN" kubectl "$@"; }
# Refuse anything but this run's private kubeconfig and context.
[[ $(kc config current-context) == "$F02_CLUSTER_NAME" ]] || { echo 'kubeconfig context is not this run' >&2; exit 2; }
helm=${HELM:-helm}

if [[ ! -f $run_dir/images-imported ]]; then
  "$F02_K3S_BIN" ctr --address /run/k3s/containerd/containerd.sock -n k8s.io images import "$images/images.tar" >/dev/null
  touch "$run_dir/images-imported"
fi

ns="f02-$mode"
release="f02$mode"
[[ $mode == split ]] && release=f02s
kc create namespace "$ns" --dry-run=client -o yaml | kc apply -f - >/dev/null
kc label namespace "$ns" "f02.run=$F02_CLUSTER_NAME" --overwrite >/dev/null

mkdir -p "$run_dir/secrets" "$run_dir/evidence/$mode"
secrets="$run_dir/secrets/$mode.env"
if [[ ! -f $secrets ]]; then
  printf 'F02_BOOTSTRAP_PASSWORD=%s\n' "$(head -c 32 /dev/urandom | base64 | tr -dc A-Za-z0-9 | head -c 32)" > "$secrets"
fi
# shellcheck disable=SC1090
source "$secrets"

values=("-f" "$here/values-common.yaml" "-f" "$here/values-$mode.yaml")
sets=(
  --set "extensions[0].image=f02.local/ecs-fixture:$F02_IMAGE_TAG"
  --set "extensions[1].image=f02.local/kafka-fixture:$F02_IMAGE_TAG"
)
if [[ $mode == all ]]; then
  sets+=(--set "image.tag=$F02_IMAGE_TAG")
else
  sets+=(--set "api.image.tag=$F02_IMAGE_TAG" --set "worker.image.tag=$F02_IMAGE_TAG")
fi
start=$(date +%s)
"$helm" upgrade --install "$release" "$root/charts/uptime-phoenix" -n "$ns" "${values[@]}" "${sets[@]}" \
  --set-string "bootstrap.password=$F02_BOOTSTRAP_PASSWORD" --wait --timeout 600s \
  > "$run_dir/evidence/$mode/helm-install.log" 2>&1 || {
    status=$?
    tail -n 5 "$run_dir/evidence/$mode/helm-install.log" >&2
    kc -n "$ns" get pods -o wide >&2 || true
    exit "$status"
  }
echo "helm_install_wait=ok seconds=$(( $(date +%s) - start ))" | tee "$run_dir/evidence/$mode/deploy.txt"
fullname="$release-uptime-phoenix"
if [[ $mode == all ]]; then
  # scaling.mode=multi leaves replicas to the operator: two all-in-one pods.
  kc -n "$ns" scale "deploy/$fullname-api" --replicas=2 >/dev/null
  kc -n "$ns" rollout status "deploy/$fullname-api" --timeout=300s >/dev/null
fi
{
  echo "release=$release namespace=$ns mode=$mode image_tag=$F02_IMAGE_TAG"
  kc -n "$ns" get deploy,sts -o wide --no-headers | awk '{print "workload:", $1, $2, $3}'
  kc -n "$ns" get pods --no-headers | awk '{print "pod:", $1, $2, $3, $4}'
  kc -n "$ns" get svc --no-headers | awk '{print "service:", $1, $2, $5}'
  kc -n "$ns" get networkpolicy --no-headers | awk '{print "networkpolicy:", $1, $2}'
} | tee -a "$run_dir/evidence/$mode/deploy.txt"
kc -n "$ns" get networkpolicy -o yaml > "$run_dir/evidence/$mode/networkpolicies.yaml"
