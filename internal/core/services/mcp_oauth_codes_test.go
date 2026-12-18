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
