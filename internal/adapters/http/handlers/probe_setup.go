package handlers

import (
	"net/http"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

type probeSetupArtifactView struct {
	Version      string `json:"version"`
	Architecture string `json:"architecture"`
	SHA256       string `json:"sha256"`
	Size         int64  `json:"size"`
}

type probeSetupImageView struct {
	Repository   string `json:"repository"`
	Version      string `json:"version"`
	Architecture string `json:"architecture"`
	IndexSHA256  string `json:"index_sha256"`
	IndexSize    int64  `json:"index_size"`
}

type probeSetupProfileView struct {
	Image   *probeSetupImageView   `json:"image,omitempty"`
	Helper  probeSetupArtifactView `json:"helper"`
	Runtime probeSetupArtifactView `json:"runtime"`
}

// ProbeSetupHandlers exposes a read-only setup profile to administrators.
// A nil profile means the setup wizard has no pinned artifact catalog.
type ProbeSetupHandlers struct {
	profile *domain.ProbeSetupProfile
}

// NewProbeSetupHandlers constructs the admin probe setup metadata handler.
func NewProbeSetupHandlers(profile *domain.ProbeSetupProfile) *ProbeSetupHandlers {
	return &ProbeSetupHandlers{profile: profile}
}

// Profile returns only the release pins, never filesystem paths or credentials.
func (h *ProbeSetupHandlers) Profile(c echo.Context) error {
	c.Response().Header().Set(echo.HeaderCacheControl, "no-store")
	if h.profile == nil {
		return fleetError(c, http.StatusServiceUnavailable, "probe_setup_profile_unavailable", "no probe setup profile is staged on the hub")
	}
	view := func(p domain.ProbeBinaryPin) probeSetupArtifactView {
		return probeSetupArtifactView{Version: p.Version, Architecture: p.Architecture, SHA256: p.SHA256, Size: p.Size}
	}
	out := probeSetupProfileView{Helper: view(h.profile.Helper), Runtime: view(h.profile.Runtime)}
	if p := h.profile.Image; p != nil {
		out.Image = &probeSetupImageView{Repository: p.Repository, Version: p.Version, Architecture: p.Architecture, IndexSHA256: p.IndexSHA256, IndexSize: p.IndexSize}
	}
	return c.JSON(http.StatusOK, out)
}
