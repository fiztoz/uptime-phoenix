package domain

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func validAutomationIntent() AutomationOperation {
	return AutomationOperation{
		OwnerID: 7, KeyID: 11, EnrollmentID: 3, EnrollmentRevision: 1, OwnerPrivilegeRevision: 4,
		Origin: TransportMCP, Action: ActionMonitorUpdate, SchemaVersion: AutomationSchemaVersion,
		RequestID: "req-1", Target: AutomationTarget{MonitorID: 42}, Command: `{"interval":60}`,
	}
}

func TestValidateAutomationIntent(t *testing.T) {
	group := int64(5)
	zero := int64(0)
	cases := map[string]func(*AutomationOperation){
		"no owner":          func(op *AutomationOperation) { op.OwnerID = 0 },
		"no key":            func(op *AutomationOperation) { op.KeyID = 0 },
		"no enrollment":     func(op *AutomationOperation) { op.EnrollmentID = 0 },
		"no revision":       func(op *AutomationOperation) { op.EnrollmentRevision = 0 },
		"unknown origin":    func(op *AutomationOperation) { op.Origin = "browser" },
		"unknown action":    func(op *AutomationOperation) { op.Action = "monitor.*" },
		"future schema":     func(op *AutomationOperation) { op.SchemaVersion = 2 },
		"empty request":     func(op *AutomationOperation) { op.RequestID = "" },
		"long request":      func(op *AutomationOperation) { op.RequestID = strings.Repeat("r", 129) },
		"spaced request":    func(op *AutomationOperation) { op.RequestID = "req 1" },
		"no target":         func(op *AutomationOperation) { op.Target = AutomationTarget{} },
		"two targets":       func(op *AutomationOperation) { op.Target.GroupID = &group },
		"zero group":        func(op *AutomationOperation) { op.Target = AutomationTarget{GroupID: &zero} },
		"create on monitor": func(op *AutomationOperation) { op.Action = ActionMonitorCreate },
		"update on group":   func(op *AutomationOperation) { op.Target = AutomationTarget{GroupID: &group} },
		"empty command":     func(op *AutomationOperation) { op.Command = "" },
		"array command":     func(op *AutomationOperation) { op.Command = `[1]` },
		"invalid command":   func(op *AutomationOperation) { op.Command = `{"a":` },
		"oversized command": func(op *AutomationOperation) {
			op.Command = `{"a":"` + strings.Repeat("x", AutomationCommandMaxBytes) + `"}`
		},
		"negative monitor ID": func(op *AutomationOperation) { op.Target.MonitorID = -1 },
	}
	if err := ValidateAutomationIntent(validAutomationIntent()); err != nil {
		t.Fatal("valid intent refused:", err)
	}
	create := validAutomationIntent()
	create.Action, create.Target = ActionMonitorCreate, AutomationTarget{GroupID: &group}
	if err := ValidateAutomationIntent(create); err != nil {
		t.Fatal("create into a group refused:", err)
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			op := validAutomationIntent()
			mutate(&op)
			if err := ValidateAutomationIntent(op); !errors.Is(err, ErrValidation) {
				t.Fatalf("expected validation error, got %v", err)
			}
		})
	}
}

func TestValidOperationID(t *testing.T) {
	for id, want := range map[string]bool{
		"op_ABCDEFGHIJKLMNOPQRSTUVWXYZ": true,
		"op_234567ABCDEFGHIJKLMNOPQRST": true,
		"op_ABCDEFGHIJKLMNOPQRSTUVWXY":  false,
		"op_abcdefghijklmnopqrstuvwxyz": false,
		"op_ABCDEFGHIJKLMNOPQRSTUVWXY1": false,
		"xx_ABCDEFGHIJKLMNOPQRSTUVWXYZ": false,
		"":                              false,
	} {
		if ValidOperationID(id) != want {
			t.Errorf("ValidOperationID(%q) != %v", id, want)
		}
	}
}

func TestAutomationDigestsCoverEveryBinding(t *testing.T) {
	base := validAutomationIntent()
	base.OperationID = "op_ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	base.ExpiresAt = time.Unix(1_800_000_000, 0)
	intent, plan := AutomationIntentDigest(base), AutomationOperationDigest(base)
	if intent == plan || len(intent) != 64 || len(plan) != 64 {
		t.Fatal("intent and plan digests must be distinct SHA-256 hex values")
	}
	group := int64(42)
	intentChanges := map[string]func(*AutomationOperation){
		"owner":       func(op *AutomationOperation) { op.OwnerID++ },
		"key":         func(op *AutomationOperation) { op.KeyID++ },
		"enrollment":  func(op *AutomationOperation) { op.EnrollmentID++ },
		"enroll rev":  func(op *AutomationOperation) { op.EnrollmentRevision++ },
		"owner rev":   func(op *AutomationOperation) { op.OwnerPrivilegeRevision++ },
		"origin":      func(op *AutomationOperation) { op.Origin = TransportREST },
		"action":      func(op *AutomationOperation) { op.Action = ActionMonitorPause },
		"schema":      func(op *AutomationOperation) { op.SchemaVersion++ },
		"monitor":     func(op *AutomationOperation) { op.Target.MonitorID++ },
		"group alias": func(op *AutomationOperation) { op.Target = AutomationTarget{GroupID: &group} },
		"command":     func(op *AutomationOperation) { op.Command = `{"interval":61}` },
	}
	for name, mutate := range intentChanges {
		op := base
		mutate(&op)
		if AutomationIntentDigest(op) == intent || AutomationOperationDigest(op) == plan {
			t.Errorf("%s change kept a digest", name)
		}
	}
	planOnly := map[string]func(*AutomationOperation){
		"operation": func(op *AutomationOperation) { op.OperationID = "op_ZBCDEFGHIJKLMNOPQRSTUVWXYZ" },
		"expiry":    func(op *AutomationOperation) { op.ExpiresAt = op.ExpiresAt.Add(time.Second) },
	}
	for name, mutate := range planOnly {
		op := base
		mutate(&op)
		if AutomationIntentDigest(op) != intent {
			t.Errorf("%s change altered the replay identity", name)
		}
		if AutomationOperationDigest(op) == plan {
			t.Errorf("%s change kept the plan digest", name)
		}
	}
	// Neither the request ID nor storage-managed state is part of the content.
	op := base
	op.RequestID, op.State, op.StateVersion = "other", OperationCancelled, 9
	if AutomationIntentDigest(op) != intent || AutomationOperationDigest(op) != plan {
		t.Error("request ID or state changed a digest")
	}
}

