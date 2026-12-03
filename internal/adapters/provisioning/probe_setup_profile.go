package provisioning

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

const probeSetupProfileFile = "setup-profile.json"
const maxProbeSetupProfileBytes = 4096

type probeSetupPins struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type probeSetupManifest struct {
	Version      string         `json:"version"`
	Architecture string         `json:"architecture"`
	Helper       probeSetupPins `json:"helper"`
	Runtime      probeSetupPins `json:"runtime"`
}

// LoadProbeSetupProfile loads the pins written after the provisioner verifies both
// artifacts. No manifest means a legacy/API-only installation. The existing SSH
// operations still verify full bytes at submission; this is not authorization.
func LoadProbeSetupProfile(dir string) (*domain.ProbeSetupProfile, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("opening probe setup artifact directory: %w", err)
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat(probeSetupProfileFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxProbeSetupProfileBytes {
		return nil, errors.New("invalid probe setup manifest file")
	}
	f, err := root.Open(probeSetupProfileFile)
	if err != nil {
		return nil, fmt.Errorf("opening probe setup manifest: %w", err)
	}
	defer func() { _ = f.Close() }()
	dec := json.NewDecoder(io.LimitReader(f, maxProbeSetupProfileBytes+1))
	dec.DisallowUnknownFields()
	var m probeSetupManifest
	if err := dec.Decode(&m); err != nil || dec.Decode(new(json.RawMessage)) != io.EOF {
		return nil, errors.New("invalid probe setup manifest JSON")
	}
	pin := func(p probeSetupPins) domain.ProbeBinaryPin {
		return domain.ProbeBinaryPin{Version: m.Version, Architecture: m.Architecture, SHA256: p.SHA256, Size: p.Size}
	}
	p := &domain.ProbeSetupProfile{Helper: pin(m.Helper), Runtime: pin(m.Runtime)}
	if !p.Helper.Valid() || !p.Runtime.Valid() {
		return nil, errors.New("invalid probe setup artifact pins")
	}
	for _, artifact := range []struct {
		name string
		size int64
	}{{domain.HelperReleaseName(p.Helper), p.Helper.Size}, {p.Runtime.ReleaseName(), p.Runtime.Size}} {
		info, err := root.Lstat(artifact.name)
		if err != nil || !info.Mode().IsRegular() || info.Size() != artifact.size {
			return nil, errors.New("probe setup manifest does not match staged artifacts")
		}
	}
	return p, nil
}
