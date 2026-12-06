#!/usr/bin/env bash
# Run only after checkout and release-ref binding. Never push from this script.
set -euo pipefail
: "${VERSION:?release version required}"
if [[ "${TAG_NAME:-}" != vchart-0.6.5 ]]; then
  app_version="$(python3 scripts/release/chart-app-version.py "$VERSION")"
  if [[ ${TAG_NAME:-} == vchart-* || "$app_version" != "$VERSION" || ${USE_PUBLISHED_INSTALLER:-0} == 1 ]]; then
    # This is the repository the installer's pinned HTTPS downloader uses.
    INSTALLER_ASSETS="$(gh release view "v${app_version}" --repo fiztoz/uptime-phoenix \
      --json tagName,isDraft,assets --jq '{tagName,isDraft,assets:[.assets[]|{name,size,digest}]}')"
    export INSTALLER_ASSETS
  fi
  STAGES=chart bash scripts/release/dry-run.sh
  exit
fi

# One-time recovery of the archive that was released but never pushed to OCI.
# Repackaging even the same source changes gzip/tar bytes. Promote, do not rebuild.
[[ "$VERSION" == 0.6.5 ]] || exit 2
legacy_sha=6c1f29a5edaec232e3d921cb54a117c1be3aeec3
digest=9713cd86aa57dc3fb36fa6aeab30aa584068743a1e05f7cb9106bd4338cfe7b2
[[ "$(git rev-parse 'refs/tags/v0.6.5^{commit}')" == "$legacy_sha" ]]
git diff --quiet "$legacy_sha" HEAD -- charts/uptime-phoenix
out="${OUT_DIR:-dist/release-${VERSION}}/charts"
mkdir -p "$out"
tmp=$(mktemp)
trap 'rm -f "$tmp"' EXIT
curl -q -fsSL --proto '=https' --proto-redir '=https' --retry 2 --max-time 60 --max-filesize 76592 \
  -o "$tmp" "https://github.com/fiztoz/uptime-phoenix/releases/download/v0.6.5/uptime-phoenix-0.6.5.tgz"
[[ "$(wc -c < "$tmp")" -eq 76592 ]]
python3 - "$tmp" "$digest" <<'PY'
import hashlib
import sys
from pathlib import Path
if hashlib.sha256(Path(sys.argv[1]).read_bytes()).hexdigest() != sys.argv[2]:
    sys.exit("original chart archive digest mismatch")
PY
metadata="$(helm show chart "$tmp")"
grep -Fx 'version: 0.6.5' <<<"$metadata" >/dev/null
grep -Fx 'appVersion: 0.6.4' <<<"$metadata" >/dev/null
cp "$tmp" "$out/uptime-phoenix-0.6.5.tgz"
echo "Verified original v0.6.5 chart archive: $digest"
