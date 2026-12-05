package services

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

type inspectionFixture struct {
	probe, op string
	intent    domain.ProbeBinaryStageIntent
	helper    domain.ProbeBinaryPin
	report    domain.ProbeSystemdFiles
	err       error
}

func (f *inspectionFixture) FindProbeInstall(_ context.Context, id string) (string, error) {
	if id != f.probe {
		return "", ports.ErrNotFound
	}
	return f.op, nil
}
func (f *inspectionFixture) CheckSystemdFiles(_ context.Context, i domain.ProbeBinaryStageIntent, p domain.ProbeBinaryPin, _ []byte) (domain.ProbeSystemdFiles, error) {
	f.intent, f.helper = i, p
	return f.report, f.err
}

func TestManagedSystemdCheckBindsStoredAttempt(t *testing.T) {
	id := installJournalIdentity(domain.ProbeInstallSystemd, installJournalOpID)
	op := installJournalQueued(id, installJournalOwner)
	installJournalApplyPrefix(op, "unit_file")
	op.State, op.UpdatedAt = domain.ProbeInstallRunning, op.CreatedAt.Add(time.Minute)
	f := &inspectionFixture{probe: installJournalOpIDTwo, op: id.OperationID, report: domain.ProbeSystemdFiles{Helper: "mismatch", Runtime: "verified", Marker: "verified", Unit: "missing"}}
	profile := domain.ProbeSetupProfile{Helper: id.Binary, Runtime: id.Binary}
	profile.Helper.Version, profile.Runtime.Version = "1.3.0", "1.3.0"
	source := &actOpInstalls{op: op}
	s, err := NewProbeSystemdInspectionService(source, f, f, profile, 1)
	if err != nil {
		t.Fatal(err)
	}
	input := []byte(t.Name())
	for _, route := range [][2]string{{id.OperationID, ""}, {"", f.probe}} {
		r, err := s.Check(t.Context(), route[0], route[1], input)
		if err != nil || r.Files != f.report || r.InstallVersion != id.Binary.Version || r.StagedVersion != profile.Runtime.Version || f.helper != profile.Helper ||
			f.intent != (domain.ProbeBinaryStageIntent{Identity: id, OwnerID: op.OwnerID, AttemptID: op.Resources[1].AttemptID}) {
			t.Fatalf("wrong observation: %v %+v", err, r)
		}
	}
	f.err = errors.New("untrusted remote reply")
	if r, err := s.Check(t.Context(), id.OperationID, "", input); err != domain.ErrProbeBinaryStageInspection || r != (ProbeSystemdCheckResult{}) {
		t.Fatal("unreachable host returned file facts or remote text")
	}
	f.intent = domain.ProbeBinaryStageIntent{}
	source.op = installJournalQueued(installJournalIdentity(domain.ProbeInstallDocker, id.OperationID), installJournalOwner)
	if _, err := s.Check(t.Context(), id.OperationID, "", input); !errors.Is(err, ports.ErrConflict) || f.intent.Valid() {
		t.Fatal("Docker inspection dispatched")
	}
	if _, err := s.Check(t.Context(), "", installJournalOwnerTwo, input); !errors.Is(err, ports.ErrNotFound) || f.intent.Valid() {
		t.Fatal("unmanaged probe selected a host")
	}
}
