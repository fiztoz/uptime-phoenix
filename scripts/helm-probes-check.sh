#!/usr/bin/env bash
# ─── Phoenix — remote-probe chart assertions ──────────────────────────────────
# Asserts the probes feature flag renders exactly what it claims:
#
#   * default renders (single pod and split worker) contain NO probe wiring, so
#     the pre-probe topology — single-pod defaults and split-image behavior —
#     is preserved;
#   * probes.enabled=true without an installation-key Secret reference fails the
#     render loudly instead of shipping a pod that cannot start
#     (PROBES_ENABLED without PROBE_SECRET_KEY_FILE is a startup error);
#   * probes.enabled=true with the reference wires both API and worker roles:
#     the flag, the key file path and the Secret mount. MODE determines which
#     role runs background workers.
#
# Wired into `make helm-validate` (and therefore CI). Run helm lint first.
set -euo pipefail

chart=charts/uptime-phoenix
release=uptime-phoenix
fail() { echo "helm-probes-check: $*" >&2; exit 1; }

render() { helm template "$release" "$chart" "$@"; }

echo "==> probes defaults render no probe wiring (single pod + split API/worker)"
# shellcheck disable=SC2086
for mode_args in "" "--set database.engine=mariadb --set mariadb.enabled=true --set mode=worker" "--set mode=api"; do
  out=$(render ${mode_args})
  if grep -q "PROBES_ENABLED\|PROBE_SECRET_KEY_FILE\|probe-key" <<<"$out"; then
    fail "probe wiring rendered while probes.enabled=false (${mode_args:-single pod})"
  fi
done

echo "==> probes.enabled=true without a secret reference fails the render"
if render --set probes.enabled=true >/dev/null 2>&1; then
  fail "probes.enabled=true rendered without probes.secretName"
fi

echo "==> probes.enabled=true wires the worker role from the named Secret"
out=$(render --set probes.enabled=true --set probes.secretName=phx-probe-key)
for needle in \
  'name: PROBES_ENABLED' \
  'name: PROBE_SECRET_KEY_FILE' \
  'value: "/etc/uptime-phoenix/probe-key/installation-key"' \
  'mountPath: /etc/uptime-phoenix/probe-key' \
  'secretName: phx-probe-key' \
  'readOnly: true' \
  'name: prepare-probe-key' \
  'subPath: private' \
  'medium: Memory' \
  'chmod 0400'; do
  grep -q "$needle" <<<"$out" || fail "enabled render is missing: $needle"
done

echo "==> the API tier receives management configuration and the same key"
out=$(render --set mode=api --set probes.enabled=true --set probes.secretName=phx-probe-key)
for needle in 'name: PROBES_ENABLED' 'name: PROBE_SECRET_KEY_FILE' 'secretName: phx-probe-key' 'mountPath: /etc/uptime-phoenix/probe-key'; do
  grep -q "$needle" <<<"$out" || fail "API render is missing: $needle"
done

echo "==> application startup budgets suppress liveness during migrations"
for mode in all api split; do
  out=$(render --show-only "templates/$([ "$mode" = all ] && echo deployment.yaml || echo deployment-api.yaml)" --set mode="$mode" --set database.engine=mariadb --set mariadb.enabled=true)
  grep -q 'startupProbe:' <<<"$out" || fail "$mode lacks startupProbe"
  grep -q 'failureThreshold: 180' <<<"$out" || fail "$mode lacks migration startup budget"
done

echo "==> custom secret keys become the mounted file name"
out=$(render --set mode=worker --set database.engine=mariadb --set mariadb.enabled=true \
  --set probes.enabled=true --set probes.secretName=phx-probe-key --set probes.secretKey=my-key)
grep -q 'value: "/etc/uptime-phoenix/probe-key/my-key"' <<<"$out" || fail "custom probes.secretKey not mounted"
grep -q 'key: my-key' <<<"$out" || fail "custom probes.secretKey not read from the Secret"

echo "==> application storage claims have a rendered consumer"
out=$(render)
grep -q 'name: uptime-phoenix-data' <<<"$out" || fail "all-in-one default lacks its data PVC"
grep -q 'claimName: uptime-phoenix-data' <<<"$out" || fail "all-in-one default does not mount its data PVC"
for mode in api worker split; do
  out=$(render --set mode="$mode" --set database.engine=mariadb --set mariadb.enabled=true)
  if grep -q 'name: uptime-phoenix-data\|claimName: uptime-phoenix-data' <<<"$out"; then
    fail "$mode renders an unconsumed application data claim"
  fi
  grep -q 'name: uptime-phoenix-mariadb' <<<"$out" || fail "$mode lacks the MariaDB data claim"
  grep -q 'claimName: uptime-phoenix-mariadb' <<<"$out" || fail "$mode does not mount MariaDB storage"
