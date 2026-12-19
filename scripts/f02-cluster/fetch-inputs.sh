#!/usr/bin/env bash
# Download the pinned k3s binary, its airgap images and the Calico manifest
# into DEST, and verify each against the digests recorded in pins.env.
#
# Usage: fetch-inputs.sh DEST
set -euo pipefail

if [[ $# -ne 1 ]]; then
  sed -n '2,5p' "$0" >&2
  exit 2
fi
here=$(cd -- "$(dirname -- "$0")" && pwd -P)
# shellcheck source=scripts/f02-cluster/pins.env
source "$here/pins.env"
dest=$1
mkdir -p "$dest"
release="https://github.com/k3s-io/k3s/releases/download/${F02_K3S_VERSION/+/%2B}"
fetch() { curl -fsSL --retry 3 -o "$dest/$2" "$1"; }

fetch "$release/k3s" k3s
fetch "$release/k3s-airgap-images-amd64.tar.gz" k3s-airgap-images-amd64.tar.gz
fetch "$release/sha256sum-amd64.txt" sha256sum-amd64.txt
fetch "https://raw.githubusercontent.com/projectcalico/calico/$F02_CALICO_VERSION/manifests/calico.yaml" "calico-$F02_CALICO_VERSION.yaml"

(cd "$dest" && grep -E ' (k3s|k3s-airgap-images-amd64\.tar\.gz)$' sha256sum-amd64.txt | sha256sum -c -)
printf '%s  %s\n' "$F02_K3S_SHA256" k3s "$F02_K3S_AIRGAP_SHA256" k3s-airgap-images-amd64.tar.gz \
  "$F02_CALICO_MANIFEST_SHA256" "calico-$F02_CALICO_VERSION.yaml" | (cd "$dest" && sha256sum -c -)
chmod 0755 "$dest/k3s"
