package repository_test

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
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
			for _, name := range []string{
				"EnrollmentInvariants", "PrepareAndReplay", "PrepareNeedsLiveEnrollment",
				"PrivilegeChangeEndsAutomation", "CancelExpireAndPrune", "ConcurrentPrepare",
				"RevokeEnrollment", "ChallengeLifecycle", "ChallengeBindings", "ConcurrentConsume",
				"JournalMigration",
			} {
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
		id, err := enroller.CreateEnrollment(ctx, enrollment(t, u, key(t, u.ID, "mcp")))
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
	state := func(t *testing.T, operationID string) string {
		t.Helper()
		var s string
		must(t, f.db.NewRaw("SELECT state FROM automation_operations WHERE operation_id=?", operationID).Scan(ctx, &s))
		return s
	}

	switch scenario {
	case "EnrollmentInvariants":
		u := admin(t)
		keyID := key(t, u.ID, "mcp")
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
		_, err = a.EnrollmentForKey(ctx, key(t, u.ID, "mcp"))
		refused(t, err, ports.ErrNotFound)
		// A key enrolls once; a second enrollment is a conflict, not a widening.
		_, err = enroller.CreateEnrollment(ctx, e)
		refused(t, err, ports.ErrConflict)

		other := admin(t)
		cases := map[string]func(*testing.T, *domain.AutomationEnrollment){
			"another owner's key":  func(t *testing.T, x *domain.AutomationEnrollment) { x.KeyID = key(t, other.ID, "mcp") },
			"enrolled for someone": func(t *testing.T, x *domain.AutomationEnrollment) { x.EnrolledBy = other.ID },
			"stale privileges":     func(t *testing.T, x *domain.AutomationEnrollment) { x.OwnerPrivilegeRevision++ },
			"read-only key":        func(t *testing.T, x *domain.AutomationEnrollment) { x.KeyID = key(t, u.ID, "mcp:read", "read") },
			"inactive key": func(t *testing.T, x *domain.AutomationEnrollment) {
				exec(t, "UPDATE api_keys SET active=? WHERE id=?", false, x.KeyID)
			},
			"previously used key": func(t *testing.T, x *domain.AutomationEnrollment) {
				x.KeyID = key(t, u.ID, "write")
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
				*x = enrollment(t, d, key(t, d.ID, "mcp"))
				exec(t, "UPDATE users SET active=? WHERE id=?", false, d.ID)
			},
		}
		for name, mutate := range cases {
			t.Run(name, func(t *testing.T) {
				x := enrollment(t, u, key(t, u.ID, "mcp"))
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
		ce := enrollment(t, v, key(t, v.ID, "write"))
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

	case "JournalMigration":
		journal, challenges := "108_automation_journal", "109_automation_challenges"
		if f.engine == "mariadb" {
			journal, challenges = "107_automation_journal", "108_automation_challenges"
		}
		u := admin(t)
		// Down then up: the tables and the revision column come back empty.
		must(t, runEngineMigration(t, f.db, f.engine, challenges, "down"))
		must(t, runEngineMigration(t, f.db, f.engine, journal, "down"))
		must(t, runEngineMigration(t, f.db, f.engine, journal, "up"))
		must(t, runEngineMigration(t, f.db, f.engine, challenges, "up"))
		if read(t, "SELECT privilege_revision FROM users WHERE id=?", u.ID) != 0 ||
			read(t, "SELECT COUNT(*) FROM automation_enrollments") != 0 ||
			read(t, "SELECT COUNT(*) FROM automation_operations") != 0 ||
			read(t, "SELECT COUNT(*) FROM automation_challenges") != 0 {
			t.Fatal("migration did not restore empty automation storage")
		}
		_, e := enrolled(t)
		if e.ID == 0 {
			t.Fatal("storage unusable after re-migration")
		}
	}
}
