package scheduler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/checker"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// edgeMessageStore keeps the last committed observation.
type edgeMessageStore struct {
	ports.EdgeCheckRepository
	last domain.RegionalObservation
}

func (s *edgeMessageStore) ReadIdentity(context.Context) (domain.EdgeIdentity, error) {
	return domain.EdgeIdentity{HubID: "hub", ProbeID: "probe", StreamID: "stream", ConfigRevision: 1}, nil
}

func (s *edgeMessageStore) AcceptConnectionGeneration(context.Context, string, int64) error {
	return errors.New("unexpected session mutation")
}

func (s *edgeMessageStore) ReadEdgeEvidence(context.Context, int64, int64) (domain.EdgeMonitorEvidence, error) {
	return domain.EdgeMonitorEvidence{}, nil
}

func (s *edgeMessageStore) CommitEdgeCheck(_ context.Context, r domain.EdgeCheckRecord) (domain.RegionalObservation, error) {
	s.last = r.Observation
	return r.Observation, nil
}

func recordEdgeMessage(t *testing.T, check ports.Checker, monitor *domain.Monitor) string {
	t.Helper()
	monitor.ID, monitor.Type, monitor.Active, monitor.Interval, monitor.Timeout = 7, "http", true, 60, 5
	store := &edgeMessageStore{}
	s := NewEdgeScheduler(nil, services.NewEdgeRecordingService(store, store, nil), func(string) (ports.Checker, bool) { return check, true }, nil)
	config := &domain.EdgeResolvedConfig{Metadata: domain.ProbeConfigMetadata{
		ProbeConfigTarget: domain.ProbeConfigTarget{HubID: "hub", ProbeID: "probe"}, Revision: 1,
	}}
	if done := s.execute(t.Context(), config, domain.EdgeResolvedAssignment{Monitor: monitor, Generation: 1}); done.err != nil {
		t.Fatal(done.err)
	}
	return store.last.Message
}

// A remote probe stores why a check failed, but never the checker's own text
// (GitHub #379, #88).
func TestEdgeSchedulerStoresFailureReason(t *testing.T) {
	const raw = "https://user:pass@example.com?token=secret body"
	for _, tc := range []struct {
		name       string
		result     ports.CheckResult
		err        error
		upsideDown bool
		want       string
	}{
		{"up", ports.CheckResult{Status: domain.StatusUp, Message: raw}, nil, false, "http check UP"},
		{"known reason", ports.CheckResult{Status: domain.StatusDown, Message: raw, Failure: domain.CheckFailure{Class: domain.FailureHTTPStatus, HTTPStatus: 303, CrossHost: true}}, nil, false, "http check DOWN: unexpected HTTP status 303, redirected to a different host"},
		{"unknown reason", ports.CheckResult{Status: domain.StatusDown, Message: raw}, nil, false, "http check DOWN"},
		{"unlisted class", ports.CheckResult{Status: domain.StatusDown, Failure: domain.CheckFailure{Class: raw}}, nil, false, "http check DOWN"},
		{"checker error", ports.CheckResult{}, errors.New(raw), false, "http check DOWN"},
		{"expected failure", ports.CheckResult{Status: domain.StatusDown, Failure: domain.CheckFailure{Class: domain.FailureConnect}}, nil, true, "http check UP"},
		{"unexpected success", ports.CheckResult{Status: domain.StatusUp}, nil, true, "http check DOWN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := recordEdgeMessage(t, &mockChecker{result: tc.result, err: tc.err}, &domain.Monitor{UpsideDown: tc.upsideDown})
			if got != tc.want {
				t.Fatalf("stored %q, want %q", got, tc.want)
			}
		})
	}
}

// The real HTTP checker behind a probe: nothing from the request, the redirect
// or the response body may be stored.
func TestEdgeSchedulerHTTPFailureLeaksNothing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "https://loc-user:loc-pass@block.example/deny?token=loc-secret")
		w.WriteHeader(http.StatusSeeOther)
		_, _ = w.Write([]byte("body-secret"))
	}))
	defer srv.Close()
	got := recordEdgeMessage(t, checker.HTTPChecker{}, &domain.Monitor{Config: map[string]any{
		"url": strings.Replace(srv.URL, "http://", "http://url-user:url-pass@", 1) + "/?key=url-secret", "follow_redirects": false,
		"auth_method": "bearer", "auth_bearer_token": "bearer-secret", "save_body_on_error": true,
	}})
	if want := "http check DOWN: unexpected HTTP status 303, redirected to a different host"; got != want {
		t.Fatalf("stored %q, want %q", got, want)
	}
}
