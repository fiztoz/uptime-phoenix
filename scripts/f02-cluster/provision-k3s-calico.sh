#!/usr/bin/env bash
# Provision a throwaway, single-node k3s cluster with Calico as the only
# NetworkPolicy enforcer, for the F02 deployed-federation acceptance (#385).
#
# Run as root on a DISPOSABLE Linux host or VM that runs no other cluster.
# Everything lives under RUN_DIR (k3s data dir, kubelet root, private
# kubeconfig, logs), plus the fixed host paths k3s, kubelet and Calico always
# use. The script records which of those paths existed before it started so
# teardown-k3s-calico.sh removes only what this run created.
#
# Usage: provision-k3s-calico.sh RUN_DIR CLUSTER_NAME K3S_BINARY K3S_AIRGAP_TARBALL CALICO_MANIFEST
#   CLUSTER_NAME must match ^f02-[a-z0-9-]{3,40}$ and becomes the node name.
#   K3S_BINARY and K3S_AIRGAP_TARBALL must already be verified against the
#   release sha256sum file; CALICO_MANIFEST is the release manifest.
set -euo pipefail

if [[ $# -ne 5 ]]; then
  sed -n '2,16p' "$0" >&2
  exit 2
fi
here=$(cd -- "$(dirname -- "$0")" && pwd -P)
# shellcheck source=scripts/f02-cluster/pins.env
source "$here/pins.env"
# shellcheck source=scripts/f02-cluster/lib.sh
source "$here/lib.sh"
run_dir=$1 name=$2 k3s_bin=$3 airgap=$4 calico=$5

[[ $(id -u) -eq 0 ]] || { echo 'run as root on a disposable host' >&2; exit 2; }
[[ $name =~ ^f02-[a-z0-9-]{3,40}$ ]] || { echo 'CLUSTER_NAME must match ^f02-[a-z0-9-]{3,40}$' >&2; exit 2; }
[[ ! -e $run_dir ]] || { echo "RUN_DIR $run_dir already exists; use a fresh one" >&2; exit 2; }
if pgrep -x k3s >/dev/null || pgrep -f 'containerd-shim' >/dev/null || [[ -e /run/k3s ]]; then
  echo 'another k3s/containerd instance is present; refusing to share a host' >&2
  exit 2
fi
"$k3s_bin" --version | grep -q "${F02_K3S_VERSION}" || { echo "k3s binary is not $F02_K3S_VERSION" >&2; exit 2; }

umask 077
mkdir -p "$run_dir"
run_dir=$(cd -- "$run_dir" && pwd -P)
data="$run_dir/k3s"
kubeconfig="$run_dir/kubeconfig"
mkdir -p "$data/agent/images" "$run_dir/logs" "$run_dir/evidence"

# Fixed host paths this stack may create; teardown removes only the absent ones.
host_paths=(/run/k3s /etc/rancher /var/lib/rancher /var/log/pods /var/log/containers
  /var/lib/calico /run/calico /var/run/calico /var/log/calico /var/lib/cni /run/xtables.lock
  /var/run/nodeagent /run/nodeagent /etc/cni /opt/cni /run/netns)
{
  printf 'F02_CLUSTER_NAME=%q\n' "$name"
  printf 'F02_K3S_DATA=%q\n' "$data"
  printf 'F02_KUBECONFIG=%q\n' "$kubeconfig"
  printf 'F02_K3S_BIN=%q\n' "$k3s_bin"
  for p in "${host_paths[@]}"; do
    [[ -e $p ]] || printf 'F02_CREATED_PATH=%q\n' "$p"
  done
} > "$run_dir/state.env"
# Inventory before provisioning, for the cleanup comparison.
f02_inventory > "$run_dir/evidence/inventory-before.txt"

cp -- "$airgap" "$data/agent/images/"
# Hosts that withhold CAP_SYS_RESOURCE (some sandboxed VMs) cannot lower
# oom_score_adj, so runc fails every sandbox kubelet asks to protect. Let
# containerd clamp the request instead of failing. Recorded as evidence.
if ! python3 -c 'import sys; sys.exit(0 if int(open("/proc/self/status").read().split("CapEff:")[1].split()[0], 16) >> 24 & 1 else 1)'; then
  mkdir -p "$data/agent/etc/containerd/config-v3.toml.d"
  printf "[plugins.'io.containerd.cri.v1.runtime']\n  restrict_oom_score_adj = true\n" \
    > "$data/agent/etc/containerd/config-v3.toml.d/10-f02-restrict-oom.toml"
  echo 'host_adjustment=containerd restrict_oom_score_adj (no CAP_SYS_RESOURCE)' >> "$run_dir/evidence/host-adjustments.txt"
fi
cgroup_args=()
if [[ ! -f /sys/fs/cgroup/cgroup.controllers ]]; then
  # Kubernetes >= 1.35 refuses cgroup v1 unless the kubelet opts in.
  cgroup_args=(--kubelet-arg=fail-cgroupv1=false)
  echo 'host_adjustment=kubelet fail-cgroupv1=false (cgroup v1 host)' >> "$run_dir/evidence/host-adjustments.txt"
fi
# Calico's ebpf-bootstrap init container only prepares the BPF dataplane and
# needs Bidirectional propagation (shared / and /sys). This run uses the
# iptables dataplane; drop it on hosts whose mounts are private rather than
# changing the host's mount propagation.
drop_ebpf_bootstrap=0
for m in / /sys; do
  awk -v m="$m" '$5 == m && /shared:/ {found=1} END {exit !found}' /proc/self/mountinfo || drop_ebpf_bootstrap=1
done
[[ $drop_ebpf_bootstrap -eq 0 ]] || echo 'host_adjustment=calico ebpf-bootstrap init container removed (private mounts, iptables dataplane)' >> "$run_dir/evidence/host-adjustments.txt"
# Images are preloaded; keep the agent proxy (if any) away from cluster traffic.
# k3s needs the conventional umask: containerd unpacks image snapshots with it,
# and a 077 umask leaves every non-root container unable to read its rootfs.
umask 022
env -u HTTPS_PROXY -u HTTP_PROXY -u https_proxy -u http_proxy -u NO_PROXY -u no_proxy \
  setsid "$k3s_bin" server \
    --data-dir "$data" \
    --write-kubeconfig "$kubeconfig" --write-kubeconfig-mode 0600 \
    --node-name "$name" \
    --cluster-cidr 10.42.0.0/16 --service-cidr 10.43.0.0/16 \
    --flannel-backend=none --disable-network-policy --disable=metrics-server \
    --kubelet-arg="root-dir=$run_dir/kubelet" \
    "${cgroup_args[@]}" \
    > "$run_dir/logs/k3s.log" 2>&1 < /dev/null &
echo $! > "$run_dir/k3s.pid"
umask 077
echo "F02_K3S_PID=$(cat "$run_dir/k3s.pid")" >> "$run_dir/state.env"

kc() { "$k3s_bin" kubectl --kubeconfig "$kubeconfig" "$@"; }
for _ in $(seq 1 120); do
  [[ -s $kubeconfig ]] && kc get --raw /readyz >/dev/null 2>&1 && break
  sleep 2
done
kc get --raw /readyz >/dev/null
kc config rename-context default "$name" >/dev/null

# Ask the CRI where it loads CNI binaries and config. With
# --flannel-backend=none k3s writes no CNI section, so containerd keeps its
# defaults (/opt/cni/bin, /etc/cni/net.d); do not assume either way.
cri_info=""
for _ in $(seq 1 60); do
  cri_info=$("$k3s_bin" crictl --config "$data/agent/etc/crictl.yaml" info 2>/dev/null) && break
  sleep 1
done
read -r cni_bin cni_conf < <(python3 -c 'import json, sys
c = json.load(sys.stdin)["cniconfig"]
print(c["PluginDirs"][0], c["PluginConfDir"])' <<< "$cri_info")
[[ $cni_bin == /* && $cni_conf == /* ]] || { echo 'could not read CNI dirs from the CRI' >&2; exit 1; }
echo "cni_bin_dir=$cni_bin cni_conf_dir=$cni_conf" > "$run_dir/evidence/cni-dirs.txt"
mkdir -p "$cni_conf"

ctr_import() { "$k3s_bin" ctr --address /run/k3s/containerd/containerd.sock -n k8s.io images import "$@"; }
if [[ -n ${F02_CALICO_REGISTRY:-} ]] && command -v docker >/dev/null; then
  calico_refs=()
  for image in "${F02_CALICO_IMAGES[@]}"; do
    docker image inspect "$F02_CALICO_REGISTRY/$image" >/dev/null 2>&1 || docker pull -q "$F02_CALICO_REGISTRY/$image" >/dev/null
    calico_refs+=("$F02_CALICO_REGISTRY/$image")
  done
  docker save -o "$run_dir/calico-images.tar" "${calico_refs[@]}"
  ctr_import "$run_dir/calico-images.tar" >/dev/null
fi

# Calico: single node, no encapsulation (no IPIP/VXLAN needed), pool = k3s
# cluster CIDR, CNI paths = the ones k3s's containerd reads.
python3 - "$calico" "$run_dir/calico.yaml" "$cni_bin" "$cni_conf" "${F02_CALICO_REGISTRY:-}" "$drop_ebpf_bootstrap" <<'PY'
import re, sys
src, dst, cni_bin, cni_conf, registry, drop_ebpf = sys.argv[1:]
text = open(src).read()
def must(pattern, repl, count=1):
    global text
    new, n = re.subn(pattern, repl, text, count=count, flags=re.S)
    if n == 0:
        sys.exit(f"Calico manifest changed: {pattern!r} not found")
    text = new
must(r'(- name: CALICO_IPV4POOL_IPIP\n\s+value: )"Always"', r'\1"Never"')
must(r'(- name: CALICO_IPV4POOL_VXLAN\n\s+value: )"[A-Za-z]+"', r'\1"Never"')
must(r'# - name: CALICO_IPV4POOL_CIDR\n(\s+)#   value: "[^"]+"',
     r'- name: CALICO_IPV4POOL_CIDR\n\1  value: "10.42.0.0/16"')
must(r'path: /opt/cni/bin\n', f'path: {cni_bin}\n'.replace('\\', r'\\'))
must(r'path: /etc/cni/net.d\n', f'path: {cni_conf}\n'.replace('\\', r'\\'))
if drop_ebpf == "1":
    must(r'\n        # This init container mounts the necessary filesystems needed by the BPF data plane\n.*?- name: "ebpf-bootstrap"\n.*?(?=\n      containers:\n)', '', count=1)
if registry:
    text, n = re.subn(r'image: quay\.io/calico/', f'image: {registry}/', text)
    if n == 0:
        sys.exit("Calico manifest no longer names quay.io/calico images")
    text = text.replace('imagePullPolicy: Always', 'imagePullPolicy: IfNotPresent')
open(dst, 'w').write(text)
PY
sha256sum "$calico" "$run_dir/calico.yaml" > "$run_dir/evidence/calico-manifest.sha256"
kc apply -f "$run_dir/calico.yaml" > "$run_dir/logs/calico-apply.log"
kc -n kube-system rollout status ds/calico-node --timeout=600s
kc -n kube-system rollout status deploy/calico-kube-controllers --timeout=600s
kc wait --for=condition=Ready "node/$name" --timeout=300s
kc -n kube-system rollout status deploy/coredns --timeout=300s
kc -n kube-system wait --for=condition=Available deploy/local-path-provisioner --timeout=300s

# CNI enforcement controls: prove Calico enforces policy before relying on it.
ns="f02-cni-control"
kc create namespace "$ns" >/dev/null
kc -n "$ns" run server --image=docker.io/library/busybox:1.36 --image-pull-policy=IfNotPresent \
  --labels=app=server --port=8080 -- sh -c 'mkdir -p /w && echo ok > /w/index.html && httpd -f -p 8080 -h /w' >/dev/null
kc -n "$ns" expose pod server --port=8080 >/dev/null
for role in good bad; do
  kc -n "$ns" run "client-$role" --image=docker.io/library/busybox:1.36 --image-pull-policy=IfNotPresent \
    --labels="app=client,role=$role" -- sleep 3600 >/dev/null
done
kc -n "$ns" wait --for=condition=Ready pod --all --timeout=300s >/dev/null
probe() { kc -n "$ns" exec "client-$1" -- wget -q -T 3 -O - "http://server.$ns.svc.cluster.local:8080/" 2>/dev/null | grep -q ok && echo ok || echo denied; }
no_policy_good=$(probe good) no_policy_bad=$(probe bad)
kc -n "$ns" apply -f - >/dev/null <<EOF
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: only-good}
spec:
  podSelector: {matchLabels: {app: server}}
  policyTypes: [Ingress]
  ingress:
    - from: [{podSelector: {matchLabels: {role: good}}}]
      ports: [{protocol: TCP, port: 8080}]
EOF
sleep 5
policy_good=$(probe good) policy_bad=$(probe bad)
{
  echo "CNI_CONTROL_NO_POLICY_GOOD=$no_policy_good"
  echo "CNI_CONTROL_NO_POLICY_BAD=$no_policy_bad"
  echo "CNI_CONTROL_POLICY_GOOD=$policy_good"
  echo "CNI_CONTROL_POLICY_BAD=$policy_bad"
} | tee "$run_dir/evidence/cni-controls.txt"
kc delete namespace "$ns" --wait=true >/dev/null
if [[ $no_policy_good/$no_policy_bad/$policy_good/$policy_bad != ok/ok/ok/denied ]]; then
  echo 'CNI enforcement controls failed: Calico is not enforcing NetworkPolicy' >&2
  exit 1
fi
{
  echo "k3s: $("$k3s_bin" --version | head -1)"
  echo "calico: $F02_CALICO_VERSION (${F02_CALICO_REGISTRY:-quay.io/calico})"
  echo "cgroup: $([[ -f /sys/fs/cgroup/cgroup.controllers ]] && echo v2 || echo v1)"
  echo "kernel: $(uname -r)"
  kc get nodes -o wide --no-headers | awk '{print "node:", $1, $2, $5, $8, $9}'
} | tee "$run_dir/evidence/cluster.txt"
echo "Cluster $name ready. KUBECONFIG=$kubeconfig"
