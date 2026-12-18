#!/usr/bin/env bash
# Remove only what provision-k3s-calico.sh created for RUN_DIR: the k3s
# server and its containers, pod network namespaces and mounts, the Calico
# and kube-proxy iptables chains, host paths that did not exist before the
# run, and RUN_DIR itself (after copying its evidence out). No global prune.
#
# Usage: teardown-k3s-calico.sh RUN_DIR EVIDENCE_OUT_DIR
# Safe to run more than once and after a failed provision.
set -uo pipefail

if [[ $# -ne 2 ]]; then
  sed -n '2,9p' "$0" >&2
  exit 2
fi
here=$(cd -- "$(dirname -- "$0")" && pwd -P)
# shellcheck source=scripts/f02-cluster/lib.sh
source "$here/lib.sh"
run_dir=$1 out=$2
[[ $(id -u) -eq 0 ]] || { echo 'run as root' >&2; exit 2; }
[[ -f $run_dir/state.env ]] || { echo "no state.env in $run_dir; nothing recorded to remove" >&2; exit 2; }
run_dir=$(cd -- "$run_dir" && pwd -P)
created=()
while IFS= read -r line; do
  case $line in
    F02_CREATED_PATH=*) eval "created+=(${line#F02_CREATED_PATH=})" ;;
    F02_*=*) eval "$line" ;;
  esac
done < "$run_dir/state.env"
mkdir -p "$out"
status=0
log() { printf '%s\n' "$*" | tee -a "$out/teardown.log"; }

# shellcheck disable=SC2153 # F02_K3S_BIN and F02_KUBECONFIG come from state.env above
kc() { "$F02_K3S_BIN" kubectl --kubeconfig "$F02_KUBECONFIG" --request-timeout=20s "$@"; }
# 1. Delete the run's workload namespaces while the CNI still runs, so pods
#    are torn down through CNI DEL rather than by killing shims.
if [[ -n ${F02_K3S_PID:-} ]] && kill -0 "$F02_K3S_PID" 2>/dev/null; then
  for ns in $(kc get ns -l f02.run -o name 2>/dev/null) namespace/f02-cni-control; do
    kc delete "$ns" --wait=true --timeout=180s --ignore-not-found >/dev/null 2>&1 || true
  done
  log "workload namespaces deleted"
  kill -TERM "$F02_K3S_PID" 2>/dev/null
  for _ in $(seq 1 60); do kill -0 "$F02_K3S_PID" 2>/dev/null || break; sleep 1; done
  kill -KILL "$F02_K3S_PID" 2>/dev/null || true
  log "k3s server stopped"
fi

# 2. Kill this run's container shims and their children (k3s-killall style),
#    selected by the run's data directory, never by a global pattern.
killtree() {
  local pid
  for pid in "$@"; do
    [[ -n $pid ]] || continue
    killtree $(pgrep -P "$pid" 2>/dev/null)
    kill -KILL "$pid" 2>/dev/null || true
  done
}
killtree $(pgrep -f "$F02_K3S_DATA/data/[^/]+/bin/containerd-shim" 2>/dev/null)
killtree $(pgrep -f "$F02_K3S_DATA/data/[^/]+/bin/containerd( |$)" 2>/dev/null)
sleep 2
left=$(pgrep -f "$F02_K3S_DATA" 2>/dev/null | wc -l)
log "remaining run processes: $left"
[[ $left -eq 0 ]] || status=1

# 3. Unmount everything under the run and the fixed runtime paths it created.
unmount_under() {
  local prefix=$1
  awk -v p="$prefix" '$2 == p || index($2, p "/") == 1 {print $2}' /proc/mounts | sort -r | while read -r m; do
    umount -l "$m" 2>/dev/null || umount -f "$m" 2>/dev/null || true
  done
}
unmount_under "$run_dir"
for p in /run/k3s /run/netns /var/run/netns "${created[@]}"; do
  case " ${created[*]} " in *" $p "*) unmount_under "$p" ;; esac
done
while read -r m; do umount -l "$m" 2>/dev/null || true; rm -f -- "$m"; done < <(awk '$2 ~ "^/(var/)?run/netns/cni-" {print $2}' /proc/mounts)
# Calico's init container mounts bpffs and a cgroup2 view only if absent before.
if ! grep -qx '/sys/fs/bpf' <(sed -n '/^## mounts/,/^## /p' "$run_dir/evidence/inventory-before.txt"); then
  umount /sys/fs/bpf 2>/dev/null || true
fi
log "mounts released"

# 4. Remove iptables chains and rules owned by kube-proxy, CNI and Calico.
for tool in iptables ip6tables; do
  if command -v "$tool-save" >/dev/null; then
    "$tool-save" | grep -v -E 'KUBE-|CNI-|cali-|cali:|flannel|FLANNEL' | "$tool-restore" || status=1
  fi
done
log "kube-proxy/CNI/Calico iptables rules removed"
# iptables-nft leaves the built-in tables behind once their rules are gone.
# Calico also writes its own calico-* tables (e.g. arp calico-arp). Delete a
# table only if it was absent before the run and is now empty or Calico's.
if command -v nft >/dev/null; then
  before_tables=$(sed -n '/^## nft tables/,/^## /p' "$run_dir/evidence/inventory-before.txt")
  while read -r _ family table; do
    grep -qx "table $family $table" <<< "$before_tables" && continue
    rules=$(nft list table "$family" "$table" | grep -v -E '^\s*(table|chain|type|policy|}|$)' | grep -c . || true)
    if [[ $rules -eq 0 ]]; then
      nft delete table "$family" "$table" && log "removed empty nft table $family $table"
    elif [[ $table == calico-* ]]; then
      nft delete table "$family" "$table" && log "removed Calico nft table $family $table ($rules rules)"
    else
      log "kept nft table $family $table: $rules rules, not recognised as this run's"
      status=1
    fi
  done < <(nft list tables 2>/dev/null)
fi

# 5. Copy evidence out, then remove created host paths and the run directory.
cp -a "$run_dir/evidence/." "$out/" 2>/dev/null || true
for f in "$run_dir"/logs/*.log; do [[ -f $f ]] && cp -- "$f" "$out/" ; done
for p in "${created[@]}"; do
  [[ -e $p || -L $p ]] && rm -rf -- "$p" && log "removed $p"
done
rm -rf -- "$run_dir" && log "removed $run_dir"

# 6. Inventory after teardown, compared with the pre-run inventory.
f02_inventory > "$out/inventory-after.txt"
if diff -u "$out/inventory-before.txt" "$out/inventory-after.txt" > "$out/inventory.diff"; then
  log "inventory matches the pre-run inventory"
else
  log "inventory differs from the pre-run inventory; see inventory.diff"
  status=1
fi
for p in "${created[@]}" "$run_dir"; do
  [[ -e $p ]] && { log "still present: $p"; status=1; }
done
exit "$status"
