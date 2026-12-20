package services

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

type oauthCodeFixture struct {
	owner      int64
	codeDigest string
	binding    MCPOAuthBinding
	digests    domain.MCPOAuthTokenDigests
	commitErr  error
}

func (f *oauthCodeFixture) CreatePending(_ context.Context, uid int64, digest string, b domain.MCPOAuthBinding) error {
	if f.commitErr != nil {
		return f.commitErr
	}
	f.owner, f.codeDigest, f.binding = uid, digest, b
	return nil
}

func (f *oauthCodeFixture) Redeem(_ context.Context, digest string, tokens domain.MCPOAuthTokenDigests, verify func(MCPOAuthBinding) error) error {
	if digest != f.codeDigest || f.digests != (domain.MCPOAuthTokenDigests{}) {
		return ports.ErrNotFound
	}
	if err := verify(f.binding); err != nil {
		return err
	}
	if f.commitErr != nil {
		return f.commitErr
	}
	f.digests = tokens
	return nil
}

func (f *oauthCodeFixture) Rotate(_ context.Context, digest string, tokens domain.MCPOAuthTokenDigests, verify func(MCPOAuthBinding) error) error {
	if digest != f.digests.Refresh {
		return ports.ErrNotFound
	}
	if err := verify(f.binding); err != nil {
		return err
	}
	if f.commitErr != nil {
		return f.commitErr
	}
	f.digests = tokens
	return nil
}

func TestMCPOAuthRefreshBinding(t *testing.T) {
	p, binding, req := mcpOAuthFixture(t)
	store := &oauthCodeFixture{}
	svc := NewMCPOAuthCodes(p, store)
	ctx := t.Context()
	code, err := svc.IssueAfterConsent(ctx, 7, binding)
	if err != nil {
		t.Fatal(err)
	}
	pair, err := svc.Exchange(ctx, code, req)
	if err != nil {
		t.Fatal(err)
	}
	r := MCPOAuthRefreshRequest{ClientID: binding.ClientID, Resource: binding.Resource}
	deny := func(s *MCPOAuthCodes, value string, request MCPOAuthRefreshRequest) {
		t.Helper()
		if got, err := s.Refresh(ctx, value, request); err != ErrMCPOAuthGrant || got != (MCPOAuthTokens{}) {
			t.Fatal("invalid request returned credentials or a distinguishable error")
		}
	}
	deny(svc, code, r)
	deny(svc, pair.Access, r)
	deny(svc, pair.Refresh+"=", r)
	deny(svc, pair.Refresh, MCPOAuthRefreshRequest{ClientID: "browser", Resource: r.Resource})
	deny(svc, pair.Refresh, MCPOAuthRefreshRequest{ClientID: r.ClientID})
	for _, scope := range []string{"mcp", "mcp:read regional:read", "read", "mcp:read "} {
		other := r
		other.Scope = scope
		deny(svc, pair.Refresh, other)
	}
	changed, err := NewMCPOAuthPolicy("https://phoenix.example", []MCPOAuthClient{{ID: r.ClientID, Name: "New", RedirectURI: "https://client.example/new"}})
	if err != nil {
		t.Fatal(err)
	}
	deny(NewMCPOAuthCodes(changed, store), pair.Refresh, r)
	store.commitErr = errors.New("refresh commit failed")
	if got, err := svc.Refresh(ctx, pair.Refresh, r); !errors.Is(err, store.commitErr) || got != (MCPOAuthTokens{}) {
		t.Fatal("returned uncommitted replacement")
	}
	store.commitErr = nil
	r.Scope = binding.Scope
	got, err := svc.Refresh(ctx, pair.Refresh, r)
	if err != nil || got.Refresh == pair.Refresh || got.Access == pair.Access ||
		store.digests.Access != mcpOAuthDigest(got.Access) || store.digests.Refresh != mcpOAuthDigest(got.Refresh) {
		t.Fatal("refresh did not replace both credentials")
	}
}

func TestMCPOAuthCodesCommitBoundary(t *testing.T) {
	p, binding, req := mcpOAuthFixture(t)
	store := &oauthCodeFixture{}
	svc := NewMCPOAuthCodes(p, store)
	ctx := t.Context()
	bad := binding
	bad.Scope = "mcp"
	if code, err := svc.IssueAfterConsent(ctx, 7, bad); err != ErrMCPOAuthRequest || code != "" || store.owner != 0 {
		t.Fatal("policy bypass during issuance")
	}
	failure := errors.New("commit failed")
	store.commitErr = failure
	if code, err := svc.IssueAfterConsent(ctx, 7, binding); !errors.Is(err, failure) || code != "" {
		t.Fatal("returned uncommitted code")
	}
	store.commitErr = nil
	code, err := svc.IssueAfterConsent(ctx, 7, binding)
	if err != nil || store.owner != 7 || store.binding != binding || !strings.HasPrefix(code, mcpCodePrefix) || store.codeDigest != mcpOAuthDigest(code) {
		t.Fatal("did not persist the approved binding and digest")
	}
	store.commitErr = failure
	if pair, err := svc.Exchange(ctx, code, req); !errors.Is(err, failure) || pair != (MCPOAuthTokens{}) {
		t.Fatal("returned uncommitted credentials")
	}
	store.commitErr = nil
	other := req
	other.ClientID = "browser"
	if pair, err := svc.Exchange(ctx, code, other); err != ErrMCPOAuthGrant || pair != (MCPOAuthTokens{}) {
		t.Fatal("accepted another client")
	}
	pair, err := svc.Exchange(ctx, code, req)
	if err != nil || !strings.HasPrefix(pair.Access, "mcpa_") || !strings.HasPrefix(pair.Refresh, "mcpr_") ||
		store.digests.Access != mcpOAuthDigest(pair.Access) || store.digests.Refresh != mcpOAuthDigest(pair.Refresh) {
		t.Fatal("did not persist both credential digests")
	}
}
