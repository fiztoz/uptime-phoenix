#!/usr/bin/env bash
# Build the disposable images for the F02 deployed-federation acceptance run
# (#385): Phoenix all-in-one, split API and split worker, plus the pinned ECS
# and Kafka receiver handlers serving synthetic fixtures.
#
# Phoenix binaries are compiled on the host with the same `go build` flags,
# build tags and distroless final stage as Dockerfile and Dockerfile.split:
# the split API embeds web/dist (no `noweb` tag) and only the worker uses
# `-tags noweb`. Receivers are the pinned production muxes compiled as test
# binaries with overlays from scripts/testdata/federation.
#
# Usage: build-images.sh OUT_DIR ECS_CHECKOUT KAFKA_CHECKOUT
# Writes OUT_DIR/images.tar (docker save) and OUT_DIR/images.env.
set -euo pipefail

if [[ $# -ne 3 ]]; then
  printf 'Usage: %s OUT_DIR /path/to/ecs-phoenix-ext /path/to/kafka-phoenix-ext\n' "$0" >&2
  exit 2
fi
here=$(cd -- "$(dirname -- "$0")" && pwd -P)
root=$(cd -- "$here/../.." && pwd -P)
run_dir=$1
ecs=$(cd -- "$2" && pwd -P)
kafka=$(cd -- "$3" && pwd -P)
# shellcheck source=scripts/f02-cluster/pins.env
source "$here/pins.env"

verify_revision() {
  local dir=$1 expected=$2 role=$3 head
  head=$(git -C "$dir" rev-parse --verify HEAD)
  if [[ "$head" != "$expected" || -n $(git -C "$dir" status --porcelain) ]]; then
    printf '%s requires a clean checkout at %s (found %s)\n' "$role" "$expected" "$head" >&2
    exit 2
  fi
}
verify_revision "$ecs" "$F02_ECS_REVISION" ECS
verify_revision "$kafka" "$F02_KAFKA_REVISION" Kafka
[[ -d "$run_dir" ]] || { printf 'output directory %s does not exist\n' "$run_dir" >&2; exit 2; }
command -v docker >/dev/null || { echo 'docker is required to package images' >&2; exit 2; }

phoenix_rev=$(git -C "$root" rev-parse HEAD)
# Only these paths reach the Phoenix binaries and the deployed chart.
app_paths=(cmd internal web go.mod go.sum assets.go assets_noweb.go charts/uptime-phoenix)
dirty=false
[[ -z $(git -C "$root" status --porcelain -- "${app_paths[@]}") ]] || dirty=true
app_tree=$(git -C "$root" ls-tree -r HEAD -- "${app_paths[@]}" | git -C "$root" hash-object --stdin)
tag="f02-${phoenix_rev:0:12}"
version="$tag"
work=$(mktemp -d "${TMPDIR:-/tmp}/f02-images.XXXXXX")
trap 'rm -rf -- "$work"' EXIT

if [[ ! -f "$root/web/dist/index.html" ]]; then
  (cd -- "$root/web" && bun install --frozen-lockfile && bun run build)
fi
test -f "$root/web/dist/index.html"

ldflags="-s -w -X github.com/fiztoz/uptime-phoenix/internal/version.Version=${version}"
(
  cd -- "$root"
  export CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOMAXPROCS=2
  go build -trimpath -ldflags="$ldflags" -o "$work/all/uptime-phoenix" ./cmd/app
  go build -trimpath -ldflags="$ldflags" -o "$work/api/uptime-phoenix-api" ./cmd/api
  go build -trimpath -tags noweb -ldflags="$ldflags" -o "$work/worker/uptime-phoenix-worker" ./cmd/worker
)

overlay() {
  local repo=$1 fixture=$2 manifest=$3
  python3 -c 'import json, sys
print(json.dumps({"Replace": {
  sys.argv[1] + "/internal/http/f02_cluster_fixture_test.go": sys.argv[2],
  sys.argv[1] + "/internal/http/f02_cluster_common_test.go": sys.argv[3]}}))' \
    "$repo" "$fixture" "$root/scripts/testdata/federation/cluster_receiver_common_test.go" > "$manifest"
}
overlay "$ecs" "$root/scripts/testdata/federation/ecs_cluster_receiver_test.go" "$work/ecs.json"
overlay "$kafka" "$root/scripts/testdata/federation/kafka_cluster_receiver_test.go" "$work/kafka.json"
mkdir -p "$work/ecs" "$work/kafka"
(cd -- "$ecs" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -c -mod=readonly -trimpath \
  -overlay "$work/ecs.json" -o "$work/ecs/receiver.test" ./internal/http)
(cd -- "$kafka" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -c -mod=readonly -trimpath \
  -overlay "$work/kafka.json" -o "$work/kafka/receiver.test" ./internal/http)

base=$F02_DISTROLESS_IMAGE
cat > "$work/all/Dockerfile" <<EOF
FROM $base
COPY uptime-phoenix /uptime-phoenix
EXPOSE 3000
USER 65532
ENV MODE=all
ENTRYPOINT ["/uptime-phoenix"]
EOF
cat > "$work/api/Dockerfile" <<EOF
FROM $base
COPY uptime-phoenix-api /uptime-phoenix-api
EXPOSE 3000
USER 65532
ENTRYPOINT ["/uptime-phoenix-api"]
EOF
cat > "$work/worker/Dockerfile" <<EOF
FROM $base
COPY uptime-phoenix-worker /uptime-phoenix-worker
USER 65532
ENTRYPOINT ["/uptime-phoenix-worker"]
EOF
for receiver in ecs kafka; do
  test_name=TestServeClusterECSFixture
  [[ $receiver == kafka ]] && test_name=TestServeClusterKafkaFixture
  cat > "$work/$receiver/Dockerfile" <<EOF
FROM $base
COPY receiver.test /receiver.test
USER 65532
ENTRYPOINT ["/receiver.test", "-test.run", "^${test_name}\$", "-test.v", "-test.timeout", "0"]
EOF
done

images=(
  "f02.local/uptime-phoenix:$tag=all"
  "f02.local/uptime-phoenix-api:$tag=api"
  "f02.local/uptime-phoenix-worker:$tag=worker"
  "f02.local/ecs-fixture:$tag=ecs"
  "f02.local/kafka-fixture:$tag=kafka"
)
refs=()
for entry in "${images[@]}"; do
  ref=${entry%=*}
  docker build --network none --pull=false -q -t "$ref" \
    --label "f02.phoenix-revision=$phoenix_rev" --label "f02.dirty=$dirty" "$work/${entry##*=}" >/dev/null
  refs+=("$ref")
done
# Third-party runtime images the chart references, at the chart's defaults.
for ref in "${F02_RUNTIME_IMAGES[@]}"; do
  docker image inspect "$ref" >/dev/null 2>&1 || docker pull -q "$ref" >/dev/null
  refs+=("$ref")
done
docker save -o "$run_dir/images.tar" "${refs[@]}"
{
  printf 'F02_IMAGE_TAG=%q\n' "$tag"
  printf 'F02_PHOENIX_REVISION=%q\n' "$phoenix_rev"
  printf 'F02_PHOENIX_DIRTY=%q\n' "$dirty"
  printf 'F02_PHOENIX_APP_TREE=%q\n' "$app_tree"
  printf 'F02_FIXTURE_SHA256=%q\n' "$(cat "$root"/scripts/testdata/federation/*cluster_receiver_test.go | sha256sum | cut -c1-64)"
  printf 'F02_IMAGES=%q\n' "${refs[*]}"
} > "$run_dir/images.env"
# Evidence that the split API binary embeds the dashboard and the worker does not.
for bin in all/uptime-phoenix api/uptime-phoenix-api worker/uptime-phoenix-worker; do
  printf '%s embedded_immutable_js_assets=%s\n' "$bin" \
    "$(grep -a -o '_app/immutable/[A-Za-z0-9._/-]*[.]js' "$work/$bin" | sort -u | wc -l)"
done | tee "$run_dir/binary-embed.txt"
printf 'Built %s images for Phoenix %s (dirty=%s)\n' "${#refs[@]}" "$phoenix_rev" "$dirty"
