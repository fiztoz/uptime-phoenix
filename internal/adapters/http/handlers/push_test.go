package handlers_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

type pushMockAssignments struct {
	generations map[int64]int64
}

func (m *pushMockAssignments) InitializeLocal(_ context.Context, _ int64) (*domain.MonitorProbeAssignments, error) {
	return nil, nil
}
func (m *pushMockAssignments) GetByMonitorID(_ context.Context, id int64) (*domain.MonitorProbeAssignments, error) {
	set := &domain.MonitorProbeAssignments{MonitorID: id}
	if generation, ok := m.generations[id]; ok {
		set.Assignments = []domain.ProbeAssignment{{MonitorID: id, ProbeID: domain.LocalProbeID, Generation: generation}}
	}
	return set, nil
}
func (m *pushMockAssignments) Replace(_ context.Context, _ int64, _ int64, _ []string, _ domain.HealthPolicy) (*domain.MonitorProbeAssignments, error) {
	return nil, nil
}
func (m *pushMockAssignments) Restore(_ context.Context, _ int64, _ int64, _ []string, _ domain.HealthPolicy, _ domain.AlertDelivery, _ []domain.ProbeAssignmentBinding) (*domain.MonitorProbeAssignments, error) {
	return nil, nil
}
func (m *pushMockAssignments) ExecutableByLocal(_ context.Context, monitorIDs []int64) (map[int64]int64, error) {
	out := make(map[int64]int64, len(monitorIDs))
	for _, id := range monitorIDs {
		if gen, ok := m.generations[id]; ok {
			out[id] = gen
		}
	}
	return out, nil
}
func (m *pushMockAssignments) ListHistory(_ context.Context, _ int64, _, _ time.Time) ([]domain.AssignmentInterval, error) {
	return nil, nil
}

// pushSettings answers like a hub that applies its settings after some requests.
type pushSettings struct {
	pending int
	err     error
}

func (s *pushSettings) ReadLocalCheck(_ context.Context, _, generation, revision int64) (*domain.LocalCheckSettings, error) {
	if s.pending > 0 {
		s.pending--
		return nil, ports.ErrSettingsNotApplied
	}
	if s.err != nil || revision != 0 {
		return nil, errors.Join(s.err, fmt.Errorf("a push was received under revision %d", revision))
	}
	return &domain.LocalCheckSettings{Revision: 8, Generation: generation}, nil
}

type pushRecorder struct{ stored []domain.Heartbeat }

func (*pushRecorder) GetState(context.Context, int64, string) (*domain.RegionalState, error) {
	return nil, ports.ErrNotFound
}

func (r *pushRecorder) CommitLocalHeartbeat(_ context.Context, commit domain.LocalHeartbeatCommit) (*domain.Heartbeat, error) {
	r.stored = append(r.stored, commit.Heartbeat)
	return &commit.Heartbeat, nil
}

type recordingHeartbeatRepo struct {
	ports.HeartbeatRepository
	lastRecorded *domain.Heartbeat
}

func (r *recordingHeartbeatRepo) Save(_ context.Context, h *domain.Heartbeat) error {
	r.lastRecorded = h
	return nil
}
func (r *recordingHeartbeatRepo) GetLatest(_ context.Context, _ int64) (*domain.Heartbeat, error) {
	return nil, ports.ErrNotFound
}
func (r *recordingHeartbeatRepo) ListByMonitor(_ context.Context, _ int64, _, _ time.Time) ([]*domain.Heartbeat, error) {
	return nil, nil
}

type pushTestBus struct{}

func (s *pushTestBus) Publish(_ context.Context, _ ports.Event) error { return nil }
func (s *pushTestBus) Subscribe(_ string) <-chan ports.Event          { return nil }
func (s *pushTestBus) Close()                                         {}

