package provisioning

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadProbeSetupProfile(t *testing.T) {
	const helperName = "phoenix-probe-admin_8.4.2_linux_arm64"
	const runtimeName = "uptime-phoenix-probe_8.4.2_linux_arm64"
	helperDigest, runtimeDigest := strings.Repeat("a", 64), strings.Repeat("b", 64)
	manifest := `{"version":"8.4.2","architecture":"arm64","helper":{"sha256":"` + helperDigest + `","size":3},"runtime":{"sha256":"` + runtimeDigest + `","size":4}}`
	for _, tc := range []struct {
		name, input, runtime string
		ready, invalid       bool
	}{
		{name: "legacy directory"},
		{name: "staged", input: manifest, runtime: "data", ready: true},
		{name: "missing runtime", input: manifest, invalid: true},
		{name: "incorrect size", input: manifest, runtime: "short", invalid: true},
		{name: "invalid version", input: strings.Replace(manifest, "8.4.2", "../8.4.2", 1), runtime: "data", invalid: true},
		{name: "trailing JSON", input: manifest + `{}`, runtime: "data", invalid: true},
		{name: "unknown fields", input: `{ "unexpected": true,` + manifest[1:], runtime: "data", invalid: true},
		{name: "oversized", input: manifest + strings.Repeat(" ", maxProbeSetupProfileBytes), runtime: "data", invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			put := func(name, content string) {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			put(helperName, "abc")
			if tc.runtime != "" {
				put(runtimeName, tc.runtime)
			}
			if tc.input != "" {
				put(probeSetupProfileFile, tc.input)
			}
			p, err := LoadProbeSetupProfile(dir)
			if (err != nil) != tc.invalid || (p != nil) != tc.ready {
				t.Fatalf("profile present=%t, err=%v; ready=%t invalid=%t", p != nil, err, tc.ready, tc.invalid)
			}
			if p != nil && (p.Helper.SHA256 != helperDigest || p.Runtime.SHA256 != runtimeDigest ||
				p.Helper.Version != "8.4.2" || p.Runtime.Architecture != "arm64" || p.Helper.Size != 3 || p.Runtime.Size != 4) {
				t.Fatalf("did not return the staged pins: %+v", p)
			}
		})
	}
}
