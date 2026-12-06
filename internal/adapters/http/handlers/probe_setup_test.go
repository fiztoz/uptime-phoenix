package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

func TestProbeSetupProfileDockerView(t *testing.T) {
	pin := domain.ProbeImagePin{Repository: "example.invalid/phoenix/probe", Version: "1.2.3", Architecture: "arm64", IndexSHA256: strings.Repeat("d", 64), IndexSize: 73}
	rec := httptest.NewRecorder()
	ctx := echo.New().NewContext(httptest.NewRequest(http.MethodGet, "/api/probe-setup/profile", nil), rec)
	p := domain.ProbeBinaryPin{Version: pin.Version, Architecture: pin.Architecture, SHA256: strings.Repeat("a", 64), Size: 15}
	if err := NewProbeSetupHandlers(&domain.ProbeSetupProfile{Helper: p, Runtime: p, Image: &pin}).Profile(ctx); err != nil {
		t.Fatal(err)
	}
	var body map[string]map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"repository": pin.Repository, "version": pin.Version, "architecture": pin.Architecture, "index_sha256": pin.IndexSHA256, "index_size": float64(pin.IndexSize)}
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" || len(body) != 3 || !reflect.DeepEqual(body["image"], want) {
		t.Fatal("incorrect Docker setup profile response")
	}
}
