package provisioning

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

func TestSystemdCheckSSH(t *testing.T) {
	for _, tc := range []struct {
		name, reply string
		exit        *uint32
		success     bool
	}{
		{"checked", "PHXCHK1 verified missing mismatch verified\n", nil, true},
		{"older helper refused", "", sendTExit(), false},
		{"malformed reply", "PHXCHK1 ok missing mismatch verified\n", nil, false},
		{"truncated reply", "PHXCHK1 verified missing mismatch verified", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := serveStageSend(t, sendTConfig{stdout: func(*sendTFixture) string { return tc.reply }, exit: tc.exit})
			i := stageHeaderFixture(t, false, "amd64")
			i.Identity.Host.Address = f.address
			i.Identity.Host.User = "root"
			i.Identity.HostKeyFingerprint = f.hostFP()
			i.Identity.ClientKeyFingerprint = f.clientFP()
			pin := i.Identity.Binary
			checker := SSHSystemdFileInspector{Policy: f.policy()}
			got, err := checker.CheckSystemdFiles(t.Context(), i, pin, f.clientKey)
			if tc.success {
				if err != nil || got != (domain.ProbeSystemdFiles{Helper: "verified", Runtime: "missing", Marker: "mismatch", Unit: "verified"}) {
					t.Fatalf("bad check: %v %+v", err, got)
				}
			} else if !errors.Is(err, domain.ErrProbeBinaryStageInspection) || got != (domain.ProbeSystemdFiles{}) {
				t.Fatalf("ambiguous response produced facts: %v %+v", err, got)
			}
			if !slices.Equal(f.execCommands(), []string{SSHProbeCheckFilesCommand}) {
				t.Fatal("unexpected remote command")
			}
			b := f.stdinBytes()
			intent, size, sum, err := DecodeSystemdCheckFrame(b)
			if err != nil || intent != i || size != pin.Size || sum != pin.SHA256 || bytes.Contains(b, f.clientKey) {
				t.Fatal("unexpected frame")
			}
			for _, bad := range [][]byte{b[:len(b)-1], append(bytes.Clone(b), 0)} {
				if _, _, _, err := DecodeSystemdCheckFrame(bad); err == nil {
					t.Fatal("noncanonical frame accepted")
				}
			}
			wrong, _ := deploymentKey(t)
			if _, err := checker.CheckSystemdFiles(t.Context(), i, pin, wrong); !errors.Is(err, domain.ErrProbeSSHInput) || len(f.execCommands()) != 1 {
				t.Fatal("another deployment key was accepted")
			}
		})
	}
}
