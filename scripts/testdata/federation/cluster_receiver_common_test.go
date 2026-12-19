package http

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// Shared by the ECS and Kafka cluster fixtures: scripts/f02-cluster overlays
// this file into each pinned receiver's internal/http test package. It has no
// receiver-specific imports so one copy serves both modules.

// clusterToolDelay holds back tools/call requests so a harness can revoke
// access while a call is in flight. It is set only through the loopback
// control listener (F02_CONTROL_LISTEN), which other pods cannot reach.
var clusterToolDelay atomic.Int64

func serveClusterFixture(t *testing.T, addr string, handler http.Handler) {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	if control := os.Getenv("F02_CONTROL_LISTEN"); control != "" {
		host, _, err := net.SplitHostPort(control)
		if err != nil || !net.ParseIP(host).IsLoopback() {
			t.Fatal("F02_CONTROL_LISTEN must be a loopback address")
		}
		cl, err := net.Listen("tcp", control)
		if err != nil {
			t.Fatal(err)
		}
		mux := http.NewServeMux()
		mux.HandleFunc("POST /delay", func(w http.ResponseWriter, r *http.Request) {
			ms, err := strconv.Atoi(r.URL.Query().Get("ms"))
			if err != nil || ms < 0 || ms > 10000 {
				http.Error(w, "ms must be 0..10000", http.StatusBadRequest)
				return
			}
			clusterToolDelay.Store(int64(ms))
			w.WriteHeader(http.StatusNoContent)
		})
		cs := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
		go func() { _ = cs.Serve(cl) }()
		defer func() { _ = cs.Close() }()
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	select {
	case <-ctx.Done():
	case err := <-done:
		if !errors.Is(err, http.ErrServerClosed) {
			t.Fatal(err)
		}
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdown)
}

type clusterStatusWriter struct {
	http.ResponseWriter
	status int
}

func (w *clusterStatusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *clusterStatusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// Flush and Unwrap keep streaming and http.ResponseController working.
func (w *clusterStatusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *clusterStatusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// clusterClaimLog records, for each request that carries a Phoenix identity,
// the verified subject, kind, scopes and audience, the MCP method and tool
// name, whether any caller credential header reached the receiver, and the
// response status. It never logs the token or a request or response body.
func clusterClaimLog(log *slog.Logger, verify func(string) (sub, kind string, scopes []string, err error), next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := r.Header.Get("X-Phoenix-Identity")
		if raw == "" {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		method, tool := "", ""
		if r.Body != nil && r.Method == http.MethodPost {
			body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			_ = r.Body.Close()
			if err == nil {
				var rpc struct {
					Method string `json:"method"`
					Params struct {
						Name string `json:"name"`
					} `json:"params"`
				}
				if json.Unmarshal(body, &rpc) == nil {
					method, tool = rpc.Method, rpc.Params.Name
				}
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		attrs := []any{"f02", "claims", "path", r.URL.Path, "mcp_method", method, "tool", tool,
			"authorization_forwarded", r.Header.Get("Authorization") != "",
			"api_key_forwarded", r.Header.Get("X-API-Key") != "",
			"cookie_forwarded", r.Header.Get("Cookie") != ""}
		if sub, kind, scopes, err := verify(raw); err != nil {
			attrs = append(attrs, "verified", false)
		} else {
			attrs = append(attrs, "verified", true, "sub", sub, "kind", kind, "scopes", strings.Join(scopes, " "))
		}
		if parts := strings.Split(raw, "."); len(parts) == 3 {
			if payload, err := base64.RawURLEncoding.DecodeString(parts[1]); err == nil {
				var claims struct {
					Iss string `json:"iss"`
					Aud string `json:"aud"`
				}
				if json.Unmarshal(payload, &claims) == nil {
					attrs = append(attrs, "iss", claims.Iss, "aud", claims.Aud)
				}
			}
		}
		delay := time.Duration(0)
		if method == "tools/call" {
			delay = time.Duration(clusterToolDelay.Load()) * time.Millisecond
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
			}
		}
		sw := &clusterStatusWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r)
		attrs = append(attrs, "status", sw.status, "delay_ms", delay.Milliseconds(),
			"duration_ms", time.Since(start).Milliseconds(), "client_canceled", r.Context().Err() != nil)
		log.Info("f02 receiver claims", attrs...)
	})
}
