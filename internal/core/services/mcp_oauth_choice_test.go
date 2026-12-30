package services

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

type decisionRecorder struct {
	calls  []domain.MCPOAuthDecision
	err    error
	cancel context.CancelFunc
}

func (s *decisionRecorder) ConsumeDecision(_ context.Context, d domain.MCPOAuthDecision) error {
	s.calls = append(s.calls, d)
	if s.cancel != nil {
		s.cancel()
	}
	return s.err
}

func TestMCPOAuthBrowserDecision(t *testing.T) {
	p, b, _ := mcpOAuthFixture(t)
	generate := func() string {
		t.Helper()
		v, err := randomToken()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	installation, login := generate(), generate()
	if _, err := NewMCPOAuthBrowser(p, installation, nil); err == nil {
		t.Fatal("missing decision store accepted")
	}
	store := new(decisionRecorder)
	s, err := NewMCPOAuthBrowser(p, installation, store)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Unix(1700000000, 0)
	now := start
	s.now = func() time.Time { return now }
	const state = "one &code=ignored+?error=#fragment"
	begin := func() string {
		t.Helper()
		value, err := s.Begin(b, "code", "S256", state)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	first := begin()
	review, err := s.Review(t.Context(), first, 7, login)
	if err != nil {
		t.Fatal(err)
	}
	allow := MCPOAuthChoice{ReviewID: review.ID, Decision: "allow"}
	refuse := func(raw string, uid int64, session string, c MCPOAuthChoice) {
		t.Helper()
		if result, err := s.Decide(t.Context(), raw, uid, session, c); err != ErrMCPOAuthRequest || result != "" {
			t.Fatal("invalid decision released a callback")
		}
	}
	refuse(begin(), 7, login, allow)
	refuse(first, 8, login, allow)
	refuse(first, 7, generate(), allow)
	refuse(first, 7, login, MCPOAuthChoice{ReviewID: review.ID})
	refuse(first, 7, login, MCPOAuthChoice{ReviewID: review.ID, Decision: "ALLOW"})
	refuse(first, 7, login, MCPOAuthChoice{Decision: "deny"})
	client := p.clients[b.ClientID]
	delete(p.clients, b.ClientID)
	refuse(first, 7, login, allow)
	p.clients[b.ClientID] = client
	now = start.Add(MCPOAuthBrowserTTL)
	refuse(first, 7, login, allow)
	now = start.Add(time.Minute)
	if len(store.calls) != 0 {
		t.Fatal("invalid review consumed a request")
	}
	for _, failure := range []error{ports.ErrNotFound, context.DeadlineExceeded} {
		store.err = failure
		callback, err := s.Decide(t.Context(), first, 7, login, allow)
		if failure == ports.ErrNotFound {
			failure = ErrMCPOAuthRequest
		}
		if callback != "" || !errors.Is(err, failure) {
			t.Fatal("store refusal was not preserved")
		}
	}
	store.err = nil
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store.cancel = cancel
	if out, err := s.Decide(ctx, first, 7, login, allow); out != "" || !errors.Is(err, context.Canceled) {
		t.Fatal("canceled decision released callback")
	}
	store.cancel = nil
	for _, decision := range []string{"allow", "deny"} {
		// Each success represents a separate request. The real store, not this
		// recorder, enforces uniqueness across replicas.
		raw := begin()
		r, err := s.Review(t.Context(), raw, 7, login)
		if err != nil {
			t.Fatal(err)
		}
		issued := now.Unix()
		now = now.Add(time.Minute)
		out, err := s.Decide(t.Context(), raw, 7, login, MCPOAuthChoice{ReviewID: r.ID, Decision: decision})
		if err != nil || !strings.HasPrefix(out, b.RedirectURI+"?") {
			t.Fatal("missing exact registered callback")
		}
		q, err := url.ParseQuery(strings.TrimPrefix(out, b.RedirectURI+"?"))
		if err != nil || len(q) != 3 || len(q["state"]) != 1 || q.Get("state") != state || q.Get("iss") != s.Origin() {
			t.Fatal("wrong callback parameters")
		}
		d := store.calls[len(store.calls)-1]
		if d.UserID != 7 || d.IssuedAt != issued || d.RequestDigest != mcpOAuthDigest(raw) {
			t.Fatal("decision changed original request identity")
		}
		if decision == "deny" {
			if d.Approval != nil || q.Get("error") != "access_denied" || q.Has("code") {
				t.Fatal("denial returned a code")
			}
		} else if d.Approval == nil || d.Approval.Binding != b || !strings.HasPrefix(q.Get("code"), mcpCodePrefix) || mcpOAuthDigest(q.Get("code")) != d.Approval.CodeDigest || q.Has("error") {
			t.Fatal("code not bound to reviewed request")
		}
	}
}

type choiceOwners struct {
	admin bool
	err   error
}

func (o choiceOwners) IsAdmin(context.Context, int64) (bool, error) { return o.admin, o.err }

// The owner picks the permission on the consent page. Only an administrator is
// offered more than reading, and the check runs again when the choice arrives.
func TestMCPOAuthOwnerChoosesPermissions(t *testing.T) {
	p, b, _ := mcpOAuthFixture(t)
	store := new(decisionRecorder)
	s, err := NewMCPOAuthBrowser(p, strings.Repeat("k", 32), store)
	if err != nil {
		t.Fatal(err)
	}
	const everything = "mcp:read regional:read mcp"
	asked := b
	asked.Scope = everything
	if _, err := s.Begin(asked, "code", "S256", "s"); err != ErrMCPOAuthRequest {
		t.Fatal("an app may not ask for more than reading:", err)
	}
	decide := func(owners mcpOAuthOwners, decision, scope string) (string, error) {
		t.Helper()
		raw, err := s.Begin(b, "code", "S256", "s")
		if err != nil {
			t.Fatal(err)
		}
		s.SetOwners(choiceOwners{admin: true})
		r, err := s.Review(t.Context(), raw, 7, "login")
		if err != nil || r.Offered != (domain.MCPOAuthPermissions{Regional: true, Write: true}) {
			t.Fatalf("administrator's offer: %+v %v", r.Offered, err)
		}
		s.SetOwners(owners)
		calls := len(store.calls)
		out, err := s.Decide(t.Context(), raw, 7, "login", MCPOAuthChoice{ReviewID: r.ID, Decision: decision, Scope: scope})
		if err != nil {
			if out != "" || len(store.calls) != calls {
				t.Fatal("refused choice was recorded")
			}
			return "", err
		}
		if approval := store.calls[calls].Approval; approval != nil {
			return approval.Binding.Scope, nil
		}
		return "", nil
	}
	admin := choiceOwners{admin: true}
	for scope, want := range map[string]string{"": "mcp:read", "mcp:read": "mcp:read", "mcp:read mcp": "mcp:read mcp", everything: everything} {
		if got, err := decide(admin, "allow", scope); err != nil || got != want {
			t.Fatalf("chose %q: stored %q, %v", scope, got, err)
		}
	}
	for _, scope := range []string{"mcp", "write", "mcp:read ext:*", "mcp:read mcp regional:read"} {
		if _, err := decide(admin, "allow", scope); err != ErrMCPOAuthRequest {
			t.Fatalf("accepted %q: %v", scope, err)
		}
	}
	if _, err := decide(admin, "deny", "mcp:read"); err != ErrMCPOAuthRequest {
		t.Fatal("a denial carried a permission")
	}
	// Demoted between the review and the decision, or never an administrator.
	if _, err := decide(choiceOwners{}, "allow", "mcp:read mcp"); err != ErrMCPOAuthRequest {
		t.Fatal("a member allowed changes")
	}
	if got, err := decide(choiceOwners{}, "allow", "mcp:read"); err != nil || got != "mcp:read" {
		t.Fatal("a member could not allow reading:", got, err)
	}
	lookup := errors.New("database down")
	if _, err := decide(choiceOwners{err: lookup}, "allow", "mcp:read mcp"); !errors.Is(err, lookup) {
		t.Fatal("an unknown role was treated as an answer:", err)
	}
	raw, err := s.Begin(b, "code", "S256", "s")
	if err != nil {
		t.Fatal(err)
	}
	s.SetOwners(choiceOwners{})
	if r, err := s.Review(t.Context(), raw, 7, "login"); err != nil || r.Offered != (domain.MCPOAuthPermissions{}) {
		t.Fatalf("a member was offered %+v, %v", r.Offered, err)
	}
}
