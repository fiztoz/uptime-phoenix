package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

const (
	upgradeHTTPProbeID   = "b2f1d0c4-4f6e-4c86-9d33-8a3f4f2a1c07"
	upgradeHTTPUpgradeID = "e5a1f3b7-9c22-4c5e-8f11-2d4b6c8a0e13"
	// upgradeTransientMarker is dummy material standing in for the deployment
	// private key; it must never appear in a response.
	upgradeTransientMarker = "test-upgrade-transient-marker"
)

type upgradeFake struct {
	mu       sync.Mutex
	receipt  *domain.ProbeUpgradeOperation
	err      error
	submits  []upgradeSubmitCall
	observed []string
}

type upgradeSubmitCall struct {
	probeID, upgradeID, targetVersion string
	material                          []byte
	actor                             int64
}

func (f *upgradeFake) Submit(_ context.Context, probeID, upgradeID, targetVersion string, key []byte, actor int64) (*domain.ProbeUpgradeOperation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.submits = append(f.submits, upgradeSubmitCall{probeID: probeID, upgradeID: upgradeID, targetVersion: targetVersion, material: append([]byte(nil), key...), actor: actor})
	return f.receipt, f.err
}

func (f *upgradeFake) Observe(_ context.Context, probeID, upgradeID string) (*domain.ProbeUpgradeOperation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.observed = append(f.observed, probeID+"/"+upgradeID)
	return f.receipt, f.err
}

func (f *upgradeFake) submitCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.submits)
}

func (f *upgradeFake) observeCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.observed)
}

// upgradeHTTPReceipt builds a receipt with the given journal state. Only the
// identity and the two pinned versions are needed to render a view.
func upgradeHTTPReceipt(state string) *domain.ProbeUpgradeOperation {
	return &domain.ProbeUpgradeOperation{
		Intent: domain.ProbeUpgradeIntent{
			UpgradeID: upgradeHTTPUpgradeID,
			ProbeID:   upgradeHTTPProbeID,
			Previous:  domain.ProbeBinaryPin{Version: "0.9.2"},
			Target:    domain.ProbeBinaryPin{Version: "1.0.0"},
		},
		State: state,
	}
}

func upgradeHTTPBody(members map[string]any) string {
	raw, err := json.Marshal(members)
	if err != nil {
		return ""
	}
	return string(raw)
}

func upgradeHTTPMembers() map[string]any {
	return map[string]any{
		probeUpgradeFieldUpgradeID:  upgradeHTTPUpgradeID,
		probeUpgradeFieldPrivateKey: upgradeTransientMarker,
		probeUpgradeFieldTarget:     "1.0.0",
	}
}

// probeUpgradeServeAs invokes one handler with the given authenticated actor
// (0 means no actor in context), mirroring the router's param wiring without
// claiming middleware coverage. It also asserts the universal response
// invariants: no-store caching and no transient material in any response body.
func probeUpgradeServeAs(t *testing.T, actor int64, method, probeID, upgradeID, body string, call func(echo.Context) error) *httptest.ResponseRecorder {
	t.Helper()
	e := echo.New()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, "/", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	c := e.NewContext(req, rec)
	names, values := []string{}, []string{}
	if probeID != "" {
		names = append(names, "probe_id")
		values = append(values, probeID)
	}
	if upgradeID != "" {
		names = append(names, "upgrade_id")
		values = append(values, upgradeID)
	}
	if len(names) > 0 {
		c.SetParamNames(names...)
		c.SetParamValues(values...)
	}
	if actor != 0 {
		c.Set(ContextUserIDKey, actor)
	}
	if err := call(c); err != nil {
		e.HTTPErrorHandler(err, c)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store (status %d)", got, rec.Code)
	}
	if response := rec.Body.String(); strings.Contains(response, upgradeTransientMarker) {
		t.Fatalf("response leaks transient material: %s", response)
	}
	return rec
}

func upgradeViewKeys(t *testing.T, rec *httptest.ResponseRecorder) map[string]json.RawMessage {
	t.Helper()
	var view map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatalf("response is not a JSON object: %s", rec.Body.String())
	}
	return view
}

