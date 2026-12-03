#!/usr/bin/env bash
# One-time, exact-artifact recovery for the failed v0.6.6 publication.
# This step only reads GitHub and GHCR; the protected workflow publishes later.
set -euo pipefail

repo=fiztoz/uptime-phoenix
source_sha=75afbbba45dbfe449626a58f5fd9d97c45fe93dd
original_run=47157418849
artifact=15752272748
archive_digest=dcea5381294a068c77ae4f733fdcc15f52e81f32a2291872386c235526bfdfcd
chart_digest=8acc720b65df1766f6bb86948a0688bf7cfe54f54a0d092d000a89f315df21eb
: "${GITHUB_SHA:?expected recovery commit}"
: "${RUNNER_TEMP:?required runner temp}"
if [[ ${GITHUB_REPOSITORY:-} != "$repo" || ${GITHUB_REF:-} != refs/tags/vrecover-0.6.6 ]] ||
   ! [[ "$GITHUB_SHA" =~ ^[0-9a-f]{40}$ && $(git rev-parse HEAD) == "$GITHUB_SHA" ]]; then
  echo 'Wrong repository, ref or recovery commit.' >&2
  exit 1
fi
api() { gh api "repos/$repo/$1"; }
verify_digest() {
  python3 - "$1" "$2" <<'PY'
import hashlib
import sys
with open(sys.argv[2], "rb") as stream:
    if hashlib.file_digest(stream, "sha256").hexdigest() != sys.argv[1]:
        sys.exit("recovery artifact digest mismatch")
PY
}
api git/ref/tags/v0.6.6 | jq -e --arg sha "$source_sha" '.object.type == "commit" and .object.sha == $sha' >/dev/null
api "actions/runs/$original_run/attempts/1" | jq -e --arg sha "$source_sha" \
  '.event == "push" and .head_branch == "v0.6.6" and .head_sha == $sha and .conclusion == "failure"' >/dev/null
api "actions/runs/$original_run/attempts/1/jobs?per_page=100" | jq -e '
  [.jobs[] | select(.conclusion == "success") | .name] as $jobs |
  ["ci_gate", "dry-run", "dry-run / binaries", "dry-run / images", "dry-run / chart", "publish / chart"] - $jobs == []' >/dev/null

# The publisher itself must be an exact, successful full-CI main revision.
api "compare/$GITHUB_SHA...main" | jq -e --arg sha "$GITHUB_SHA" '.merge_base_commit.sha == $sha' >/dev/null
ci=$(api "actions/workflows/ci.yml/runs?event=push&branch=main&head_sha=$GITHUB_SHA&per_page=20" | jq -er --arg sha "$GITHUB_SHA" '
  [.workflow_runs[] | select(.event == "push" and .head_branch == "main" and .head_sha == $sha and .conclusion == "success")]
  | max_by(.run_number, .run_attempt) | select(. != null) | [.id, .run_attempt] | @tsv')
read -r ci_id ci_attempt <<<"$ci"
if ! [[ "$ci_id" =~ ^[0-9]+$ && "$ci_attempt" =~ ^[0-9]+$ ]]; then
  echo 'No verified main CI attempt found.' >&2
  exit 1
fi
api "actions/runs/$ci_id/attempts/$ci_attempt/jobs?per_page=100" | jq -e '
  [.jobs[] | select(.conclusion == "success") | .name] as $jobs |
  (["ci-scope", "backend", "frontend", "e2e", "helm", "docker", "mariadb-contract", "actionlint"] +
    [range(0;6) | "repository-race-\(.)"]) - $jobs == []' >/dev/null

api "actions/artifacts/$artifact" | jq -e --arg sha "$source_sha" --arg digest "sha256:$archive_digest" --argjson run "$original_run" '
  .name == "release-0.6.6" and .expired == false and .digest == $digest and
  .workflow_run.id == $run and .workflow_run.head_sha == $sha' >/dev/null

# Do not replace an existing application release. Only an explicit 404 counts.
tmp=$(mktemp -d "$RUNNER_TEMP/phx-recovery.XXXXXX")
trap 'rm -rf "$tmp"' EXIT
if api releases/tags/v0.6.6 > "$tmp/release.json" 2> "$tmp/release-error"; then
  echo 'v0.6.6 already has a GitHub Release; refusing to replace it.' >&2
  exit 1
fi
grep -Fq '(HTTP 404)' "$tmp/release-error"

# Download the exact combined artifact, verify its ZIP hash, and unpack once.
rel=dist/release-0.6.6
[[ ! -e "$rel" ]]
gh api --allow-escape-sequences "repos/$repo/actions/artifacts/$artifact/zip" > "$tmp/release.zip"
verify_digest "$archive_digest" "$tmp/release.zip"
mkdir -p "$rel"
unzip -q "$tmp/release.zip" -d "$rel"
rm -f "$tmp/release.zip"

chart="$rel/charts/uptime-phoenix-0.6.6.tgz"
verify_digest "$chart_digest" "$chart"
helm pull oci://ghcr.io/fiztoz/charts/uptime-phoenix --version 0.6.6 --destination "$tmp"
cmp "$chart" "$tmp/uptime-phoenix-0.6.6.tgz"
test -s "$rel/INVENTORY.md"
echo 'Verified original gated 0.6.6 artifact and already-published chart.'
