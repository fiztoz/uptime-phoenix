//go:build linux || darwin

package provisioning

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

func TestInspectSystemdFiles(t *testing.T) {
	parent := func() *os.File {
		d, err := os.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.Close() })
		return d
	}
	bin, opt, units := parent(), parent(), parent()
	i := stageHeaderFixture(t, false, "amd64")
	i.Identity.ListenPort = 9443
	sum := func(b string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(b))) }
	helper, runtime := "helper", "probe!"
	i.Identity.Binary.Size, i.Identity.Binary.SHA256 = int64(len(runtime)), sum(runtime)
	check := func(want domain.ProbeSystemdFiles) {
		t.Helper()
		got, err := InspectSystemdFiles(t.Context(), bin, opt, units, i, int64(len(helper)), sum(helper))
		if err != nil || got != want {
			t.Fatalf("got %+v, %v; want %+v", got, err, want)
		}
	}
	check(domain.ProbeSystemdFiles{Helper: "missing", Runtime: "missing", Marker: "missing", Unit: "missing"})
	write := func(p, b string, m os.FileMode) {
		t.Helper()
		if err := os.WriteFile(p, []byte(b), m); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, m); err != nil {
			t.Fatal(err)
		}
	}
	base := filepath.Base(i.Directory())
	dir := filepath.Join(opt.Name(), base)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	artifact := filepath.Join(dir, i.Identity.Binary.ReleaseName())
	write(filepath.Join(bin.Name(), "phoenix-probe-admin"), helper, 0755)
	write(artifact, runtime, 0555)
	write(filepath.Join(dir, domain.ProbeBinaryStageMarkerName), i.Marker(), 0444)
	write(filepath.Join(units.Name(), base+".service"), domain.ProbeSystemdUnit(i.Identity), 0644)
	want := domain.ProbeSystemdFiles{Helper: "verified", Runtime: "verified", Marker: "verified", Unit: "verified"}
	check(want)
	if err := os.Remove(artifact); err != nil {
		t.Fatal(err)
	}
	want.Runtime = "mismatch"
	write(artifact, "wrong!", 0555)
	check(want)
	if err := os.Remove(artifact); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(bin.Name(), "phoenix-probe-admin"), artifact); err != nil {
		t.Fatal(err)
	}
	check(want)
	if _, err := os.Readlink(artifact); err != nil {
		t.Fatal("inspection replaced the symlink")
	}
}