func TestProbeUpgradeHTTPSubmitStates(t *testing.T) {
	for _, tc := range []struct {
		state  string
		status int
	}{
		{"queued", http.StatusAccepted},
		{"issued", http.StatusAccepted},
		{"confirming", http.StatusAccepted},
		{"verified", http.StatusOK},
		{"not_started", http.StatusOK},
		{"rolled_back", http.StatusOK},
		{"unknown", http.StatusOK},
	} {
		t.Run(tc.state, func(t *testing.T) {
			fake := &upgradeFake{receipt: upgradeHTTPReceipt(tc.state)}
			h := NewProbeUpgradeHandlers(fake)
			rec := probeUpgradeServeAs(t, 7, http.MethodPost, upgradeHTTPProbeID, "", upgradeHTTPBody(upgradeHTTPMembers()), h.Submit)
			if rec.Code != tc.status {
				t.Fatalf("status %d, want %d: %s", rec.Code, tc.status, rec.Body.String())
			}
			if fake.submitCalls() != 1 || fake.observeCalls() != 0 {
				t.Fatalf("calls submit=%d observe=%d", fake.submitCalls(), fake.observeCalls())
			}
			call := fake.submits[0]
			if call.probeID != upgradeHTTPProbeID || call.upgradeID != upgradeHTTPUpgradeID ||
				call.targetVersion != "1.0.0" || call.actor != 7 || string(call.material) != upgradeTransientMarker {
				t.Fatalf("submission %+v", call)
			}
			view := upgradeViewKeys(t, rec)
			keys := make([]string, 0, len(view))
			for key := range view {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			if strings.Join(keys, ",") != "previous_version,probe_id,status,target_version,upgrade_id" {
				t.Fatalf("view keys %v", keys)
			}
			if string(view["status"]) != `"`+tc.state+`"` ||
				string(view["upgrade_id"]) != `"`+upgradeHTTPUpgradeID+`"` ||
				string(view["probe_id"]) != `"`+upgradeHTTPProbeID+`"` ||
				string(view["previous_version"]) != `"0.9.2"` ||
				string(view["target_version"]) != `"1.0.0"` {
				t.Fatalf("view %s", rec.Body.String())
			}
		})
	}
}

// upgradeHTTPInvalidBodies builds the refused bodies from maps, so no
// duplicate member or truncated document has to be spelled out by hand.
func upgradeHTTPInvalidBodies(valid string) map[string]string {
	member := func(name string) string { return `"` + name + `":` }
	missing := upgradeHTTPMembers()
	delete(missing, probeUpgradeFieldPrivateKey)
	badID := upgradeHTTPMembers()
	badID[probeUpgradeFieldUpgradeID] = "not-an-id"
	shortTarget := upgradeHTTPMembers()
	shortTarget[probeUpgradeFieldTarget] = "1.0"
	leadingZero := upgradeHTTPMembers()
	leadingZero[probeUpgradeFieldTarget] = "01.0.0"
	nullValue := upgradeHTTPMembers()
	nullValue[probeUpgradeFieldTarget] = nil
	numberTarget := upgradeHTTPMembers()
	numberTarget[probeUpgradeFieldTarget] = 1
	extra := upgradeHTTPMembers()
	extra["unexpected_member"] = upgradeTransientMarker
	return map[string]string{
		"missing key":         upgradeHTTPBody(missing),
		"bad upgrade id":      upgradeHTTPBody(badID),
		"short target":        upgradeHTTPBody(shortTarget),
		"leading zero target": upgradeHTTPBody(leadingZero),
		"null value":          upgradeHTTPBody(nullValue),
		"numeric target":      upgradeHTTPBody(numberTarget),
		"extra member":        upgradeHTTPBody(extra),
		"duplicate member":    strings.Replace(valid, member(probeUpgradeFieldPrivateKey), member(probeUpgradeFieldPrivateKey)+`"first",`+member(probeUpgradeFieldPrivateKey), 1),
		"case variant":        strings.Replace(valid, member(probeUpgradeFieldUpgradeID), member(strings.ToUpper(probeUpgradeFieldUpgradeID)), 1),
		"array":               `[]`,
		"null document":       `null`,
		"empty body":          ``,
		"truncated":           valid[:len(valid)-1],
		"trailing object":     valid + ` {}`,
		"trailing garbage":    valid + `x`,
		"oversized":           valid + strings.Repeat(" ", probeUpgradeMaxBodyBytes),
	}
}

func TestProbeUpgradeHTTPSubmitRefusesBadBodies(t *testing.T) {
	valid := upgradeHTTPBody(upgradeHTTPMembers())
	bodies := upgradeHTTPInvalidBodies(valid)
	names := make([]string, 0, len(bodies))
	for name := range bodies {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			want := http.StatusBadRequest
			if name == "oversized" {
				want = http.StatusRequestEntityTooLarge
			}
			fake := &upgradeFake{receipt: upgradeHTTPReceipt("queued")}
			h := NewProbeUpgradeHandlers(fake)
			rec := probeUpgradeServeAs(t, 7, http.MethodPost, upgradeHTTPProbeID, "", bodies[name], h.Submit)
			if rec.Code != want {
				t.Fatalf("status %d, want %d: %s", rec.Code, want, rec.Body.String())
			}
			wantCode := `"invalid_upgrade"`
			if name == "oversized" {
				wantCode = `"upgrade_too_large"`
			}
			if code := upgradeViewKeys(t, rec)["code"]; string(code) != wantCode {
				t.Fatalf("code %s, want %s", code, wantCode)
			}
			if fake.submitCalls() != 0 {
				t.Fatal("invalid submission reached the service")
			}
		})
	}
}

