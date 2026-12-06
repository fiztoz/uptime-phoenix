package services

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"

	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// ExtensionLauncher issues dashboard-only codes and authenticates registered receivers.
type ExtensionLauncher struct {
	store        ports.ExtensionLaunchStore
	destinations map[string]string
	receivers    map[[sha256.Size]byte]string
}

// NewExtensionLauncher uses shared persistent grants and independently configured receiver keys.
func NewExtensionLauncher(store ports.ExtensionLaunchStore) *ExtensionLauncher {
	return &ExtensionLauncher{store: store, destinations: map[string]string{}, receivers: map[[sha256.Size]byte]string{}}
}

var errReceiverKey = errors.New("receiver key must be 32 random bytes encoded as unpadded base64url")

func validLaunchValue(value string) bool {
	if len(value) != 43 {
		return false
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(value)
	return err == nil && len(raw) == 32
}

// Register binds current and optional retiring receiver keys to one HTTPS destination.
// It is called at startup, before the service is exposed to HTTP requests.
func (s *ExtensionLauncher) Register(id, destination string, keys []string) error {
	if len(keys) == 0 || len(keys) > 2 {
		return errReceiverKey
	}
	for _, key := range keys {
		if !validLaunchValue(key) {
			return errReceiverKey
		}
		digest := sha256.Sum256([]byte(key))
		if _, exists := s.receivers[digest]; exists {
			return errors.New("receiver keys must be unique across registrations and rotations")
		}
		s.receivers[digest] = id
	}
	s.destinations[id] = destination
	return nil
}

func launchDigest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// Issue returns the only plaintext copy of a ticket after its digest is committed.
func (s *ExtensionLauncher) Issue(ctx context.Context, id string, userID int64) (string, error) {
	dest, ok := s.destinations[id]
	if !ok {
		return "", ports.ErrNotFound
	}
	var raw [32]byte
	if _, err := io.ReadFull(rand.Reader, raw[:]); err != nil {
		return "", fmt.Errorf("generate extension launch ticket: %w", err)
	}
	value := base64.RawURLEncoding.EncodeToString(raw[:])
	if err := s.store.IssueLaunchTicket(ctx, launchDigest(value), id, launchDigest(dest), userID); err != nil {
		return "", err
	}
	return value, nil
}

// Receiver identifies a receiver using only the digest of its dedicated credential.
func (s *ExtensionLauncher) Receiver(key string) (string, bool) {
	if !validLaunchValue(key) {
		return "", false
	}
	id, ok := s.receivers[sha256.Sum256([]byte(key))]
	return id, ok
}

// Redeem consumes one ticket bound to the authenticated receiver's registered destination.
func (s *ExtensionLauncher) Redeem(ctx context.Context, id, code string) (int64, error) {
	dest, ok := s.destinations[id]
	if !ok || !validLaunchValue(code) {
		return 0, ports.ErrNotFound
	}
	return s.store.RedeemLaunchTicket(ctx, launchDigest(code), id, launchDigest(dest))
}
