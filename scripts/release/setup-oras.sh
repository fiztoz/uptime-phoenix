#!/usr/bin/env bash
# Pinned release-tool binary; used only by Ubuntu x86_64 publishing jobs.
set -euo pipefail
: "${RUNNER_TEMP:?GitHub runner temp directory required}"
: "${GITHUB_PATH:?GitHub runner PATH output required}"
if [[ $(uname -s) != Linux || $(uname -m) != x86_64 ]]; then
  echo 'Pinned ORAS download requires Linux x86_64.' >&2
  exit 1
fi
version=1.4.0
sha256=d8e1dce2fd8ce996f1d901845b688eb0cf505a6082897606f053825bb47935d1
bin_dir=$(mktemp -d "$RUNNER_TEMP/phoenix-oras.XXXXXX")
archive="$bin_dir/oras.tar.gz"
trap 'rm -f "$archive"' EXIT
curl -q -fsSL --proto '=https' --proto-redir '=https' --retry 2 --max-time 90 \
  --max-filesize 10000000 -o "$archive" \
  "https://github.com/oras-project/oras/releases/download/v${version}/oras_${version}_linux_amd64.tar.gz"
printf '%s  %s\n' "$sha256" "$archive" | sha256sum -c --status -
tar -xzf "$archive" -C "$bin_dir" oras
chmod 0755 "$bin_dir/oras"
printf '%s\n' "$bin_dir" >> "$GITHUB_PATH"
