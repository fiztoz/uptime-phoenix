#!/usr/bin/env bash
# Opt-in F02 deployed-federation acceptance (#385), end to end:
# fetch pinned inputs, build images, provision a throwaway k3s + Calico
# cluster, deploy Phoenix with both fixture receivers in modes all and split,
# run acceptance.py against each, then tear the cluster down.
#
# Usage: run.sh WORK_DIR ECS_CHECKOUT KAFKA_CHECKOUT
#   WORK_DIR        fresh directory for inputs, images and the evidence copy
#   ECS_CHECKOUT    clean ecs-phoenix-ext checkout at F02_ECS_REVISION
#   KAFKA_CHECKOUT  clean kafka-phoenix-ext checkout at F02_KAFKA_REVISION
# Environment: HELM (default: helm), F02_CLUSTER_NAME (default f02-385-<random>),
#   F02_MODES (default "all split"; empty provisions and tears down only),
#   F02_KEEP=1 to skip teardown for debugging.
# Needs root on a DISPOSABLE host with a running Docker daemon, helm v3,
# python3, curl and Go. See README.md in this directory before running.
set -euo pipefail

if [[ $# -ne 3 ]]; then
  sed -n '2,16p' "$0" >&2
  exit 2
fi
here=$(cd -- "$(dirname -- "$0")" && pwd -P)
[[ $(id -u) -eq 0 ]] || { echo 'run as root on a disposable host' >&2; exit 2; }
mkdir -p "$1"
work=$(cd -- "$1" && pwd -P)
ecs=$2 kafka=$3
name=${F02_CLUSTER_NAME:-f02-385-$(head -c 3 /dev/urandom | od -An -tx1 | tr -d ' \n')}
run_dir=/var/lib/$name-$(date -u +%Y%m%d%H%M%S)
export HELM=${HELM:-helm}
status=0

# shellcheck disable=SC2317 # invoked by the EXIT trap
cleanup() {
  local rc=$?
  if [[ ${F02_KEEP:-0} == 1 ]]; then
    echo "F02_KEEP=1: cluster left running; tear down with: $here/teardown-k3s-calico.sh $run_dir $work/evidence" >&2
  elif [[ -d $run_dir ]]; then
    bash "$here/teardown-k3s-calico.sh" "$run_dir" "$work/evidence" || rc=1
  fi
  exit "$rc"
}
# Installed before anything touches the host.
trap cleanup EXIT
trap 'exit 130' INT TERM

[[ -f $work/inputs/k3s ]] || "$here/fetch-inputs.sh" "$work/inputs"
# shellcheck source=scripts/f02-cluster/pins.env
source "$here/pins.env"
mkdir -p "$work/images"
[[ -f $work/images/images.tar ]] || "$here/build-images.sh" "$work/images" "$ecs" "$kafka"
"$here/provision-k3s-calico.sh" "$run_dir" "$name" "$work/inputs/k3s" \
  "$work/inputs/k3s-airgap-images-amd64.tar.gz" "$work/inputs/calico-$F02_CALICO_VERSION.yaml"
for mode in ${F02_MODES-all split}; do
  "$here/deploy.sh" "$run_dir" "$work/images" "$mode"
  python3 -I "$here/acceptance.py" "$run_dir" "$mode" "$run_dir/evidence/$mode/acceptance.json" || status=1
done
exit "$status"