func TestPushHandler_StoresUnderTheAppliedSettings(t *testing.T) {
	for _, tc := range []struct {
		name     string
		settings pushSettings
		remote   bool // Only a remote probe has the monitor.
		want     int
	}{
		{name: "applied", want: http.StatusOK},
		{name: "a moment before a save is applied", settings: pushSettings{pending: 3}, want: http.StatusOK},
		{name: "changed at the same moment", settings: pushSettings{err: ports.ErrSettingsChanged}, want: http.StatusServiceUnavailable},
		{name: "only on a remote probe", remote: true, want: http.StatusNotFound},
		{name: "database error", settings: pushSettings{err: errors.New("disk I/O error")}, want: http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captureSlog(t)
			monitors := newFakeMonitorRepo()
			mon := pushMonitor(t, monitors)
			assignments := &pushMockAssignments{generations: map[int64]int64{mon.ID: 3}}
			if tc.remote {
				assignments.generations = nil
			}
			recorder := &pushRecorder{}
			heartbeats := services.NewHeartbeatService(&recordingHeartbeatRepo{}, &pushTestBus{})
			heartbeats.SetRegionalRecorder(assignments, recorder)
			heartbeats.SetCheckSettings(&tc.settings)
			handler := handlers.NewPushHandler(services.NewMonitorService(monitors, &pushTestBus{}), heartbeats)
			handler.SetAssignmentRepo(assignments)

			req := httptest.NewRequest(http.MethodPost, "/api/push/"+mon.PushToken, strings.NewReader(`{"status":"up","msg":"all good","ping":45}`))
			req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			rec := httptest.NewRecorder()
			c := echo.New().NewContext(req, rec)
			c.SetParamNames("token")
			c.SetParamValues(mon.PushToken)
			if err := handler.Receive(c); err != nil {
				t.Fatal(err)
			}
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d (%s)", rec.Code, tc.want, rec.Body.String())
			}
			if tc.want != http.StatusOK {
				if len(recorder.stored) != 0 {
					t.Fatalf("a refused push was stored: %+v", recorder.stored)
				}
				return
			}
			if len(recorder.stored) != 1 {
				t.Fatalf("%d results were stored; want 1", len(recorder.stored))
			}
			if hb := recorder.stored[0]; hb.ConfigRevision != 8 || hb.AssignmentGeneration != 3 || hb.Status != domain.StatusUp || hb.Ping != 45 || hb.Msg != "all good" {
				t.Fatalf("stored = %+v", hb)
			}
		})
	}
}

func TestPushHandler_RequiresHMACWhenSecretConfigured(t *testing.T) {
	token := "push-token-hmac"
	secret := "hmac-secret-value"
	msg := "all good"
	valid := pushSignature(secret, token, "UP", msg)
	tokenSigned := pushSignature(token, token, "UP", msg)

	cases := []struct {
		name   string
		header string
		value  string
		want   int
	}{
		{name: "missing signature", want: http.StatusUnauthorized},
		{name: "wrong signature", header: "X-Signature", value: "sha256=deadbeef", want: http.StatusUnauthorized},
		{name: "signed with the push token", header: "X-Signature", value: tokenSigned, want: http.StatusUnauthorized},
		{name: "valid X-Signature", header: "X-Signature", value: valid, want: http.StatusOK},
		{name: "valid X-Hub-Signature-256", header: "X-Hub-Signature-256", value: valid, want: http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mon := &domain.Monitor{
				Name: "push-hmac", Type: "push", Active: true, PushToken: token, Interval: 60,
				Config: map[string]any{"hmac_secret": secret},
			}
			hbRepo := &recordingHeartbeatRepo{}
			handler := handlers.NewPushHandler(services.NewMonitorService(newFakeMonitorRepoWith(mon), &pushTestBus{}), services.NewHeartbeatService(hbRepo, &pushTestBus{}))
			e := echo.New()
			req := httptest.NewRequest(http.MethodPost, "/api/push/"+token, strings.NewReader(`{"status":"up","msg":"all good"}`))
			req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			if tc.header != "" {
				req.Header.Set(tc.header, tc.value)
			}
			rec := httptest.NewRecorder()
			c := e.NewContext(req, rec)
			c.SetParamNames("token")
			c.SetParamValues(token)
			if err := handler.Receive(c); err != nil {
				t.Fatal(err)
			}
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d (%s)", rec.Code, tc.want, rec.Body.String())
			}
			if tc.want == http.StatusOK && (hbRepo.lastRecorded == nil || hbRepo.lastRecorded.Msg != msg) {
				t.Fatalf("recorded %+v", hbRepo.lastRecorded)
			}
			if tc.want != http.StatusOK && hbRepo.lastRecorded != nil {
				t.Fatalf("rejected push recorded %+v", hbRepo.lastRecorded)
			}
		})
	}
}

func newFakeMonitorRepoWith(mon *domain.Monitor) *fakeMonitorRepo {
	repo := newFakeMonitorRepo()
	if err := repo.Create(context.Background(), mon); err != nil {
		panic(err)
	}
	return repo
}

func pushSignature(secret, token, status, msg string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(token + "|" + status + "|" + msg))
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}
