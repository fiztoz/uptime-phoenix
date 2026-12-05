package provisioning

import (
	"context"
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

// LoadProbeSetupProfile reads the staged binary pins and verifies the optional
// Docker layout before advertising it. No setup manifest means legacy/API-only.
// The installer re-verifies the selected artifacts; the profile is not authorization.
func LoadProbeSetupProfile(ctx context.Context, dir string) (*domain.ProbeSetupProfile, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("opening probe setup artifact directory: %w", err)
	}
	defer func() { _ = root.Close() }()
	var m probeSetupManifest
	found, err := readSetupManifest(root, probeSetupProfileFile, &m)
	if err != nil || !found {
		return nil, err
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
	var image struct {
		Repository  string `json:"repository"`
		IndexSHA256 string `json:"index_sha256"`
		IndexSize   int64  `json:"index_size"`
	}
	found, err = readSetupManifest(root, "setup-docker.json", &image)
	if err != nil {
		return nil, err
	}
	if found {
		ip := domain.ProbeImagePin{Repository: image.Repository, Version: m.Version, Architecture: m.Architecture, IndexSHA256: image.IndexSHA256, IndexSize: image.IndexSize}
		inputs, err := openProbeImageLayout(root, ip)
		if err != nil {
			return nil, errors.New("invalid staged Docker setup layout")
		}
		// Read only the operator-provisioned layout; never resolve a registry tag.
		// The verifier owns and closes all inputs. Install re-verifies before SSH.
		if _, err := NewProbeImageContentVerifier().VerifyImageContent(ctx, ip, inputs); err != nil {
			return nil, errors.New("staged Docker setup image does not match its pin")
		}
		p.Image = &ip
	}
	return p, nil
}

func readSetupManifest(root *os.Root, name string, dst any) (bool, error) {
	info, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxProbeSetupProfileBytes {
		return false, errors.New("invalid probe setup manifest file")
	}
	f, err := root.Open(name)
	if err != nil {
		return false, fmt.Errorf("opening probe setup manifest: %w", err)
	}
	defer func() { _ = f.Close() }()
	dec := json.NewDecoder(io.LimitReader(f, maxProbeSetupProfileBytes+1))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil || dec.Decode(new(json.RawMessage)) != io.EOF {
		return false, errors.New("invalid probe setup manifest JSON")
	}
	return true, nil
}
