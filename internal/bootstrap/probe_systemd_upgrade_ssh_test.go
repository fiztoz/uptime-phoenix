//go:build linux || darwin

package bootstrap

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/probe"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/provisioning"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// The real sender, server and authorized helper must agree on every byte in
// both directions. The host applier is isolated; Linux swap tests exercise it.
func TestSystemdUpgradeSSHExchange(t *testing.T) {
	data := authzEffectData(t)
	keys := authzNewKeys(t, "upgrade-ssh")
	signer, err := provisioning.NewEd25519ProbeStageGrantSigner(keys.priv)
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"verified", "rolled_back", "not_started"} {
		t.Run(expected, func(t *testing.T) {
			intent := supgIntent(t)
			intent.Target.Size = int64(len(data))
			intent.Target.SHA256 = fmt.Sprintf("%x", sha256.Sum256(data))
			helper := supgHelperPin(intent.Target.Architecture)
			applier := func(ctx context.Context, i domain.ProbeUpgradeIntent, p domain.ProbeBinaryPin, r io.Reader, confirm func(context.Context) bool) string {
				if expected == "not_started" {
					return expected
				}
				b, err := io.ReadAll(r)
				if err != nil || i != intent || p != helper || !bytes.Equal(b, data) {
					return "unknown"
				}
				if confirm(ctx) {
					return "verified"
				}
				return "rolled_back"
			}
			server := serveInstallAPI(t, installAPIServerConfig{trusted: keys.pub, upgrade: applier})
			intent.Stage.Identity.Host.Address = server.address
			intent.Stage.Identity.HostKeyFingerprint = server.hostFP
			intent.Stage.Identity.ClientKeyFingerprint = server.clientFP
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, intent.Target.ReleaseName()), data, 0600); err != nil {
				t.Fatal(err)
			}
			tr, err := provisioning.NewSSHSystemdUpgradeTransport(dir, probe.EndpointPolicy{AllowedCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}}, signer, helper)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
			defer cancel()
			consumed, confirmed := 0, 0
			got := tr.Apply(ctx, intent, server.clientPEM, func(_ context.Context, n [32]byte) error {
				consumed++
				if n == ([32]byte{}) {
					return errors.New("missing challenge")
				}
				return nil
			}, func(context.Context) error {
				confirmed++
				if expected == "verified" {
					return nil
				}
				return errors.New("not connected")
			})
			if got != expected || consumed != 1 || (confirmed == 1) != (expected != "not_started") {
				t.Fatalf("state=%s want=%s, consumes=%d confirms=%d", got, expected, consumed, confirmed)
			}
		})
	}
}
