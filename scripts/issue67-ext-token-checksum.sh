#!/usr/bin/env bash
# Regression checks for extension launch credentials.
#
# The former extensions[].uiToken mode copied one durable secret into the
# extension pod and Phoenix, then exposed it in a browser-visible redirect.
# The chart now rejects that configuration. Tokenless extensions must continue
# to render normally, and their manifests must contain no managed UI_TOKEN.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
chart="${repo_root}/charts/uptime-phoenix"
tmp_dir="$(mktemp -d)"
trap 'rm -rf "${tmp_dir}"' EXIT

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

base_args=(
  template uptime-phoenix "${chart}"
  --set-string 'extensions[0].id=alpha'
  --set-string 'extensions[0].title=Alpha'
  --set-string 'extensions[0].path=/alpha'
  --set-string 'extensions[0].image=example.invalid/alpha:1'
)

helm "${base_args[@]}" >"${tmp_dir}/tokenless.yaml"
grep -q 'path: /alpha' "${tmp_dir}/tokenless.yaml" \
  || fail "tokenless extension ingress path did not render"
grep -q 'name: uptime-phoenix-ext-alpha' "${tmp_dir}/tokenless.yaml" \
  || fail "tokenless extension workload did not render"
if grep -q 'ext-alpha-ui-token\|name: UI_TOKEN\|ui_token=' "${tmp_dir}/tokenless.yaml"; then
  fail "tokenless extension manifests contain retired launch-token wiring"
fi

if helm "${base_args[@]}" \
  --set-string 'extensions[0].uiToken=fixture-static-secret' \
  >"${tmp_dir}/rejected.yaml" 2>"${tmp_dir}/rejected.err"; then
  fail "chart accepted extensions[0].uiToken"
fi
grep -q 'uiToken is unsupported because durable browser launch credentials are unsafe' \
  "${tmp_dir}/rejected.err" \
  || fail "uiToken rejection did not explain the unsafe launch configuration"

for unsafe_path in '/alpha?ui_token=fixture-static-secret' '/alpha#ui_token=fixture-static-secret'; do
  if helm "${base_args[@]}" --set-string "extensions[0].path=${unsafe_path}" \
    >"${tmp_dir}/unsafe-path.yaml" 2>"${tmp_dir}/unsafe-path.err"; then
    fail "chart accepted browser-visible extension path ${unsafe_path}"
  fi
done

echo "Extension launch credential rejection OK"