func TestAutomationOperationTerminalStates(t *testing.T) {
	for _, s := range []AutomationOperationState{OperationCancelled, OperationExpired, OperationInvalidated, OperationFailedNoEffect, OperationApplied} {
		if !s.Terminal() {
			t.Errorf("%s should be terminal", s)
		}
	}
	if OperationPending.Terminal() || AutomationOperationState("executing").Terminal() {
		t.Error("pending or unknown state reported terminal")
	}
}

// TestSamePrivilegesCoversEveryFlag fails when a new boolean capability is
// added to User without deciding whether it bumps the privilege revision.
func TestSamePrivilegesCoversEveryFlag(t *testing.T) {
	notPrivileges := map[string]bool{"TOTPEnabled": true}
	typ := reflect.TypeOf(User{})
	for i := range typ.NumField() {
		f := typ.Field(i)
		if f.Type.Kind() != reflect.Bool || notPrivileges[f.Name] {
			continue
		}
		var a, b User
		reflect.ValueOf(&b).Elem().Field(i).SetBool(true)
		if SamePrivileges(&a, &b) {
			t.Errorf("changing %s does not change privileges", f.Name)
		}
	}
	a := User{Username: "a", Timezone: "UTC", TOTPEnabled: true, PrivilegeRevision: 1}
	b := User{Username: "b", Timezone: "Asia/Bangkok", PrivilegeRevision: 2}
	if !SamePrivileges(&a, &b) {
		t.Error("profile fields must not change privileges")
	}
}

func TestPilotPolicyUsesEnrollmentCeiling(t *testing.T) {
	if PilotAutomationPolicy().MaxEnrollmentAge != AutomationEnrollmentAgeCeiling || AutomationEnrollmentAgeCeiling != 30*24*time.Hour {
		t.Fatal("pilot enrollments must last at most 30 days")
	}
	if AutomationPlanLifetime != 5*time.Minute || AutomationReplayRetention != 24*time.Hour {
		t.Fatal("plan lifetime or replay retention drifted from the plan")
	}
}

func TestValidateAutomationChallenge(t *testing.T) {
	d := strings.Repeat("ab", 32)
	valid := AutomationChallenge{OwnerID: 1, OperationID: "op_ABCDEFGHIJKLMNOPQRSTUVWXYZ", OperationDigest: d, SessionDigest: d, ChallengeDigest: d}
	if err := ValidateAutomationChallenge(valid); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*AutomationChallenge){
		"owner":           func(c *AutomationChallenge) { c.OwnerID = 0 },
		"operation":       func(c *AutomationChallenge) { c.OperationID = "op_1" },
		"plan digest":     func(c *AutomationChallenge) { c.OperationDigest = strings.ToUpper(d) },
		"session digest":  func(c *AutomationChallenge) { c.SessionDigest = d[:62] },
		"challenge empty": func(c *AutomationChallenge) { c.ChallengeDigest = "" },
	} {
		c := valid
		mutate(&c)
		if err := ValidateAutomationChallenge(c); !errors.Is(err, ErrValidation) {
			t.Errorf("%s: expected validation error, got %v", name, err)
		}
	}
	if AutomationChallengeLifetime != time.Minute {
		t.Fatal("challenge lifetime drifted from the plan's 60 seconds")
	}
}

func TestValidateAutomationEnrollmentChallenge(t *testing.T) {
	a, b := strings.Repeat("ab", 32), strings.Repeat("cd", 32)
	valid := AutomationEnrollmentChallenge{OwnerID: 1, SessionDigest: a, ChallengeDigest: b}
	if err := ValidateAutomationEnrollmentChallenge(valid); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*AutomationEnrollmentChallenge){
		"owner":       func(c *AutomationEnrollmentChallenge) { c.OwnerID = 0 },
		"session":     func(c *AutomationEnrollmentChallenge) { c.SessionDigest = "" },
		"challenge":   func(c *AutomationEnrollmentChallenge) { c.ChallengeDigest = strings.ToUpper(b) },
		"same digest": func(c *AutomationEnrollmentChallenge) { c.ChallengeDigest = a },
	} {
		c := valid
		mutate(&c)
		if err := ValidateAutomationEnrollmentChallenge(c); !errors.Is(err, ErrValidation) {
			t.Errorf("%s: expected validation error, got %v", name, err)
		}
	}
	actions := AutomationEnrollableActions()
	if len(actions) != 1 || actions[0] != ActionMonitorCreate {
		t.Fatalf("this release enrolls monitor.create only, got %v", actions)
	}
	actions[0] = ActionMonitorDelete
	if AutomationEnrollableActions()[0] != ActionMonitorCreate {
		t.Fatal("callers must not be able to widen the enrollable actions")
	}
}
