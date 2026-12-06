# Runs inside the artifact emptyDir. Do not execute downloaded release files.
set -eu
umask 022
trap 'rm -f .download .setup-profile.json' EXIT
# A failed/restarted init must never leave an advertised partial profile.
rm -f setup-profile.json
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
# All inputs come from the chart's validated release values. Publish atomically
# only after both staged files have passed the exact byte-count and SHA checks.
printf '{"version":"%s","architecture":"%s","helper":{"sha256":"%s","size":%s},"runtime":{"sha256":"%s","size":%s}}\n' \
  "$VERSION" "$ARCH" "$HELPER_SHA256" "$HELPER_BYTES" "$PROBE_SHA256" "$PROBE_BYTES" > .setup-profile.json
mv -f .setup-profile.json setup-profile.json
