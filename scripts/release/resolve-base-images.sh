#!/usr/bin/env bash
# Resolve the readable Dockerfile base tags to one immutable release-build lock.
set -euo pipefail

if ! command -v docker >/dev/null 2>&1; then
  echo "ERROR: Docker Buildx is required to resolve release base images" >&2
  exit 1
fi

resolve() {
  local key="$1" ref="$2" manifest digest
  manifest="$(docker buildx imagetools inspect "$ref" --format '{{json .Manifest}}')" || {
    echo "ERROR: could not resolve release base ${ref}" >&2
    exit 1
  }
  digest="$(python3 -c '
import json, re, sys
value = json.load(sys.stdin).get("digest", "")
if not re.fullmatch(r"sha256:[0-9a-f]{64}", value):
    raise SystemExit("registry returned an invalid manifest-list digest")
print(value)
' <<<"$manifest")" || {
    echo "ERROR: invalid manifest metadata for release base ${ref}" >&2
    exit 1
  }
  printf '%s=%s@%s\n' "$key" "$ref" "$digest"
}

resolve NODE_BASE_IMAGE node:22-alpine
resolve ALPINE_BASE_IMAGE alpine:3.24
resolve GO_BASE_IMAGE golang:1.27.5-alpine
resolve DISTROLESS_BASE_IMAGE gcr.io/distroless/static-debian12:nonroot
resolve NGINX_BASE_IMAGE nginxinc/nginx-unprivileged:1.31-alpine