func TestProbeUpgradeHTTPSubmitRefusesBadProbeID(t *testing.T) {
	for _, probeID := range []string{"", "not-an-id", domain.LocalProbeID} {
		t.Run(probeID, func(t *testing.T) {
			fake := &upgradeFake{receipt: upgradeHTTPReceipt("queued")}
			h := NewProbeUpgradeHandlers(fake)
			rec := probeUpgradeServeAs(t, 7, http.MethodPost, probeID, "", upgradeHTTPBody(upgradeHTTPMembers()), h.Submit)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
			}
			if fake.submitCalls() != 0 {
				t.Fatal("invalid probe id reached the service")
			}
		})
	}
}

func TestProbeUpgradeHTTPObserveNeverDispatches(t *testing.T) {
	for _, tc := range []struct {
		state  string
		status int
	}{
		{"queued", http.StatusOK},
		{"confirming", http.StatusOK},
		{"verified", http.StatusOK},
		{"rolled_back", http.StatusOK},
		{"unknown", http.StatusOK},
	} {
		t.Run(tc.state, func(t *testing.T) {
			fake := &upgradeFake{receipt: upgradeHTTPReceipt(tc.state)}
			h := NewProbeUpgradeHandlers(fake)
			for range 3 {
				rec := probeUpgradeServeAs(t, 7, http.MethodGet, upgradeHTTPProbeID, upgradeHTTPUpgradeID, "", h.Observe)
				if rec.Code != tc.status {
					t.Fatalf("status %d, want %d: %s", rec.Code, tc.status, rec.Body.String())
				}
				if string(upgradeViewKeys(t, rec)["status"]) != `"`+tc.state+`"` {
					t.Fatalf("view %s", rec.Body.String())
				}
			}
			if fake.observeCalls() != 3 || fake.submitCalls() != 0 {
				t.Fatalf("calls submit=%d observe=%d", fake.submitCalls(), fake.observeCalls())
			}
		})
	}
}

func TestProbeUpgradeHTTPObserveRefusesBadIDs(t *testing.T) {
	for _, tc := range []struct{ probeID, upgradeID, code string }{
		{"", upgradeHTTPUpgradeID, "invalid_probe_id"},
		{"bad", upgradeHTTPUpgradeID, "invalid_probe_id"},
		{domain.LocalProbeID, upgradeHTTPUpgradeID, "invalid_probe_id"},
		{upgradeHTTPProbeID, "", "invalid_upgrade_id"},
		{upgradeHTTPProbeID, "bad", "invalid_upgrade_id"},
	} {
		t.Run(tc.probeID+"/"+tc.upgradeID, func(t *testing.T) {
			fake := &upgradeFake{receipt: upgradeHTTPReceipt("queued")}
			h := NewProbeUpgradeHandlers(fake)
			rec := probeUpgradeServeAs(t, 7, http.MethodGet, tc.probeID, tc.upgradeID, "", h.Observe)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
			}
			if code := upgradeViewKeys(t, rec)["code"]; string(code) != `"`+tc.code+`"` {
				t.Fatalf("code %s, want %s", code, tc.code)
			}
			if fake.observeCalls() != 0 {
				t.Fatal("invalid ids reached the service")
			}
		})
	}
}

// A receipt for another probe, another upgrade or with an unparsable or
// unallowlisted state must never be rendered as this operation.
func TestProbeUpgradeHTTPRefusesForeignReceipts(t *testing.T) {
	otherProbe := upgradeHTTPReceipt("verified")
	otherProbe.Intent.ProbeID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	otherUpgrade := upgradeHTTPReceipt("verified")
	otherUpgrade.Intent.UpgradeID = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	emptyVersions := upgradeHTTPReceipt("verified")
	emptyVersions.Intent.Target.Version = ""
	sameVersion := upgradeHTTPReceipt("verified")
	sameVersion.Intent.Target.Version = sameVersion.Intent.Previous.Version
	badState := upgradeHTTPReceipt("applied")
	for _, tc := range []struct {
		name    string
		receipt *domain.ProbeUpgradeOperation
	}{
		{"nil receipt", nil},
		{"other probe", otherProbe},
		{"other upgrade", otherUpgrade},
		{"empty target", emptyVersions},
		{"same version", sameVersion},
		{"unknown state", badState},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &upgradeFake{receipt: tc.receipt}
			h := NewProbeUpgradeHandlers(fake)
			observed := probeUpgradeServeAs(t, 7, http.MethodGet, upgradeHTTPProbeID, upgradeHTTPUpgradeID, "", h.Observe)
			if observed.Code != http.StatusServiceUnavailable {
				t.Fatalf("observe status %d: %s", observed.Code, observed.Body.String())
			}
			if code := upgradeViewKeys(t, observed)["code"]; string(code) != `"upgrade_unavailable"` {
				t.Fatalf("observe code %s", code)
			}
			submitted := probeUpgradeServeAs(t, 7, http.MethodPost, upgradeHTTPProbeID, "", upgradeHTTPBody(upgradeHTTPMembers()), h.Submit)
			if submitted.Code != http.StatusServiceUnavailable {
				t.Fatalf("submit status %d: %s", submitted.Code, submitted.Body.String())
			}
		})
	}
}

