package repository_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// TestAutomationJournalContract checks P02 enrollment and plan storage on
// both engines, with independent pools standing in for separate replicas.
// No route or tool uses this storage yet.
func TestAutomationJournalContract(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			f := newTOTPReplayFixture(t, engine)
			names := []string{
				"EnrollmentInvariants", "PrepareAndReplay", "PrepareNeedsLiveEnrollment",
				"PrivilegeChangeEndsAutomation", "CancelExpireAndPrune", "ConcurrentPrepare",
				"RevokeEnrollment", "ChallengeLifecycle", "ChallengeBindings", "ConcurrentConsume",
				"ApplyCreate", "ApplyRefusals", "ApplyRollsBackWithoutAudit", "ConcurrentApply", "ConcurrentCancelAndApply",
				"EnrolledKeyLifecycle", "EnrolledKeyRefusals", "PlanLimits", "JournalMigration",
			}
			if engine == "mariadb" { // SQLite has one writer at a time.
				names = append(names, "ApplyAfterDeadlock")
			}
			for _, name := range names {
				t.Run(name, func(t *testing.T) { verifyAutomationJournal(t, f, name) })
			}
		})
	}
}

func verifyAutomationJournal(t *testing.T, f totpReplayFixture, scenario string) {
	ctx := t.Context()
	must := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	refused := func(t *testing.T, err, want error) {
		t.Helper()
		if !errors.Is(err, want) {
			t.Fatalf("expected %v, got %v", want, err)
		}
	}
	read := func(t *testing.T, query string, args ...any) int64 {
		t.Helper()
		var n int64
		must(t, f.db.NewRaw(query, args...).Scan(ctx, &n))
		return n
	}
	exec := func(t *testing.T, query string, args ...any) {
		t.Helper()
		_, err := f.db.ExecContext(ctx, query, args...)
		must(t, err)
	}
	clock := "unixepoch()"
	if f.engine == "mariadb" {
		clock = "UNIX_TIMESTAMP()"
	}
	now := func(t *testing.T) int64 { t.Helper(); return read(t, "SELECT "+clock) }
	users := f.users(f.db)
	admin := func(t *testing.T) *domain.User {
		t.Helper()
		u := &domain.User{Username: "automation-" + rand.Text(), Active: true, IsAdmin: true, Timezone: "UTC"}
		must(t, users.Create(ctx, u))
		stored, err := users.GetByID(ctx, u.ID)
		must(t, err)
		return stored
	}
	key := func(t *testing.T, owner int64, scopes ...string) int64 {
		t.Helper()
		m := repository.APIKeyModelFromDomain(&domain.APIKey{
			UserID: owner, Name: "automation", KeyHash: rand.Text() + rand.Text(), Active: true,
			Scopes: scopes, CreatedAt: time.Now().UTC().Truncate(time.Second),
		})
		_, err := f.db.NewInsert().Model(m).Exec(ctx)
		must(t, err)
		return m.ID
	}
	// Separate pools: one stands in for the enrolling UI, two for MCP replicas.
	enroller := repository.NewAutomationStore(f.open(t))
	a := repository.NewAutomationStore(f.open(t))
	b := repository.NewAutomationStore(f.open(t))
	enrollment := func(t *testing.T, u *domain.User, keyID int64) domain.AutomationEnrollment {
		t.Helper()
		return domain.AutomationEnrollment{
			KeyID: keyID, OwnerID: u.ID, EnrolledBy: u.ID, OwnerPrivilegeRevision: u.PrivilegeRevision,
			Actions:    []domain.AutomationAction{domain.ActionMonitorUpdate, domain.ActionMonitorPause},
			MonitorIDs: []int64{42, 7}, GroupIDs: []int64{9},
			ExpiresAt: time.Unix(now(t)+3600, 0),
		}
	}
	enrolled := func(t *testing.T) (*domain.User, domain.AutomationEnrollment) {
		t.Helper()
		u := admin(t)
		id, err := enroller.CreateEnrollment(ctx, enrollment(t, u, key(t, u.ID, domain.MCPAutomationScope)))
		must(t, err)
		e, err := a.EnrollmentForKey(ctx, read(t, "SELECT key_id FROM automation_enrollments WHERE id=?", id))
		must(t, err)
		return u, e
	}
	intent := func(u *domain.User, e domain.AutomationEnrollment, request string) domain.AutomationOperation {
		return domain.AutomationOperation{
			OwnerID: u.ID, KeyID: e.KeyID, EnrollmentID: e.ID, EnrollmentRevision: e.Revision,
			OwnerPrivilegeRevision: u.PrivilegeRevision, Origin: domain.TransportMCP,
			Action: domain.ActionMonitorUpdate, SchemaVersion: domain.AutomationSchemaVersion,
			RequestID: request, Target: domain.AutomationTarget{MonitorID: 42}, Command: `{"interval":60}`,
		}
	}
	digestOf := func(raw string) string {
		sum := sha256.Sum256([]byte(raw))
		return hex.EncodeToString(sum[:])
	}
	challenge := func(op domain.AutomationOperation, owner int64) domain.AutomationChallenge {
		return domain.AutomationChallenge{
			OwnerID: owner, OperationID: op.OperationID, OperationDigest: op.Digest,
			SessionDigest: digestOf("session-" + op.OperationID), ChallengeDigest: digestOf(rand.Text()),
		}
	}
	group := func(t *testing.T, owner int64) int64 {
		t.Helper()
		now := time.Now().UTC().Truncate(time.Second)
		g := &repository.MonitorGroupModel{UserID: owner, Name: "group-" + rand.Text(), CreatedAt: now, UpdatedAt: now}
		_, err := f.db.NewInsert().Model(g).Exec(ctx)
		must(t, err)
		return g.ID
	}
	notification := func(t *testing.T, owner int64, isDefault, active bool) int64 {
		t.Helper()
		now := time.Now().UTC().Truncate(time.Second)
		n := &repository.NotificationModel{UserID: owner, Name: "n-" + rand.Text(), Type: "webhook", Active: active,
			IsDefault: isDefault, Config: repository.JSONField{}, CreatedAt: now, UpdatedAt: now}
		_, err := f.db.NewInsert().Model(n).Exec(ctx)
		must(t, err)
		return n.ID
	}
	// createPlan enrolls a fresh admin for monitor.create in a new group,
	// prepares a paused HTTP create and issues its approval challenge.
	createPlan := func(t *testing.T) (*domain.User, int64, domain.AutomationOperation, domain.AutomationChallenge) {
		t.Helper()
		u := admin(t)
		g := group(t, u.ID)
		x := enrollment(t, u, key(t, u.ID, domain.MCPAutomationScope))
		x.Actions, x.MonitorIDs, x.GroupIDs = []domain.AutomationAction{domain.ActionMonitorCreate}, nil, []int64{g}
		id, err := enroller.CreateEnrollment(ctx, x)
		must(t, err)
		e, err := a.EnrollmentForKey(ctx, read(t, "SELECT key_id FROM automation_enrollments WHERE id=?", id))
		must(t, err)
		_, command, err := domain.NormalizeAutomationHTTPCreate(map[string]any{
			"name": "Checkout " + rand.Text(), "url": "https://shop.example.com/health", "interval": float64(120),
		})
		must(t, err)
		op := intent(u, e, "create-"+rand.Text())
		op.Action, op.Target, op.Command = domain.ActionMonitorCreate, domain.AutomationTarget{GroupID: &g}, command
		stored, _, err := a.Prepare(ctx, op)
		must(t, err)
		c := challenge(stored, u.ID)
		_, err = a.IssueChallenge(ctx, c)
		must(t, err)
		return u, g, stored, c
	}
	monitorsNamed := func(t *testing.T, op domain.AutomationOperation) int64 {
		t.Helper()
		cmd, err := domain.DecodeAutomationHTTPCreate(op.Command)
		must(t, err)
		return read(t, "SELECT COUNT(*) FROM monitors WHERE name=?", cmd.Name)
	}
	pilot := domain.PilotAutomationPolicy()
	state := func(t *testing.T, operationID string) string {
		t.Helper()
		var s string
		must(t, f.db.NewRaw("SELECT state FROM automation_operations WHERE operation_id=?", operationID).Scan(ctx, &s))
		return s
	}

	switch scenario {
	case "EnrollmentInvariants":
		u := admin(t)
		keyID := key(t, u.ID, domain.MCPAutomationScope)
		e := enrollment(t, u, keyID)
		id, err := enroller.CreateEnrollment(ctx, e)
		must(t, err)
		got, err := b.EnrollmentForKey(ctx, keyID)
		must(t, err)
		if got.ID != id || got.Revision != 1 || got.OwnerID != u.ID || got.EnrolledBy != u.ID || got.RevokedAt != nil ||
			got.ExpiresAt.Unix() != e.ExpiresAt.Unix() || len(got.Actions) != 2 ||
			got.Actions[0] != domain.ActionMonitorPause || got.Actions[1] != domain.ActionMonitorUpdate ||
			len(got.MonitorIDs) != 2 || got.MonitorIDs[0] != 7 || got.MonitorIDs[1] != 42 ||
			len(got.GroupIDs) != 1 || got.GroupIDs[0] != 9 {
			t.Fatalf("enrollment did not round-trip: %+v", got)
		}
		_, err = a.EnrollmentForKey(ctx, key(t, u.ID, domain.MCPAutomationScope))
		refused(t, err, ports.ErrNotFound)
		// A key enrolls once; a second enrollment is a conflict, not a widening.
		_, err = enroller.CreateEnrollment(ctx, e)
		refused(t, err, ports.ErrConflict)

		other := admin(t)
		cases := map[string]func(*testing.T, *domain.AutomationEnrollment){
			"another owner's key": func(t *testing.T, x *domain.AutomationEnrollment) {
				x.KeyID = key(t, other.ID, domain.MCPAutomationScope)
			},
			"enrolled for someone": func(t *testing.T, x *domain.AutomationEnrollment) { x.EnrolledBy = other.ID },
			"stale privileges":     func(t *testing.T, x *domain.AutomationEnrollment) { x.OwnerPrivilegeRevision++ },
			"read-only key":        func(t *testing.T, x *domain.AutomationEnrollment) { x.KeyID = key(t, u.ID, "mcp:read", "read") },
			"plain full mcp key":   func(t *testing.T, x *domain.AutomationEnrollment) { x.KeyID = key(t, u.ID, "mcp") },
			"inactive key": func(t *testing.T, x *domain.AutomationEnrollment) {
				exec(t, "UPDATE api_keys SET active=? WHERE id=?", false, x.KeyID)
			},
			"REST write key": func(t *testing.T, x *domain.AutomationEnrollment) { x.KeyID = key(t, u.ID, "write") },
			"previously used key": func(t *testing.T, x *domain.AutomationEnrollment) {
				x.KeyID = key(t, u.ID, domain.MCPAutomationScope)
				exec(t, "UPDATE api_keys SET last_used_at=? WHERE id=?", time.Now().UTC().Truncate(time.Second), x.KeyID)
			},
			"expired key": func(t *testing.T, x *domain.AutomationEnrollment) {
				exec(t, "UPDATE api_keys SET expires_at=? WHERE id=?", time.Now().UTC().Add(-time.Hour).Truncate(time.Second), x.KeyID)
			},
			"missing key":     func(t *testing.T, x *domain.AutomationEnrollment) { x.KeyID = 1 << 40 },
			"too long":        func(t *testing.T, x *domain.AutomationEnrollment) { x.ExpiresAt = time.Unix(now(t)+31*24*3600, 0) },
			"already expired": func(t *testing.T, x *domain.AutomationEnrollment) { x.ExpiresAt = time.Unix(now(t)-1, 0) },
			"outlives its key": func(t *testing.T, x *domain.AutomationEnrollment) {
				exec(t, "UPDATE api_keys SET expires_at=? WHERE id=?", time.Unix(now(t)+600, 0).UTC(), x.KeyID)
			},
			"no actions":      func(t *testing.T, x *domain.AutomationEnrollment) { x.Actions = nil },
			"wildcard action": func(t *testing.T, x *domain.AutomationEnrollment) { x.Actions = []domain.AutomationAction{"monitor.*"} },
			"no targets":      func(t *testing.T, x *domain.AutomationEnrollment) { x.MonitorIDs, x.GroupIDs = nil, nil },
			"repeated target": func(t *testing.T, x *domain.AutomationEnrollment) { x.MonitorIDs = []int64{1, 1} },
			"disabled owner": func(t *testing.T, x *domain.AutomationEnrollment) {
				d := admin(t)
				*x = enrollment(t, d, key(t, d.ID, domain.MCPAutomationScope))
				exec(t, "UPDATE users SET active=? WHERE id=?", false, d.ID)
			},
		}
		for name, mutate := range cases {
			t.Run(name, func(t *testing.T) {
				x := enrollment(t, u, key(t, u.ID, domain.MCPAutomationScope))
				mutate(t, &x)
				_, err := enroller.CreateEnrollment(ctx, x)
				if !errors.Is(err, ports.ErrNotFound) && !errors.Is(err, domain.ErrValidation) {
					t.Fatalf("expected refusal, got %v", err)
				}
				if x.KeyID > 0 && read(t, "SELECT COUNT(*) FROM automation_enrollments WHERE key_id=?", x.KeyID) != 0 {
					t.Fatal("refused enrollment was stored")
				}
			})
		}
		// Deleting the key removes its enrollment and targets.
		exec(t, "DELETE FROM api_keys WHERE id=?", keyID)
		if read(t, "SELECT COUNT(*) FROM automation_enrollment_targets WHERE enrollment_id=?", id) != 0 {
			t.Fatal("enrollment targets outlived their key")
		}

	case "PrepareAndReplay":
		u, e := enrolled(t)
		before := now(t)
		op, replay, err := a.Prepare(ctx, intent(u, e, "req-1"))
		must(t, err)
		if replay || !domain.ValidOperationID(op.OperationID) || op.State != domain.OperationPending || op.StateVersion != 1 ||
			op.CreatedAt.Unix() < before || op.ExpiresAt.Unix() != op.CreatedAt.Unix()+300 ||
			op.IntentDigest != domain.AutomationIntentDigest(op) || op.Digest != domain.AutomationOperationDigest(op) {
			t.Fatalf("unexpected prepared plan: %+v", op)
		}
		stored, err := b.Operation(ctx, u.ID, op.OperationID)
		must(t, err)
		if stored.Digest != op.Digest || stored.Command != op.Command || !stored.ExpiresAt.Equal(op.ExpiresAt) ||
			stored.Target.MonitorID != 42 || stored.Target.GroupID != nil || stored.SettledAt != nil {
			t.Fatalf("stored plan differs: %+v", stored)
		}
		// Same content from another replica returns the original plan.
		again, replay, err := b.Prepare(ctx, intent(u, e, "req-1"))
		must(t, err)
		if !replay || again.OperationID != op.OperationID || again.Digest != op.Digest {
			t.Fatal("identical replay did not return the original plan")
		}
		changed := intent(u, e, "req-1")
		changed.Command = `{"interval":120}`
		_, _, err = b.Prepare(ctx, changed)
		refused(t, err, ports.ErrConflict)
		other, replay, err := a.Prepare(ctx, intent(u, e, "req-2"))
		must(t, err)
		if replay || other.OperationID == op.OperationID {
			t.Fatal("a new request ID reused a plan")
		}
		if read(t, "SELECT COUNT(*) FROM automation_operations WHERE owner_id=?", u.ID) != 2 {
			t.Fatal("unexpected plan count")
		}
		// A plan never outlives its enrollment.
		exec(t, "UPDATE automation_enrollments SET expires_at=? WHERE id=?", now(t)+60, e.ID)
		short, _, err := a.Prepare(ctx, intent(u, e, "req-3"))
		must(t, err)
		if short.ExpiresAt.Unix() > now(t)+60 {
			t.Fatal("plan outlives its enrollment")
		}
		// Another owner cannot read the plan.
		_, err = a.Operation(ctx, admin(t).ID, op.OperationID)
		refused(t, err, ports.ErrNotFound)

	case "PrepareNeedsLiveEnrollment":
		u, e := enrolled(t)
		group := int64(9)
		otherGroup := int64(10)
		cases := map[string]func(*testing.T, *domain.AutomationOperation){
			"action not enrolled":       func(t *testing.T, op *domain.AutomationOperation) { op.Action = domain.ActionMonitorDelete },
			"monitor outside":           func(t *testing.T, op *domain.AutomationOperation) { op.Target.MonitorID = 43 },
			"stale enrollment revision": func(t *testing.T, op *domain.AutomationOperation) { op.EnrollmentRevision++ },
			"stale owner revision":      func(t *testing.T, op *domain.AutomationOperation) { op.OwnerPrivilegeRevision++ },
			"another enrollment":        func(t *testing.T, op *domain.AutomationOperation) { op.EnrollmentID++ },
			"another owner":             func(t *testing.T, op *domain.AutomationOperation) { op.OwnerID = admin(t).ID },
		}
		for name, mutate := range cases {
			t.Run(name, func(t *testing.T) {
				op := intent(u, e, "req-"+rand.Text())
				mutate(t, &op)
				_, _, err := a.Prepare(ctx, op)
				if !errors.Is(err, ports.ErrNotFound) && !errors.Is(err, domain.ErrValidation) {
					t.Fatalf("expected refusal, got %v", err)
				}
			})
		}
		// The enrolled group admits a create into it (the create action must
		// itself be enrolled, so use a separate enrollment for it).
		v := admin(t)
		ce := enrollment(t, v, key(t, v.ID, domain.MCPAutomationScope))
		ce.Actions = []domain.AutomationAction{domain.ActionMonitorCreate}
		id, err := enroller.CreateEnrollment(ctx, ce)
		must(t, err)
		ce, err = a.EnrollmentForKey(ctx, read(t, "SELECT key_id FROM automation_enrollments WHERE id=?", id))
		must(t, err)
		create := intent(v, ce, "create-1")
		create.Origin, create.Action, create.Target = domain.TransportREST, domain.ActionMonitorCreate, domain.AutomationTarget{GroupID: &group}
		_, _, err = a.Prepare(ctx, create)
		must(t, err)
		outside := intent(v, ce, "create-2")
		outside.Origin, outside.Action, outside.Target = domain.TransportREST, domain.ActionMonitorCreate, domain.AutomationTarget{GroupID: &otherGroup}
		_, _, err = a.Prepare(ctx, outside)
		refused(t, err, ports.ErrNotFound)
		exec(t, "UPDATE automation_enrollments SET created_at=?, expires_at=? WHERE id=?", now(t)-10, now(t), e.ID)
		_, _, err = a.Prepare(ctx, intent(u, e, "expired-enrollment"))
		refused(t, err, ports.ErrNotFound)
		exec(t, "UPDATE users SET active=? WHERE id=?", false, v.ID)
		_, _, err = a.Prepare(ctx, intent(v, ce, "disabled-owner"))
		refused(t, err, ports.ErrNotFound)
		if read(t, "SELECT COUNT(*) FROM automation_operations WHERE owner_id IN (?, ?)", u.ID, v.ID) != 1 {
			t.Fatal("a refused prepare stored a plan")
		}

	case "PrivilegeChangeEndsAutomation":
		u, e := enrolled(t)
		op, _, err := a.Prepare(ctx, intent(u, e, "req-1"))
		must(t, err)
		// A profile-only update changes nothing.
		profile := *u
		profile.Timezone = "Asia/Bangkok"
		must(t, users.Update(ctx, &profile))
		if read(t, "SELECT privilege_revision FROM users WHERE id=?", u.ID) != u.PrivilegeRevision ||
			state(t, op.OperationID) != string(domain.OperationPending) {
			t.Fatal("a profile update ended automation")
		}
		// Demotion bumps the revision, revokes the enrollment and invalidates the plan.
		demoted := profile
		demoted.IsAdmin = false
		must(t, users.Update(ctx, &demoted))
		after, err := users.GetByID(ctx, u.ID)
		must(t, err)
		if after.PrivilegeRevision != u.PrivilegeRevision+1 {
			t.Fatal("demotion did not bump the privilege revision")
		}
		got, err := a.Operation(ctx, u.ID, op.OperationID)
		must(t, err)
		if got.State != domain.OperationInvalidated || got.InvalidReason != domain.InvalidPrivilegeChanged || got.SettledAt == nil {
			t.Fatalf("plan survived demotion: %+v", got)
		}
		revoked, err := a.EnrollmentForKey(ctx, e.KeyID)
		must(t, err)
		if revoked.RevokedAt == nil || revoked.Revision != e.Revision+1 {
			t.Fatal("demotion left the enrollment live")
		}
		// Re-promotion bumps again and does not revive the enrollment.
		promoted := demoted
		promoted.IsAdmin = true
		must(t, users.Update(ctx, &promoted))
		if read(t, "SELECT privilege_revision FROM users WHERE id=?", u.ID) != u.PrivilegeRevision+2 {
			t.Fatal("re-promotion did not bump the privilege revision")
		}
		again := intent(u, e, "req-2")
		again.OwnerPrivilegeRevision = u.PrivilegeRevision + 2
		_, _, err = a.Prepare(ctx, again)
		refused(t, err, ports.ErrNotFound)
		// A capability flag counts too, and so does the legacy extension view
		// flag when an extension grant replacement changes it.
		flagged := promoted
		flagged.CanCreateGroups = true
		must(t, users.Update(ctx, &flagged))
		if read(t, "SELECT privilege_revision FROM users WHERE id=?", u.ID) != u.PrivilegeRevision+3 {
			t.Fatal("a capability change did not bump the privilege revision")
		}
		grants := repository.NewExtensionAccessStore(f.db)
		must(t, grants.ReplaceExtensionGrants(ctx, u.ID, u.ID,
			[]domain.ExtensionGrant{{ExtensionID: "*", Level: domain.ExtensionView}}, time.Now().UTC()))
		must(t, grants.ReplaceExtensionGrants(ctx, u.ID, u.ID,
			[]domain.ExtensionGrant{{ExtensionID: "*", Level: domain.ExtensionView}}, time.Now().UTC()))
		if read(t, "SELECT privilege_revision FROM users WHERE id=?", u.ID) != u.PrivilegeRevision+4 {
			t.Fatal("extension view flag change did not bump exactly once")
		}

	case "CancelExpireAndPrune":
		u, e := enrolled(t)
		op, _, err := a.Prepare(ctx, intent(u, e, "cancel-me"))
		must(t, err)
		refused(t, b.Cancel(ctx, admin(t).ID, op.OperationID), ports.ErrNotFound)
		must(t, b.Cancel(ctx, u.ID, op.OperationID))
		got, err := a.Operation(ctx, u.ID, op.OperationID)
		must(t, err)
		if got.State != domain.OperationCancelled || got.StateVersion != 2 || got.SettledAt == nil {
			t.Fatalf("cancel not recorded: %+v", got)
		}
		refused(t, a.Cancel(ctx, u.ID, op.OperationID), ports.ErrConflict)
		// A request ID whose plan was canceled still replays that plan.
		replayed, replay, err := b.Prepare(ctx, intent(u, e, "cancel-me"))
		must(t, err)
		if !replay || replayed.State != domain.OperationCancelled {
			t.Fatal("a canceled request started a new plan within the replay retention")
		}

		late, _, err := a.Prepare(ctx, intent(u, e, "expire-me"))
		must(t, err)
		exec(t, "UPDATE automation_operations SET expires_at=? WHERE operation_id=?", now(t)-1, late.OperationID)
		got, err = b.Operation(ctx, u.ID, late.OperationID)
		must(t, err)
		if got.State != domain.OperationExpired || state(t, late.OperationID) != string(domain.OperationPending) {
			t.Fatal("an overdue plan did not read as expired")
		}
		refused(t, b.Cancel(ctx, u.ID, late.OperationID), ports.ErrConflict)
		expired, _, err := a.Sweep(ctx)
		must(t, err)
		if expired < 1 || state(t, late.OperationID) != string(domain.OperationExpired) {
			t.Fatal("sweep did not record expiry")
		}
		if read(t, "SELECT settled_at - expires_at FROM automation_operations WHERE operation_id=?", late.OperationID) != 0 {
			t.Fatal("expiry was not recorded at the plan's own deadline")
		}
		// Past the replay retention the record is pruned and the ID starts over.
		exec(t, "UPDATE automation_operations SET replay_until=? WHERE owner_id=?", now(t)-1, u.ID)
		_, pruned, err := b.Sweep(ctx)
		must(t, err)
		if pruned < 2 || read(t, "SELECT COUNT(*) FROM automation_operations WHERE owner_id=?", u.ID) != 0 {
			t.Fatal("settled plans past retention were kept")
		}
		fresh, replay, err := a.Prepare(ctx, intent(u, e, "cancel-me"))
		must(t, err)
		if replay || fresh.OperationID == op.OperationID {
			t.Fatal("a pruned request ID replayed")
		}
		// A pending plan is never pruned, even past its replay retention.
		exec(t, "UPDATE automation_operations SET replay_until=? WHERE operation_id=?", now(t)-1, fresh.OperationID)
		_, _, err = a.Sweep(ctx)
		must(t, err)
		if state(t, fresh.OperationID) != string(domain.OperationPending) {
			t.Fatal("sweep removed a pending plan")
		}

	case "ConcurrentPrepare":
		u, e := enrolled(t)
		type result struct {
			op     domain.AutomationOperation
			replay bool
			err    error
		}
		for round := range 5 {
			request := "race-" + rand.Text()
			start := make(chan struct{})
			out := make(chan result, 2)
			for _, s := range []*repository.AutomationStore{a, b} {
				go func() {
					<-start
					op, replay, err := s.Prepare(ctx, intent(u, e, request))
					out <- result{op, replay, err}
				}()
			}
			close(start)
			x, y := <-out, <-out
			must(t, x.err)
			must(t, y.err)
			if x.op.OperationID != y.op.OperationID || x.replay == y.replay {
				t.Fatalf("round %d: concurrent prepares did not converge on one plan", round)
			}
			if read(t, "SELECT COUNT(*) FROM automation_operations WHERE owner_id=? AND request_id=?", u.ID, request) != 1 {
				t.Fatalf("round %d: duplicate plans stored", round)
			}
		}

	case "RevokeEnrollment":
		u, e := enrolled(t)
		op, _, err := a.Prepare(ctx, intent(u, e, "req-1"))
		must(t, err)
		refused(t, b.RevokeEnrollment(ctx, admin(t).ID, e.ID), ports.ErrNotFound)
		must(t, b.RevokeEnrollment(ctx, u.ID, e.ID))
		must(t, a.RevokeEnrollment(ctx, u.ID, e.ID))
		got, err := a.Operation(ctx, u.ID, op.OperationID)
		must(t, err)
		if got.State != domain.OperationInvalidated || got.InvalidReason != domain.InvalidEnrollmentRevoked {
			t.Fatalf("revocation left the plan pending: %+v", got)
		}
		revoked, err := a.EnrollmentForKey(ctx, e.KeyID)
		must(t, err)
		if revoked.RevokedAt == nil || revoked.Revision != e.Revision+1 {
			t.Fatal("repeated revocation changed the revision again or did not revoke")
		}
		_, _, err = b.Prepare(ctx, intent(u, e, "req-2"))
		refused(t, err, ports.ErrNotFound)

	case "ChallengeLifecycle":
		u, e := enrolled(t)
		op, _, err := a.Prepare(ctx, intent(u, e, "approve-1"))
		must(t, err)
		c := challenge(op, u.ID)
		issued, err := a.IssueChallenge(ctx, c)
		must(t, err)
		if issued.ExpiresAt.Unix() > now(t)+60 || issued.ExpiresAt.After(op.ExpiresAt) {
			t.Fatal("challenge outlives 60 seconds or its plan")
		}
		// Spending is single use and changes nothing about the plan.
		must(t, b.ConsumeChallenge(ctx, c))
		refused(t, a.ConsumeChallenge(ctx, c), ports.ErrNotFound)
		if state(t, op.OperationID) != string(domain.OperationPending) {
			t.Fatal("spending a challenge changed the plan")
		}
		// A new ceremony supersedes an unspent challenge.
		first, second := challenge(op, u.ID), challenge(op, u.ID)
		_, err = a.IssueChallenge(ctx, first)
		must(t, err)
		_, err = b.IssueChallenge(ctx, second)
		must(t, err)
		refused(t, a.ConsumeChallenge(ctx, first), ports.ErrNotFound)
		must(t, a.ConsumeChallenge(ctx, second))
		// An expired challenge cannot be spent and is swept.
		late := challenge(op, u.ID)
		_, err = a.IssueChallenge(ctx, late)
		must(t, err)
		exec(t, "UPDATE automation_challenges SET created_at=?, expires_at=? WHERE challenge_digest=?", now(t)-10, now(t), late.ChallengeDigest)
		refused(t, b.ConsumeChallenge(ctx, late), ports.ErrNotFound)
		_, _, err = a.Sweep(ctx)
		must(t, err)
		if read(t, "SELECT COUNT(*) FROM automation_challenges WHERE challenge_digest=?", late.ChallengeDigest) != 0 {
			t.Fatal("sweep kept an expired challenge")
		}
		// A settled plan takes no new challenge and spends no old one.
		live := challenge(op, u.ID)
		_, err = a.IssueChallenge(ctx, live)
		must(t, err)
		must(t, a.Cancel(ctx, u.ID, op.OperationID))
		_, err = a.IssueChallenge(ctx, challenge(op, u.ID))
		refused(t, err, ports.ErrConflict)
		refused(t, a.ConsumeChallenge(ctx, live), ports.ErrNotFound)
		// So does a plan invalidated by a capability change.
		next, _, err := a.Prepare(ctx, intent(u, e, "approve-2"))
		must(t, err)
		pending := challenge(next, u.ID)
		_, err = a.IssueChallenge(ctx, pending)
		must(t, err)
		changed, err := users.GetByID(ctx, u.ID)
		must(t, err)
		changed.CanCreateGroups = true
		must(t, users.Update(ctx, changed))
		refused(t, b.ConsumeChallenge(ctx, pending), ports.ErrNotFound)

	case "ChallengeBindings":
		u, e := enrolled(t)
		op, _, err := a.Prepare(ctx, intent(u, e, "bind-1"))
		must(t, err)
		other := admin(t)
		_, err = a.IssueChallenge(ctx, challenge(op, other.ID))
		refused(t, err, ports.ErrNotFound)
		wrongDigest := challenge(op, u.ID)
		wrongDigest.OperationDigest = digestOf(rand.Text())
		_, err = a.IssueChallenge(ctx, wrongDigest)
		refused(t, err, ports.ErrNotFound)
		c := challenge(op, u.ID)
		_, err = a.IssueChallenge(ctx, c)
		must(t, err)
		for name, mutate := range map[string]func(*domain.AutomationChallenge){
			"another session":   func(x *domain.AutomationChallenge) { x.SessionDigest = digestOf(rand.Text()) },
			"another challenge": func(x *domain.AutomationChallenge) { x.ChallengeDigest = digestOf(rand.Text()) },
			"another digest":    func(x *domain.AutomationChallenge) { x.OperationDigest = digestOf(rand.Text()) },
			"another owner":     func(x *domain.AutomationChallenge) { x.OwnerID = other.ID },
			"malformed":         func(x *domain.AutomationChallenge) { x.SessionDigest = "nope" },
		} {
			x := c
			mutate(&x)
			if err := b.ConsumeChallenge(ctx, x); !errors.Is(err, ports.ErrNotFound) {
				t.Fatalf("%s: expected refusal, got %v", name, err)
			}
		}
		if read(t, "SELECT COUNT(*) FROM automation_challenges WHERE challenge_digest=? AND spent_at IS NULL", c.ChallengeDigest) != 1 {
			t.Fatal("a refused attempt spent the challenge")
		}
		must(t, a.ConsumeChallenge(ctx, c))

	case "ConcurrentConsume":
		u, e := enrolled(t)
		op, _, err := a.Prepare(ctx, intent(u, e, "race-consume"))
		must(t, err)
		for round := range 5 {
			c := challenge(op, u.ID)
			_, err := a.IssueChallenge(ctx, c)
			must(t, err)
			start := make(chan struct{})
			out := make(chan error, 2)
			for _, s := range []*repository.AutomationStore{a, b} {
				go func() { <-start; out <- s.ConsumeChallenge(ctx, c) }()
			}
			close(start)
			x, y := <-out, <-out
			if (x == nil) == (y == nil) {
				t.Fatalf("round %d: expected exactly one spend, got %v and %v", round, x, y)
			}
			for _, err := range []error{x, y} {
				if err != nil && !errors.Is(err, ports.ErrNotFound) {
					t.Fatalf("round %d: unexpected error %v", round, err)
				}
			}
		}

	case "ApplyCreate":
		u, g, op, c := createPlan(t)
		def := notification(t, u.ID, true, true)
		notification(t, u.ID, false, true) // not a default
		notification(t, u.ID, true, false) // a paused default
		receipt, created, err := b.ApplyAutomationCreate(ctx, pilot, c, u.ID)
		must(t, err)
		if receipt.OperationID != op.OperationID || receipt.MonitorID == 0 || created == nil || created.ID != receipt.MonitorID {
			t.Fatalf("unexpected receipt %+v", receipt)
		}
		// The stored monitor is paused, local, in the group and owned by the owner.
		model := new(repository.MonitorModel)
		must(t, f.db.NewSelect().Model(model).Where("id = ?", receipt.MonitorID).Scan(ctx))
		m := model.ToDomain()
		if m.Active || m.Type != "http" || m.UserID != u.ID || m.GroupID == nil || *m.GroupID != g ||
			m.Interval != 120 || m.Config["url"] != "https://shop.example.com/health" || m.Config["method"] != "GET" {
			t.Fatalf("unexpected monitor %+v", m)
		}
		if read(t, "SELECT COUNT(*) FROM monitor_probe_assignments WHERE monitor_id=? AND probe_id=?", m.ID, domain.LocalProbeID) != 1 {
			t.Fatal("monitor has no local assignment")
		}
		if read(t, "SELECT COUNT(*) FROM monitor_notification WHERE monitor_id=?", m.ID) != 1 ||
			read(t, "SELECT COUNT(*) FROM monitor_notification WHERE monitor_id=? AND notification_id=?", m.ID, def) != 1 {
			t.Fatal("only the owner's active default notification should be linked")
		}
		if read(t, "SELECT COUNT(*) FROM user_permissions WHERE user_id=? AND monitor_id=?", u.ID, m.ID) != 1 {
			t.Fatal("creator grant missing")
		}
		got, err := a.Operation(ctx, u.ID, op.OperationID)
		must(t, err)
		if got.State != domain.OperationApplied || got.SettledAt == nil || got.Receipt != domain.EncodeAutomationReceipt(receipt) {
			t.Fatalf("plan not settled with its receipt: %+v", got)
		}
		if read(t, "SELECT COUNT(*) FROM automation_challenges WHERE challenge_digest=? AND spent_at IS NOT NULL", c.ChallengeDigest) != 1 {
			t.Fatal("challenge not spent")
		}
		if read(t, `SELECT COUNT(*) FROM automation_audit WHERE operation_id=? AND owner_id=? AND approver_id=?
			AND key_id=? AND result_monitor_id=? AND target_group_id=? AND digest=?`,
			op.OperationID, u.ID, u.ID, op.KeyID, m.ID, g, op.Digest) != 1 {
			t.Fatal("audit record missing or wrong")
		}
		// A lost response is answered by reading the plan; a repeat applies nothing.
		_, _, err = a.ApplyAutomationCreate(ctx, pilot, c, u.ID)
		refused(t, err, ports.ErrConflict)
		if monitorsNamed(t, op) != 1 {
			t.Fatal("a repeated approval created a second monitor")
		}
		// The audit record outlives the plan's pruning.
		exec(t, "UPDATE automation_operations SET replay_until=? WHERE id=?", now(t)-1, op.ID)
		_, _, err = a.Sweep(ctx)
		must(t, err)
		if read(t, "SELECT COUNT(*) FROM automation_audit WHERE operation_id=?", op.OperationID) != 1 {
			t.Fatal("pruning removed the audit record")
		}

	case "ApplyRefusals":
		cases := map[string]func(t *testing.T, u *domain.User, op domain.AutomationOperation, c *domain.AutomationChallenge){
			"another approver": func(t *testing.T, u *domain.User, op domain.AutomationOperation, c *domain.AutomationChallenge) {},
			"key deactivated": func(t *testing.T, u *domain.User, op domain.AutomationOperation, c *domain.AutomationChallenge) {
				exec(t, "UPDATE api_keys SET active=? WHERE id=?", false, op.KeyID)
			},
			"key narrowed": func(t *testing.T, u *domain.User, op domain.AutomationOperation, c *domain.AutomationChallenge) {
				exec(t, "UPDATE api_keys SET scopes=? WHERE id=?", `["mcp:read"]`, op.KeyID)
			},
			"key expired": func(t *testing.T, u *domain.User, op domain.AutomationOperation, c *domain.AutomationChallenge) {
				exec(t, "UPDATE api_keys SET expires_at=? WHERE id=?", time.Now().UTC().Add(-time.Minute).Truncate(time.Second), op.KeyID)
			},
			"enrollment revoked": func(t *testing.T, u *domain.User, op domain.AutomationOperation, c *domain.AutomationChallenge) {
				must(t, a.RevokeEnrollment(ctx, u.ID, op.EnrollmentID))
			},
			"capability changed": func(t *testing.T, u *domain.User, op domain.AutomationOperation, c *domain.AutomationChallenge) {
				changed, err := users.GetByID(ctx, u.ID)
				must(t, err)
				changed.CanCreateGroups = true
				must(t, users.Update(ctx, changed))
			},
			"plan expired": func(t *testing.T, u *domain.User, op domain.AutomationOperation, c *domain.AutomationChallenge) {
				exec(t, "UPDATE automation_operations SET expires_at=? WHERE id=?", now(t)-1, op.ID)
			},
			"plan canceled": func(t *testing.T, u *domain.User, op domain.AutomationOperation, c *domain.AutomationChallenge) {
				must(t, a.Cancel(ctx, u.ID, op.OperationID))
			},
			"another session": func(t *testing.T, u *domain.User, op domain.AutomationOperation, c *domain.AutomationChallenge) {
				c.SessionDigest = digestOf(rand.Text())
			},
			"challenge expired": func(t *testing.T, u *domain.User, op domain.AutomationOperation, c *domain.AutomationChallenge) {
				exec(t, "UPDATE automation_challenges SET created_at=?, expires_at=? WHERE challenge_digest=?", now(t)-10, now(t), c.ChallengeDigest)
			},
			"challenge spent": func(t *testing.T, u *domain.User, op domain.AutomationOperation, c *domain.AutomationChallenge) {
				must(t, a.ConsumeChallenge(ctx, *c))
			},
			"another plan digest": func(t *testing.T, u *domain.User, op domain.AutomationOperation, c *domain.AutomationChallenge) {
				c.OperationDigest = digestOf(rand.Text())
			},
			"owner disabled": func(t *testing.T, u *domain.User, op domain.AutomationOperation, c *domain.AutomationChallenge) {
				exec(t, "UPDATE users SET active=? WHERE id=?", false, u.ID)
			},
			"folder deleted": func(t *testing.T, u *domain.User, op domain.AutomationOperation, c *domain.AutomationChallenge) {
				exec(t, "DELETE FROM monitor_groups WHERE id=?", *op.Target.GroupID)
			},
		}
		for name, mutate := range cases {
			t.Run(name, func(t *testing.T) {
				u, _, op, c := createPlan(t)
				mutate(t, u, op, &c)
				approver := u.ID
				if name == "another approver" {
					approver = admin(t).ID
				}
				if _, _, err := a.ApplyAutomationCreate(ctx, pilot, c, approver); err == nil {
					t.Fatal("refused approval applied")
				}
				if monitorsNamed(t, op) != 0 || read(t, "SELECT COUNT(*) FROM automation_audit WHERE operation_id=?", op.OperationID) != 0 {
					t.Fatal("a refused approval left an effect")
				}
			})
		}
		t.Run("deleted folder is a validation refusal, not a storage error", func(t *testing.T) {
			u, g, op, c := createPlan(t)
			exec(t, "DELETE FROM monitor_groups WHERE id=?", g)
			_, _, err := a.ApplyAutomationCreate(ctx, pilot, c, u.ID)
			refused(t, err, domain.ErrValidation)
			if state(t, op.OperationID) != string(domain.OperationPending) {
				t.Fatal("a refused approval settled the plan")
			}
		})
		t.Run("non-admin under the pilot", func(t *testing.T) {
			u, _, op, c := createPlan(t)
			// Demotion would invalidate the plan; check the pilot gate itself.
			exec(t, "UPDATE users SET is_admin=? WHERE id=?", false, u.ID)
			if _, _, err := a.ApplyAutomationCreate(ctx, pilot, c, u.ID); err == nil {
				t.Fatal("pilot applied a non-admin's plan")
			}
			if monitorsNamed(t, op) != 0 {
				t.Fatal("pilot refusal left an effect")
			}
		})

	case "ApplyRollsBackWithoutAudit":
		u, _, op, c := createPlan(t)
		// Occupy the audit row so the final write of the commit fails.
		exec(t, `INSERT INTO automation_audit (operation_id, owner_id, approver_id, initiator_kind, key_id,
			enrollment_id, enrollment_revision, owner_privilege_revision, origin, action, digest, applied_at)
			VALUES (?, 0, 0, 'api_key', 0, 0, 0, 0, 'mcp', 'monitor.create', ?, 0)`, op.OperationID, op.Digest)
		if _, _, err := a.ApplyAutomationCreate(ctx, pilot, c, u.ID); err == nil {
			t.Fatal("apply succeeded without its audit record")
		}
		if monitorsNamed(t, op) != 0 || state(t, op.OperationID) != string(domain.OperationPending) ||
			read(t, "SELECT COUNT(*) FROM automation_challenges WHERE challenge_digest=? AND spent_at IS NULL", c.ChallengeDigest) != 1 {
			t.Fatal("a failed commit left a monitor, a settled plan or a spent challenge")
		}
		exec(t, "DELETE FROM automation_audit WHERE operation_id=?", op.OperationID)
		_, _, err := a.ApplyAutomationCreate(ctx, pilot, c, u.ID)
		must(t, err)
		if monitorsNamed(t, op) != 1 {
			t.Fatal("retry after the failure did not apply exactly once")
		}

	case "ApplyAfterDeadlock":
		u, _, op, c := createPlan(t)
		peer := f.open(t)
		must(t, loseDeadlock(t, f.db, peer, "UPDATE probes SET revision = revision", "SELECT * FROM users FOR UPDATE", func(ctx context.Context) error {
			_, _, err := repository.NewAutomationStore(peer).ApplyAutomationCreate(ctx, pilot, c, u.ID)
			return err
		}))
		if monitorsNamed(t, op) != 1 || state(t, op.OperationID) != string(domain.OperationApplied) {
			t.Fatal("the approved change was not applied exactly once")
		}

	case "ConcurrentApply":
		for round := range 3 {
			u, _, op, c := createPlan(t)
			start := make(chan struct{})
			out := make(chan error, 2)
			for _, s := range []*repository.AutomationStore{a, b} {
				go func() {
					<-start
					_, _, err := s.ApplyAutomationCreate(ctx, pilot, c, u.ID)
					out <- err
				}()
			}
			close(start)
			x, y := <-out, <-out
			if (x == nil) == (y == nil) {
				t.Fatalf("round %d: expected exactly one apply, got %v and %v", round, x, y)
			}
			if monitorsNamed(t, op) != 1 || read(t, "SELECT COUNT(*) FROM automation_audit WHERE operation_id=?", op.OperationID) != 1 {
				t.Fatalf("round %d: concurrent approvals did not commit exactly one effect", round)
			}
		}

	case "ConcurrentCancelAndApply":
		// The owner cancels in one tab while approving in another, on two
		// connection pools: exactly one wins, and a canceled plan never applies.
		applied, canceled := 0, 0
		for round := range 6 {
			u, _, op, c := createPlan(t)
			start := make(chan struct{})
			cancelErr, applyErr := make(chan error, 1), make(chan error, 1)
			go func() {
				<-start
				cancelErr <- a.Cancel(ctx, u.ID, op.OperationID)
			}()
			go func() {
				<-start
				_, _, err := b.ApplyAutomationCreate(ctx, pilot, c, u.ID)
				applyErr <- err
			}()
			close(start)
			ce, ae := <-cancelErr, <-applyErr
			if (ce == nil) == (ae == nil) {
				t.Fatalf("round %d: expected exactly one of cancel and apply to succeed, got %v and %v", round, ce, ae)
			}
			audits := read(t, "SELECT COUNT(*) FROM automation_audit WHERE operation_id=?", op.OperationID)
			if ae == nil {
				applied++
				if !errors.Is(ce, ports.ErrConflict) || state(t, op.OperationID) != string(domain.OperationApplied) ||
					monitorsNamed(t, op) != 1 || audits != 1 {
					t.Fatalf("round %d: the apply won but the plan is not applied exactly once (cancel: %v)", round, ce)
				}
			} else {
				canceled++
				if state(t, op.OperationID) != string(domain.OperationCancelled) || monitorsNamed(t, op) != 0 || audits != 0 {
					t.Fatalf("round %d: the cancel won but something was applied (apply: %v)", round, ae)
				}
			}
		}
		t.Logf("cancel won %d rounds, apply won %d", canceled, applied)

	case "EnrolledKeyLifecycle":
		u := admin(t)
		g := group(t, u.ID)
		session := digestOf("session-" + rand.Text())
		c := domain.AutomationEnrollmentChallenge{OwnerID: u.ID, SessionDigest: session, ChallengeDigest: digestOf(rand.Text())}
		issued, err := a.IssueEnrollmentChallenge(ctx, c)
		must(t, err)
		if left := issued.ExpiresAt.Unix() - now(t); left < 55 || left > 60 {
			t.Fatalf("enrollment challenge lasts %ds, want at most 60", left)
		}
		// A second ceremony in the same session replaces the unanswered one.
		superseded := c
		superseded.ChallengeDigest = digestOf(rand.Text())
		_, err = a.IssueEnrollmentChallenge(ctx, superseded)
		must(t, err)
		_, err = a.IssueEnrollmentChallenge(ctx, c)
		must(t, err)
		if read(t, "SELECT COUNT(*) FROM automation_enrollment_challenges WHERE owner_id=? AND spent_at IS NULL", u.ID) != 1 {
			t.Fatal("a new enrollment ceremony did not replace the unanswered one")
		}
		k := &domain.APIKey{UserID: u.ID, Name: "deploy bot", KeyHash: digestOf(rand.Text()), Active: true, Scopes: []string{domain.MCPAutomationScope}}
		x := domain.AutomationEnrollment{
			OwnerID: u.ID, EnrolledBy: u.ID, OwnerPrivilegeRevision: u.PrivilegeRevision,
			Actions: domain.AutomationEnrollableActions(), GroupIDs: []int64{g}, ExpiresAt: time.Unix(now(t)+3600, 0),
		}
		// Another replica answers the ceremony.
		stored, err := b.CreateEnrolledKey(ctx, c, k, x)
		must(t, err)
		if k.ID == 0 || stored.KeyID != k.ID || stored.ID == 0 || len(stored.GroupIDs) != 1 || stored.GroupIDs[0] != g ||
			len(stored.Actions) != 1 || stored.Actions[0] != domain.ActionMonitorCreate || stored.RevokedAt != nil {
			t.Fatalf("unexpected enrolled key %+v / %+v", k, stored)
		}
		if read(t, "SELECT COUNT(*) FROM api_keys WHERE id=? AND user_id=? AND last_used_at IS NULL", k.ID, u.ID) != 1 {
			t.Fatal("the enrolled key was not stored for its owner")
		}
		// The answer is spent: replaying it creates no second key.
		again := &domain.APIKey{UserID: u.ID, Name: "replay", KeyHash: digestOf(rand.Text()), Active: true, Scopes: []string{domain.MCPAutomationScope}}
		_, err = a.CreateEnrolledKey(ctx, c, again, x)
		refused(t, err, ports.ErrNotFound)
		if read(t, "SELECT COUNT(*) FROM api_keys WHERE user_id=?", u.ID) != 1 {
			t.Fatal("a replayed enrollment answer created a key")
		}
		list, err := a.ListEnrollments(ctx, u.ID)
		must(t, err)
		if len(list) != 1 || list[0].KeyName != "deploy bot" || list[0].Enrollment.ID != stored.ID || list[0].KeyLastUsedAt != nil {
			t.Fatalf("unexpected enrollment list %+v", list)
		}
		other, err := a.ListEnrollments(ctx, admin(t).ID)
		must(t, err)
		if len(other) != 0 {
			t.Fatal("an owner saw another owner's enrollments")
		}
		// Revoking keeps the row listed, and the key stays an enrolled key.
		must(t, a.RevokeEnrollment(ctx, u.ID, stored.ID))
		list, err = a.ListEnrollments(ctx, u.ID)
		must(t, err)
		if len(list) != 1 || list[0].Enrollment.RevokedAt == nil {
			t.Fatal("a revoked enrollment disappeared from the list")
		}
		// Sweep removes challenges that can no longer be answered.
		late := domain.AutomationEnrollmentChallenge{OwnerID: u.ID, SessionDigest: digestOf(rand.Text()), ChallengeDigest: digestOf(rand.Text())}
		_, err = a.IssueEnrollmentChallenge(ctx, late)
		must(t, err)
		exec(t, "UPDATE automation_enrollment_challenges SET created_at=?, expires_at=? WHERE challenge_digest=?",
			now(t)-120, now(t)-60, late.ChallengeDigest)
		_, _, err = a.Sweep(ctx)
		must(t, err)
		if read(t, "SELECT COUNT(*) FROM automation_enrollment_challenges WHERE challenge_digest=?", late.ChallengeDigest) != 0 {
			t.Fatal("sweep kept an expired enrollment challenge")
		}

	case "EnrolledKeyRefusals":
		u := admin(t)
		g := group(t, u.ID)
		fresh := func(t *testing.T, owner int64) domain.AutomationEnrollmentChallenge {
			t.Helper()
			c := domain.AutomationEnrollmentChallenge{OwnerID: owner, SessionDigest: digestOf(rand.Text()), ChallengeDigest: digestOf(rand.Text())}
			_, err := a.IssueEnrollmentChallenge(ctx, c)
			must(t, err)
			return c
		}
		newKey := func(owner int64) *domain.APIKey {
			return &domain.APIKey{UserID: owner, Name: "bot", KeyHash: digestOf(rand.Text()), Active: true, Scopes: []string{domain.MCPAutomationScope}}
		}
		plan := func(owner *domain.User) domain.AutomationEnrollment {
			return domain.AutomationEnrollment{
				OwnerID: owner.ID, EnrolledBy: owner.ID, OwnerPrivilegeRevision: owner.PrivilegeRevision,
				Actions: domain.AutomationEnrollableActions(), GroupIDs: []int64{g}, ExpiresAt: time.Unix(now(t)+3600, 0),
			}
		}
		keys := func(t *testing.T, owner int64) int64 {
			t.Helper()
			return read(t, "SELECT COUNT(*) FROM api_keys WHERE user_id=?", owner)
		}
		unspent := func(t *testing.T, c domain.AutomationEnrollmentChallenge) bool {
			t.Helper()
			return read(t, "SELECT COUNT(*) FROM automation_enrollment_challenges WHERE challenge_digest=? AND spent_at IS NULL", c.ChallengeDigest) == 1
		}
		t.Run("other session", func(t *testing.T) {
			c := fresh(t, u.ID)
			wrong := c
			wrong.SessionDigest = digestOf(rand.Text())
			_, err := b.CreateEnrolledKey(ctx, wrong, newKey(u.ID), plan(u))
			refused(t, err, ports.ErrNotFound)
			if keys(t, u.ID) != 0 || !unspent(t, c) {
				t.Fatal("a mismatched session stored a key or spent the challenge")
			}
		})
		t.Run("other owner", func(t *testing.T) {
			c := fresh(t, u.ID)
			v := admin(t)
			stolen := c
			stolen.OwnerID = v.ID
			_, err := b.CreateEnrolledKey(ctx, stolen, newKey(v.ID), plan(v))
			refused(t, err, ports.ErrNotFound)
			if keys(t, v.ID) != 0 || !unspent(t, c) {
				t.Fatal("another owner used the challenge")
			}
		})
		t.Run("stale privileges roll back", func(t *testing.T) {
			c := fresh(t, u.ID)
			x := plan(u)
			x.OwnerPrivilegeRevision++
			_, err := b.CreateEnrolledKey(ctx, c, newKey(u.ID), x)
			refused(t, err, ports.ErrNotFound)
			if keys(t, u.ID) != 0 || !unspent(t, c) {
				t.Fatal("a refused enrollment kept its key or spent the challenge")
			}
		})
		t.Run("lifetime beyond ceiling", func(t *testing.T) {
			c := fresh(t, u.ID)
			x := plan(u)
			x.ExpiresAt = time.Unix(now(t)+int64(domain.AutomationEnrollmentAgeCeiling/time.Second)+60, 0)
			_, err := b.CreateEnrolledKey(ctx, c, newKey(u.ID), x)
			refused(t, err, domain.ErrValidation)
			if keys(t, u.ID) != 0 {
				t.Fatal("an over-long enrollment stored a key")
			}
		})
		t.Run("expired challenge", func(t *testing.T) {
			c := fresh(t, u.ID)
			exec(t, "UPDATE automation_enrollment_challenges SET created_at=?, expires_at=? WHERE challenge_digest=?",
				now(t)-120, now(t)-1, c.ChallengeDigest)
			_, err := b.CreateEnrolledKey(ctx, c, newKey(u.ID), plan(u))
			refused(t, err, ports.ErrNotFound)
		})
		t.Run("key not new", func(t *testing.T) {
			c := fresh(t, u.ID)
			k := newKey(u.ID)
			k.ID = key(t, u.ID, domain.MCPAutomationScope)
			_, err := b.CreateEnrolledKey(ctx, c, k, plan(u))
			refused(t, err, domain.ErrValidation)
			used := newKey(u.ID)
			at := time.Now().UTC()
			used.LastUsedAt = &at
			_, err = b.CreateEnrolledKey(ctx, c, used, plan(u))
			refused(t, err, domain.ErrValidation)
			if !unspent(t, c) {
				t.Fatal("a refused key spent the challenge")
			}
			exec(t, "DELETE FROM api_keys WHERE id=?", k.ID)
		})
		t.Run("disabled owner", func(t *testing.T) {
			v := admin(t)
			c := fresh(t, v.ID)
			exec(t, "UPDATE users SET active=? WHERE id=?", false, v.ID)
			_, err := b.CreateEnrolledKey(ctx, c, newKey(v.ID), plan(v))
			refused(t, err, ports.ErrNotFound)
			_, err = a.IssueEnrollmentChallenge(ctx, domain.AutomationEnrollmentChallenge{
				OwnerID: v.ID, SessionDigest: digestOf(rand.Text()), ChallengeDigest: digestOf(rand.Text()),
			})
			refused(t, err, ports.ErrNotFound)
		})
		if keys(t, u.ID) != 0 {
			t.Fatal("a refused enrollment left a key behind")
		}

	case "PlanLimits":
		u, e := enrolled(t)
		prepare := func(t *testing.T, request string) (domain.AutomationOperation, error) {
			t.Helper()
			op, _, err := a.Prepare(ctx, intent(u, e, request))
			return op, err
		}
		waiting := make([]domain.AutomationOperation, 0, domain.AutomationMaxPendingPlansPerKey)
		for i := range domain.AutomationMaxPendingPlansPerKey {
			op, err := prepare(t, fmt.Sprintf("pending-%d", i))
			must(t, err)
			waiting = append(waiting, op)
		}
		_, err := prepare(t, "one-too-many")
		refused(t, err, domain.ErrAutomationPlanLimit)
		// A replay of a stored request is not a new plan and is never refused.
		replayed, replay, err := b.Prepare(ctx, intent(u, e, "pending-0"))
		must(t, err)
		if !replay || replayed.OperationID != waiting[0].OperationID {
			t.Fatal("a replay was refused or made a new plan")
		}
		// Ending a waiting plan frees a place.
		must(t, a.Cancel(ctx, u.ID, waiting[0].OperationID))
		_, err = prepare(t, "after-cancel")
		must(t, err)
		// Another key of the same owner has its own limits.
		x := enrollment(t, u, key(t, u.ID, domain.MCPAutomationScope))
		otherID, err := enroller.CreateEnrollment(ctx, x)
		must(t, err)
		other, err := a.EnrollmentForKey(ctx, read(t, "SELECT key_id FROM automation_enrollments WHERE id=?", otherID))
		must(t, err)
		_, _, err = a.Prepare(ctx, intent(u, other, "other-key"))
		must(t, err)
		// The hourly limit counts every plan made in the last hour, ended or not.
		exec(t, "UPDATE automation_operations SET state='expired', settled_at=? WHERE key_id=? AND state='pending_confirmation'", now(t), e.KeyID)
		made := read(t, "SELECT COUNT(*) FROM automation_operations WHERE key_id=?", e.KeyID)
		for i := made; i < domain.AutomationMaxPlansPerKeyPerHour; i++ {
			op, err := prepare(t, fmt.Sprintf("hourly-%d", i))
			must(t, err)
			must(t, a.Cancel(ctx, u.ID, op.OperationID))
		}
		_, err = prepare(t, "hourly-over")
		refused(t, err, domain.ErrAutomationPlanLimit)
		// An hour later the key can prepare again.
		exec(t, "UPDATE automation_operations SET created_at=created_at-3600, expires_at=expires_at-3600 WHERE key_id=?", e.KeyID)
		_, err = prepare(t, "next-hour")
		must(t, err)

	case "JournalMigration":
		journal, challenges, apply, enroll := "108_automation_journal", "109_automation_challenges", "110_automation_apply", "111_automation_enrollment_challenges"
		if f.engine == "mariadb" {
			journal, challenges, apply, enroll = "107_automation_journal", "108_automation_challenges", "109_automation_apply", "110_automation_enrollment_challenges"
		}
		_, before := enrolled(t)
		u := admin(t)
		// Down then up: the tables and the revision column come back empty.
		must(t, runEngineMigration(t, f.db, f.engine, enroll, "down"))
		// A rollback must not leave an enrolled key active for a release that
		// would hand it the older direct admin tools.
		if read(t, "SELECT COUNT(*) FROM api_keys WHERE id=? AND active=?", before.KeyID, true) != 0 {
			t.Fatal("rolling back left an enrolled key active")
		}
		must(t, runEngineMigration(t, f.db, f.engine, apply, "down"))
		must(t, runEngineMigration(t, f.db, f.engine, challenges, "down"))
		must(t, runEngineMigration(t, f.db, f.engine, journal, "down"))
		must(t, runEngineMigration(t, f.db, f.engine, journal, "up"))
		must(t, runEngineMigration(t, f.db, f.engine, challenges, "up"))
		must(t, runEngineMigration(t, f.db, f.engine, apply, "up"))
		must(t, runEngineMigration(t, f.db, f.engine, enroll, "up"))
		if read(t, "SELECT privilege_revision FROM users WHERE id=?", u.ID) != 0 ||
			read(t, "SELECT COUNT(*) FROM automation_enrollments") != 0 ||
			read(t, "SELECT COUNT(*) FROM automation_operations") != 0 ||
			read(t, "SELECT COUNT(*) FROM automation_audit") != 0 ||
			read(t, "SELECT COUNT(*) FROM automation_challenges") != 0 ||
			read(t, "SELECT COUNT(*) FROM automation_enrollment_challenges") != 0 {
			t.Fatal("migration did not restore empty automation storage")
		}
		_, e := enrolled(t)
		if e.ID == 0 {
			t.Fatal("storage unusable after re-migration")
		}
	}
}
