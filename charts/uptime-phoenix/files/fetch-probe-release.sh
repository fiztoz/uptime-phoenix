# Runs inside the artifact emptyDir. Do not execute downloaded release files.
set -eu
umask 022
trap 'rm -f .download' EXIT
fetch() {
  name="$1_${VERSION}_linux_${ARCH}"
  digest=$2
  bytes=$3
  curl -q --fail --silent --show-error --location --proto '=https' --proto-redir '=https' \
    --connect-timeout 10 --max-time 300 --retry 2 --max-filesize "$bytes" \
    --output .download "https://github.com/fiztoz/uptime-phoenix/releases/download/v${VERSION}/$name"
  test "$(wc -c < .download)" -eq "$bytes" || { echo "size mismatch: $name" >&2; return 1; }
  printf '%s  .download\n' "$digest" | sha256sum -c - >/dev/null || { echo "checksum mismatch: $name" >&2; return 1; }
  mv -f .download "$name"
}
fetch phoenix-probe-admin "$HELPER_SHA256" "$HELPER_BYTES"
fetch uptime-phoenix-probe "$PROBE_SHA256" "$PROBE_BYTES"
