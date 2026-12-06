package repository_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// The two launchers have independent database pools and no process-shared state.
func TestExtensionLaunchContract(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			f := newTOTPReplayFixture(t, engine)
			ctx := context.Background()
			wantErr := func(got, want error) {
				t.Helper()
				if !errors.Is(got, want) {
					t.Fatalf("got %v, want %v", got, want)
				}
			}
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			users := f.users(f.db)
			user := &domain.User{Username: "launch-member", PasswordHash: "test-fixture", Active: true, Timezone: "UTC"}
			admin := &domain.User{Username: "launch-admin", PasswordHash: "test-fixture", Active: true, IsAdmin: true, Timezone: "UTC"}
			must(users.Create(ctx, user))
			must(users.Create(ctx, admin))
			store := repository.NewExtensionLaunchStore(f.open(t))
			receiverKey := func(i byte) string { var b [32]byte; b[0] = i; return base64.RawURLEncoding.EncodeToString(b[:]) }
			launcher := func(path string) *services.ExtensionLauncher {
				s := services.NewExtensionLauncher(repository.NewExtensionLaunchStore(f.open(t)))
				must(s.Register("kafka", "https://phoenix.example"+path+"/session", []string{receiverKey(1), receiverKey(2)}))
				must(s.Register("ecs", "https://phoenix.example/storage/session", []string{receiverKey(3)}))
				return s
			}
			a, b := launcher("/kafka"), launcher("/kafka")
			wrongPath := launcher("/broker")
			_, err := a.Issue(ctx, "kafka", user.ID)
			wantErr(err, domain.ErrUnauthorized)
			access := repository.NewExtensionAccessStore(f.db)
			setGrants := func(grants ...domain.ExtensionGrant) {
				t.Helper()
				must(access.ReplaceExtensionGrants(ctx, admin.ID, user.ID, grants, time.Now()))
			}
			grantKafka := domain.ExtensionGrant{ExtensionID: "kafka", Level: domain.ExtensionView}
			setGrants(grantKafka)
			_, err = a.Issue(ctx, "ecs", user.ID)
			wantErr(err, domain.ErrUnauthorized)
			code, err := a.Issue(ctx, "kafka", user.ID)
			must(err)
			var digest string
			must(f.db.NewRaw("SELECT digest FROM extension_launch_tickets WHERE user_id=?", user.ID).Scan(ctx, &digest))
			if digest == code || len(digest) != 64 {
				t.Fatal("store must persist only a digest")
			}
			_, err = b.Redeem(ctx, "ecs", code)
			wantErr(err, ports.ErrNotFound)
			_, err = wrongPath.Redeem(ctx, "kafka", code)
			wantErr(err, ports.ErrNotFound)
			start := make(chan struct{})
			results := make(chan error, 2)
			for _, svc := range []*services.ExtensionLauncher{a, b} {
				go func() {
					<-start
					uid, err := svc.Redeem(ctx, "kafka", code)
					if err == nil && uid != user.ID {
						err = fmt.Errorf("wrong subject %d", uid)
					}
					results <- err
				}()
			}
			close(start)
			var success, used int
			for range 2 {
				err := <-results
				switch {
				case err == nil:
					success++
				case errors.Is(err, ports.ErrNotFound):
					used++
				default:
					t.Fatal(err)
				}
			}
			if success != 1 || used != 1 {
				t.Fatalf("got %d winners, %d consumed", success, used)
			}
			_, err = b.Redeem(ctx, "kafka", code)
			wantErr(err, ports.ErrNotFound)
			code, err = a.Issue(ctx, "kafka", user.ID)
			must(err)
			setGrants()
			_, err = b.Redeem(ctx, "kafka", code)
			wantErr(err, ports.ErrNotFound)
			setGrants(domain.ExtensionGrant{ExtensionID: "*", Level: domain.ExtensionView})
			code, err = a.Issue(ctx, "ecs", user.ID)
			must(err)
			_, err = f.db.ExecContext(ctx, "UPDATE users SET active=FALSE WHERE id=?", user.ID)
			must(err)
			_, err = b.Redeem(ctx, "ecs", code)
			wantErr(err, ports.ErrNotFound)
			_, err = a.Issue(ctx, "ecs", user.ID)
			wantErr(err, domain.ErrUnauthorized)
			code, err = a.Issue(ctx, "ecs", admin.ID)
			must(err)
			clock := "unixepoch()"
			if engine == "mariadb" {
				clock = "UNIX_TIMESTAMP()"
			}
			_, err = f.db.ExecContext(ctx, "UPDATE extension_launch_tickets SET expires_at="+clock+" WHERE user_id=?", admin.ID)
			must(err)
			_, err = b.Redeem(ctx, "ecs", code)
			wantErr(err, ports.ErrNotFound)
			must(store.PruneExpired(ctx))
			var n int
			must(f.db.NewRaw("SELECT COUNT(*) FROM extension_launch_tickets WHERE user_id=?", admin.ID).Scan(ctx, &n))
			if n != 0 {
				t.Fatal("expired ticket was not pruned")
			}
			for _, i := range []byte{1, 2} {
				id, ok := a.Receiver(receiverKey(i))
				if !ok || id != "kafka" {
					t.Fatal("current and retiring keys must identify the same receiver")
				}
			}
		})
	}
}
