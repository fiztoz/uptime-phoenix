package checker

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// connectionCounter counts the connections of a test server.
type connectionCounter struct {
	mu   sync.Mutex
	open map[net.Conn]bool
	all  int
}

func (c *connectionCounter) track(conn net.Conn, state http.ConnState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch state {
	case http.StateNew:
		c.all++
		c.open[conn] = true
	case http.StateClosed, http.StateHijacked:
		delete(c.open, conn)
	}
}

func (c *connectionCounter) count() (all, open int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.all, len(c.open)
}

// left returns how many connections stay open. Closing one takes a moment.
func (c *connectionCounter) left() (open int) {
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if _, open = c.count(); open == 0 {
			break
		}
	}
	return open
}

func connectionServer(t *testing.T, secure bool) (*httptest.Server, *connectionCounter) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if secure && r.ProtoMajor != 2 {
			t.Errorf("protocol %s, want HTTP/2", r.Proto)
		}
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/redirect", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/", http.StatusFound) })
	mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"access_token":"t"}`)) })
	mux.HandleFunc("/hang", func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	connections := &connectionCounter{open: map[net.Conn]bool{}}
	srv := httptest.NewUnstartedServer(mux)
	srv.Config.ConnState = connections.track
	if secure {
		srv.EnableHTTP2 = true
		srv.StartTLS()
	} else {
		srv.Start()
	}
	t.Cleanup(srv.Close)
	return srv, connections
}

// Every check connects again, and nothing stays open after it. The requests of one check
// may share a connection.
func TestHTTPChecker_Check_ConnectsAgain(t *testing.T) {
	for _, tc := range []struct {
		name   string
		secure bool
		path   string
		config func(t *testing.T, url string) map[string]any
		want   domain.Status
	}{
		{name: "http", want: domain.StatusUp},
		{name: "redirect", path: "/redirect", want: domain.StatusUp},
		{name: "http2", secure: true, want: domain.StatusUp},
		{name: "http2 redirect", secure: true, path: "/redirect", want: domain.StatusUp},
		{name: "http2 timeout", secure: true, path: "/hang", want: domain.StatusDown},
		{name: "timeout", path: "/hang", want: domain.StatusDown},
		{name: "status code", path: "/", want: domain.StatusDown, config: func(*testing.T, string) map[string]any {
			return map[string]any{"accepted_statuscodes": []any{"404"}}
		}},
		{name: "token request", want: domain.StatusUp, config: func(_ *testing.T, url string) map[string]any {
			return map[string]any{"auth_method": "oauth2_cc", "oauth2_token_url": url + "/token", "oauth2_client_id": "id", "oauth2_client_secret": "secret"}
		}},
		{name: "proxy", want: domain.StatusUp, config: func(t *testing.T, url string) map[string]any {
			// The server answers a proxy request like one to itself.
			return map[string]any{"url": "http://192.0.2.1/", "_proxy": newProxyConfigFragment(t, url, "", "", false)}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, connections := connectionServer(t, tc.secure)
			config := map[string]any{"url": srv.URL + tc.path, "timeout": 1.0, "tls_ignore": tc.secure}
			if tc.config != nil {
				for key, value := range tc.config(t, srv.URL) {
					config[key] = value
				}
			}
			for range 2 {
				result, err := (HTTPChecker{}).Check(context.Background(), config)
				if err != nil || result.Status != tc.want {
					t.Fatalf("Check() = %+v, %v; want %s", result, err, tc.want)
				}
			}
			if all, _ := connections.count(); all != 2 {
				t.Errorf("2 checks opened %d connections, want 2", all)
			}
			if open := connections.left(); open != 0 {
				t.Errorf("%d connections are still open", open)
			}
		})
	}
}

// A target that takes no new connections is down, even if an earlier one still works.
func TestHTTPChecker_Check_NoticesThatNewConnectionsFail(t *testing.T) {
	srv, _ := connectionServer(t, false)
	config := map[string]any{"url": srv.URL, "timeout": 2.0}
	if result, err := (HTTPChecker{}).Check(context.Background(), config); err != nil || result.Status != domain.StatusUp {
		t.Fatalf("Check() = %+v, %v; want UP", result, err)
	}
	_ = srv.Listener.Close()
	if result, err := (HTTPChecker{}).Check(context.Background(), config); err != nil || result.Status != domain.StatusDown {
		t.Fatalf("Check() = %+v, %v; want DOWN", result, err)
	}
}