// The staged profile is the authority. A receipt whose pinned target differs
// from the requested target version is a server fault, never a success.
func TestProbeUpgradeHTTPRefusesTargetMismatch(t *testing.T) {
	fake := &upgradeFake{receipt: upgradeHTTPReceipt("verified")}
	fake.receipt.Intent.Target.Version = "1.0.1"
	h := NewProbeUpgradeHandlers(fake)
	rec := probeUpgradeServeAs(t, 7, http.MethodPost, upgradeHTTPProbeID, "", upgradeHTTPBody(upgradeHTTPMembers()), h.Submit)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if fake.submitCalls() != 1 {
		t.Fatal("submission not attempted")
	}
}

func TestProbeUpgradeHTTPGates(t *testing.T) {
	h := NewProbeUpgradeHandlers(&upgradeFake{receipt: upgradeHTTPReceipt("queued")})
	rec := probeUpgradeServeAs(t, 0, http.MethodPost, upgradeHTTPProbeID, "", upgradeHTTPBody(upgradeHTTPMembers()), h.Submit)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status %d: %s", rec.Code, rec.Body.String())
	}
	var nilPointer *upgradeFake
	for _, svc := range []probeUpgradeRunner{nil, nilPointer} {
		disabled := NewProbeUpgradeHandlers(svc)
		for _, call := range []struct {
			name string
			fn   func(echo.Context) error
			path string
			id   string
		}{
			{"submit", disabled.Submit, upgradeHTTPProbeID, ""},
			{"observe", disabled.Observe, upgradeHTTPProbeID, upgradeHTTPUpgradeID},
		} {
			rec := probeUpgradeServeAs(t, 7, http.MethodGet, call.path, call.id, "", call.fn)
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("%s status %d: %s", call.name, rec.Code, rec.Body.String())
			}
			if code := upgradeViewKeys(t, rec)["code"]; string(code) != `"upgrade_unavailable"` {
				t.Fatalf("%s code %s", call.name, code)
			}
		}
	}
}

func TestProbeUpgradeHTTPMapsServiceErrors(t *testing.T) {
	leaky := errors.New("storage failure " + upgradeTransientMarker)
	for _, tc := range []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"validation", domain.ErrValidation, http.StatusBadRequest, "invalid_upgrade"},
		{"ssh input", domain.ErrProbeSSHInput, http.StatusBadRequest, "invalid_upgrade"},
		{"not found", ports.ErrNotFound, http.StatusNotFound, "upgrade_not_found"},
		{"domain not found", domain.ErrNotFound, http.StatusNotFound, "upgrade_not_found"},
		{"conflict", ports.ErrConflict, http.StatusConflict, "upgrade_conflict"},
		{"domain conflict", domain.ErrConflict, http.StatusConflict, "upgrade_conflict"},
		{"busy", domain.ErrProbeInstallBusy, http.StatusServiceUnavailable, "upgrades_busy"},
		{"closed", domain.ErrProbeInstallClosed, http.StatusServiceUnavailable, "upgrades_closed"},
		{"internal", domain.ErrInternal, http.StatusServiceUnavailable, "upgrade_unavailable"},
		{"unknown", leaky, http.StatusServiceUnavailable, "upgrade_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := NewProbeUpgradeHandlers(&upgradeFake{err: tc.err})
			rec := probeUpgradeServeAs(t, 7, http.MethodPost, upgradeHTTPProbeID, "", upgradeHTTPBody(upgradeHTTPMembers()), h.Submit)
			if rec.Code != tc.status {
				t.Fatalf("status %d, want %d: %s", rec.Code, tc.status, rec.Body.String())
			}
			view := upgradeViewKeys(t, rec)
			if string(view["code"]) != `"`+tc.code+`"` {
				t.Fatalf("code %s, want %s", view["code"], tc.code)
			}
			if tc.code == "upgrades_busy" && rec.Header().Get(echo.HeaderRetryAfter) != probeUpgradeRetryAfterSeconds {
				t.Fatalf("retry-after %q", rec.Header().Get(echo.HeaderRetryAfter))
			}
			if strings.Contains(rec.Body.String(), "storage failure") {
				t.Fatalf("response leaks the error chain: %s", rec.Body.String())
			}
		})
	}
}
