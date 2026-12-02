package auth

import (
	"errors"
	"testing"

	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

func TestStatusFeedTokenCodec_PageScopeAndRevocation(t *testing.T) {
	codec := NewStatusFeedTokenCodec("test-secret-key-32-bytes-long!!")
	token, err := codec.Issue(42, "bcrypt-hash-one")
	if err != nil {
		t.Fatal(err)
	}
	if err := codec.Verify(token, 42, "bcrypt-hash-one"); err != nil {
		t.Fatalf("verify issued token: %v", err)
	}
	if err := codec.Verify(token, 43, "bcrypt-hash-one"); !errors.Is(err, ports.ErrStatusFeedToken) {
		t.Fatalf("cross-page token error = %v, want ErrStatusFeedToken", err)
	}
	if err := codec.Verify(token, 42, "bcrypt-hash-two"); !errors.Is(err, ports.ErrStatusFeedToken) {
		t.Fatalf("rotated access hash error = %v, want ErrStatusFeedToken", err)
	}
}

func TestStatusFeedTokenCodec_UsesDistinctUnforgeableTokens(t *testing.T) {
	codec := NewStatusFeedTokenCodec("test-secret-key-32-bytes-long!!")
	first, err := codec.Issue(42, "bcrypt-hash")
	if err != nil {
		t.Fatal(err)
	}
	second, err := codec.Issue(42, "bcrypt-hash")
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("separate issues returned the same feed capability")
	}
	if err := NewStatusFeedTokenCodec("different-signing-secret").Verify(first, 42, "bcrypt-hash"); !errors.Is(err, ports.ErrStatusFeedToken) {
		t.Fatalf("cross-secret token error = %v, want ErrStatusFeedToken", err)
	}
}
