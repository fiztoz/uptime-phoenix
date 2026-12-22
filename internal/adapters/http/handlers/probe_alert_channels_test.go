package handlers_test

import (
	"context"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

type alertChannelStoreFake struct {
	saved domain.ProbeAlertChannels
	calls int
}

func (f *alertChannelStoreFake) Get(context.Context, string) (domain.ProbeAlertChannels, error) {
	return f.saved, nil
}

func (f *alertChannelStoreFake) Replace(_ context.Context, _ string, expected int64, desired []domain.ProbeAlertChannel) (domain.ProbeAlertChannels, error) {
	f.calls++
	if expected != f.saved.Revision {
		return domain.ProbeAlertChannels{}, ports.ErrConflict
	}
	f.saved = domain.ProbeAlertChannels{Revision: expected + 1, Channels: desired}
	return f.saved, nil
}

func TestProbeAlertChannelsRequestDecoding(t *testing.T) {
	router := func(store *alertChannelStoreFake) *echo.Echo {
		e := echo.New()
		h := handlers.NewProbeAlertChannelHandlers(store, true)
		e.PUT("/list", h.Replace, func(next echo.HandlerFunc) echo.HandlerFunc {
			return func(c echo.Context) error { c.Set(handlers.ContextUserIDKey, int64(1)); return next(c) }
		})
		return e
	}

	store := &alertChannelStoreFake{}
	rec := watchdogDo(router(store), http.MethodPut, "/list", `{"expected_revision":"0","channels":[{"notification_id":3},{"notification_id":4,"include_target":false}]}`)
	if rec.Code != http.StatusOK || !reflect.DeepEqual(store.saved.Channels, []domain.ProbeAlertChannel{{NotificationID: 3, IncludeTarget: true}, {NotificationID: 4}}) {
		t.Fatalf("save: %d %s, stored %+v; an omitted include_target must default to true", rec.Code, rec.Body, store.saved)
	}
	if rec := watchdogDo(router(store), http.MethodPut, "/list", `{"expected_revision":"1","channels":[]}`); rec.Code != http.StatusOK || len(store.saved.Channels) != 0 || !strings.Contains(rec.Body.String(), `"channels":[]`) {
		t.Fatalf("explicit clear: %d %s", rec.Code, rec.Body)
	}

	for name, body := range map[string]string{
		"channels omitted":        `{"expected_revision":"0"}`,
		"channels null":           `{"expected_revision":"0","channels":null}`,
		"revision omitted":        `{"channels":[]}`,
		"revision not canonical":  `{"expected_revision":"00","channels":[]}`,
		"revision numeric":        `{"expected_revision":0,"channels":[]}`,
		"duplicate channel":       `{"expected_revision":"0","channels":[{"notification_id":3},{"notification_id":3}]}`,
		"channel without ID":      `{"expected_revision":"0","channels":[{"include_target":true}]}`,
		"null include_target":     `{"expected_revision":"0","channels":[{"notification_id":3,"include_target":null}]}`,
		"non-bool include_target": `{"expected_revision":"0","channels":[{"notification_id":3,"include_target":1}]}`,
		"unknown field":           `{"expected_revision":"0","channels":[{"notification_id":3,"name":"x"}]}`,
		"trailing value":          `{"expected_revision":"0","channels":[]}{}`,
		"truncated":               `{"expected_revision":"0","channels":[`,
	} {
		t.Run(name, func(t *testing.T) {
			store := &alertChannelStoreFake{}
			rec := watchdogDo(router(store), http.MethodPut, "/list", body)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"invalid_alert_channels"`) || store.calls != 0 {
				t.Fatalf("status %d body %s, store calls %d; want 400 before the store", rec.Code, rec.Body, store.calls)
			}
		})
	}
	oversized := &alertChannelStoreFake{}
	if rec := watchdogDo(router(oversized), http.MethodPut, "/list", `{"expected_revision":"0","channels":[]}`+strings.Repeat(" ", 128<<10)); rec.Code != http.StatusRequestEntityTooLarge || oversized.calls != 0 {
		t.Fatalf("oversized body: %d %s", rec.Code, rec.Body)
	}
}
