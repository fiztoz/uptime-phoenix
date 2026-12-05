package services

import (
	"context"
	"errors"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// ProbeSystemdInspectionService performs one operator-requested, read-only
// check. It does not hold keys, reserve grants or redispatch a host action.
type ProbeSystemdInspectionService struct {
	installs probeActivationInstalls
	locator  ports.ProbeManagedInstallLocator
	files    ports.ProbeSystemdFileInspector
	profile  domain.ProbeSetupProfile
	slots    chan struct{}
	history  probeUpgradeHistory
}

type probeUpgradeHistory interface {
	EffectiveRuntimePin(context.Context, domain.ProbeBinaryStageIntent) (domain.ProbeBinaryPin, error)
}

// SetUpgradeHistory binds verified upgrade history at composition time.
func (s *ProbeSystemdInspectionService) SetUpgradeHistory(history probeUpgradeHistory) {
	s.history = history
}

type revisionFileInspector interface {
	CheckSystemdRevision(context.Context, domain.ProbeBinaryStageIntent, domain.ProbeBinaryPin, domain.ProbeBinaryPin, []byte) (domain.ProbeSystemdFiles, error)
}

// ProbeSystemdCheckResult keeps historical intent separate from live observations.
type ProbeSystemdCheckResult struct {
	OperationID, InstallVersion, StagedVersion, Architecture, StagedArchitecture string
	Files                                                                        domain.ProbeSystemdFiles
}

// NewProbeSystemdInspectionService binds a bounded checker to the trusted
// hub profile; HTTP callers never select an artifact, path, host or command.
func NewProbeSystemdInspectionService(installs probeActivationInstalls, locator ports.ProbeManagedInstallLocator, files ports.ProbeSystemdFileInspector, profile domain.ProbeSetupProfile, capacity int) (*ProbeSystemdInspectionService, error) {
	if binaryStageAuthorizationNil(installs) || binaryStageAuthorizationNil(locator) || binaryStageAuthorizationNil(files) || !profile.Helper.Valid() || !profile.Runtime.Valid() || profile.Helper.Architecture != profile.Runtime.Architecture || capacity < 1 || capacity > 4 {
		return nil, domain.ErrValidation
	}
	return &ProbeSystemdInspectionService{installs: installs, locator: locator, files: files, profile: profile, slots: make(chan struct{}, capacity)}, nil
}

// Check observes either a named install receipt or the unique managed install
// for a probe. A lookup failure is never translated into a missing remote file.
func (s *ProbeSystemdInspectionService) Check(ctx context.Context, operationID, probeID string, key []byte) (ProbeSystemdCheckResult, error) {
	var zero ProbeSystemdCheckResult
	if s == nil || ctx == nil || (operationID == "") == (probeID == "") || len(key) == 0 || len(key) > domain.MaxProbeInstallPrivateKeySize ||
		(operationID != "" && !domain.ValidProbeOperationID(operationID)) || (probeID != "" && (!domain.ValidHubID(probeID) || probeID == domain.LocalProbeID)) {
		return zero, domain.ErrValidation
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		return zero, domain.ErrProbeInstallBusy
	}
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	if probeID != "" {
		var err error
		operationID, err = s.locator.FindProbeInstall(ctx, probeID)
		if err != nil {
			return zero, err
		}
		if !domain.ValidProbeOperationID(operationID) {
			return zero, domain.ErrInternal
		}
	}
	op, err := s.installs.Observe(ctx, operationID)
	if err != nil {
		return zero, err
	}
	if op == nil || !op.Valid() || op.Identity.OperationID != operationID {
		return zero, domain.ErrInternal
	}
	if op.Identity.Mode != domain.ProbeInstallSystemd {
		return zero, ports.ErrConflict
	}
	for _, res := range op.Resources {
		if res.Spec.Kind != "artifact_directory" || !domain.ValidProbeOperationID(res.AttemptID) {
			continue
		}
		intent := domain.ProbeBinaryStageIntent{Identity: op.Identity, OwnerID: op.OwnerID, AttemptID: res.AttemptID}
		pin := intent.Identity.Binary
		if s.history != nil {
			pin, err = s.history.EffectiveRuntimePin(ctx, intent)
			if err != nil {
				return zero, err
			}
		}
		var report domain.ProbeSystemdFiles
		if pin == intent.Identity.Binary {
			report, err = s.files.CheckSystemdFiles(ctx, intent, s.profile.Helper, key)
		} else {
			r, ok := s.files.(revisionFileInspector)
			if !ok || !pin.Valid() || pin.Architecture != intent.Identity.Binary.Architecture {
				return zero, domain.ErrInternal
			}
			report, err = r.CheckSystemdRevision(ctx, intent, s.profile.Helper, pin, key)
		}
		if err != nil {
			if errors.Is(err, domain.ErrProbeSSHInput) {
				return zero, domain.ErrProbeSSHInput
			}
			return zero, domain.ErrProbeBinaryStageInspection
		}
		if ctx.Err() != nil || !report.Valid() {
			return zero, domain.ErrProbeBinaryStageInspection
		}
		return ProbeSystemdCheckResult{OperationID: operationID, InstallVersion: pin.Version, StagedVersion: s.profile.Runtime.Version, Architecture: op.Identity.Binary.Architecture, StagedArchitecture: s.profile.Runtime.Architecture, Files: report}, nil
	}
	return zero, ports.ErrConflict
}