done

echo "==> upgrading old hub values without an sshInstall map stays valid"
render --set probes.sshInstall=null --set mode=api >/dev/null

echo "==> the public SSH profile supplies its file paths only to API/all Pods"
profile="$chart/values-probe-ssh-public-amd64.yaml"
split=(--set mode=split,database.engine=mariadb,mariadb.enabled=true,valkey.enabled=true)
for template in deployment-api deployment; do
  opts=(--set mode=all)
  if [[ $template == deployment-api ]]; then opts=("${split[@]}"); fi
  out=$(render --show-only "templates/$template.yaml" "${opts[@]}" -f "$profile")
  for needle in 'name: prepare-stage-key' 'name: fetch-probe-release' 'secretName: "phx-probe-stage"' \
    'name: PROBE_SSH_INSTALL_ENABLED' 'value: /etc/phoenix-installer/private/stage.key' \
    'mountPath: /etc/phoenix-installer/private' 'value: /opt/phoenix-installer/artifacts' \
    'mountPath: /opt/phoenix-installer/artifacts' 'workingDir: /artifacts' 'mountPath: /artifacts'; do
    grep -Fq "$needle" <<<"$out" || fail "$template missing $needle"
  done
  for pin in '0.6.8' amd64 01f737737181c928143e4cbc3d5833401f2c89da7641f9474ce73063a5c3f657 \
    51769504 bfe4141d0292580dfd5426563a2fe90b12f8096266fe5777318c319f67795807 48267424; do
    grep -Fq "value: \"$pin\"" <<<"$out" || fail "public profile missing default release pin: $pin"
  done
  if grep -q probe-docker-artifacts <<<"$out"; then fail "Docker PVC must be opt-in"; fi
  docker_out=$(render --show-only "templates/$template.yaml" "${opts[@]}" -f "$profile" --set probes.sshInstall.dockerArtifactClaim=probe-oci)
  for needle in 'claimName: "probe-oci"' 'subPath: setup-docker.json' 'subPath: uptime-phoenix-probe_0.6.8_oci'; do
    grep -Fq "$needle" <<<"$docker_out" || fail "$template missing Docker staging: $needle"
  done
  if grep -q PROBE_ENDPOINT_POLICY_FILE <<<"$out"; then fail "public profile must use the default endpoint policy"; fi
done
out=$(render --show-only templates/deployment-worker.yaml "${split[@]}" -f "$profile")
grep -q PROBE_SECRET_KEY_FILE <<<"$out" || fail "worker lost the installation key"
if grep -Eq 'phx-probe-stage|prepare-stage-key|probe-stage-key|probe-install-artifacts|fetch-probe-release|PROBE_SSH_INSTALL_ENABLED|PROBE_ENDPOINT_POLICY_FILE' <<<"$out"; then
  fail "installer wiring leaked into the worker"
fi
out=$(render --show-only templates/deployment.yaml --set probes.enabled=true,probes.secretName=phx-probe-key)
if grep -Eq 'prepare-stage-key|fetch-probe-release|PROBE_SSH_INSTALL_ENABLED' <<<"$out"; then fail "installer is not opt-in"; fi

reject() {
  local override=$1 expected=$2
  if out=$(render -f "$profile" --set "$override" 2>&1); then fail "accepted invalid setting: $override"; fi
  grep -Fq "$expected" <<<"$out" || fail "wrong validation error for $override"
}
reject 'probes.enabled=false' 'requires probes.enabled=true'
reject 'probes.sshInstall.stageSecretName=' 'separate existing Secret'
reject 'probes.sshInstall.stageSecretName=phx-probe-key' 'separate existing Secret'
reject 'mode=worker,database.engine=mariadb,mariadb.enabled=true' 'requires an API workload'
reject 'probes.sshInstall.downloadImage=example:latest' 'digest-pinned'
reject 'probes.sshInstall.release.version=../invalid' 'release.version'
reject 'probes.sshInstall.release.architecture=x86_64' 'release.architecture'
reject 'probes.sshInstall.release.helper.sha256=invalid' 'SHA-256'
reject 'probes.sshInstall.release.probe.bytes=134217729' 'positive integer'
reject 'config.env[0].name=PROBE_ENDPOINT_POLICY_FILE' 'remove PROBE_ENDPOINT_POLICY_FILE'
echo "helm-probes-check: ok"
