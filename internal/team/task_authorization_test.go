package team

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kjelly/hufu/internal/toolpolicy"
)

func authorizationTarget(t *testing.T, family, subject, policy, destination, trace string) TaskAuthorizationTarget {
	t.Helper()
	op, err := toolpolicy.New(toolpolicy.Trace{TaskID: trace, AttemptID: trace, CallID: trace}, toolpolicy.Scope{LogicalTool: "send", Subject: subject, PolicyVersion: policy, Destination: destination, Effects: toolpolicy.Effects{Send: true}}, map[string]any{"body": "private-sentinel"}, toolpolicy.Effects{})
	if err != nil {
		t.Fatal(err)
	}
	return TaskAuthorizationTarget{family, op}
}

func checkAuthorization(t *testing.T, es *EventStore, target TaskAuthorizationTarget, want TaskAuthorizationAction) {
	t.Helper()
	got, err := es.LookupTaskAuthorization(t.Context(), target)
	if err != nil || got != want {
		t.Fatalf("lookup = %q, %v, want %q", got, err, want)
	}
}

func TestTaskAuthorizationScope(t *testing.T) {
	for _, action := range []TaskAuthorizationAction{TaskGrant, TaskRefusal} {
		t.Run(string(action), func(t *testing.T) {
			ctx, workspace := t.Context(), t.TempDir()
			es := newBorrowTestStore(t, workspace)
			const secret = "private-sentinel"
			target := authorizationTarget(t, secret, secret, secret, secret, secret)
			change := TaskAuthorizationChange{ID: secret, issuer: operatorSetting, Action: action}
			if err := es.RecordTaskAuthorization(ctx, target, change); err != nil {
				t.Fatal(err)
			}
			if err := es.Close(); err != nil {
				t.Fatal(err)
			}
			es = newBorrowTestStore(t, workspace)
			checkAuthorization(t, es, authorizationTarget(t, secret, secret, secret, secret, "other"), action)
			for _, other := range []TaskAuthorizationTarget{
				authorizationTarget(t, "other", secret, secret, secret, secret),
				authorizationTarget(t, secret, "other", secret, secret, secret),
				authorizationTarget(t, secret, secret, "other", secret, secret),
				authorizationTarget(t, secret, secret, secret, "other", secret),
			} {
				checkAuthorization(t, es, other, "")
			}
			var log bytes.Buffer
			if err := ExportEventLog(ctx, workspace, &log); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(log.String(), secret) {
				t.Fatal("raw input in journal")
			}
			var row string
			if err := es.store.DB().QueryRowContext(ctx, "SELECT scope||event_id||event_hash FROM task_authorizations").Scan(&row); err != nil || strings.Contains(row, secret) {
				t.Fatalf("unsafe index: %v", err)
			}
			other := t.TempDir()
			if n, err := ImportEventLog(ctx, other, &log); err != nil || n != 1 {
				t.Fatalf("import %d: %v", n, err)
			}
			checkAuthorization(t, newBorrowTestStore(t, other), target, "")
			if err := es.RecordTaskAuthorization(ctx, target, TaskAuthorizationChange{ID: "other", Action: TaskGrant, issuer: trustedApproval}); !errors.Is(err, ErrTaskAuthorization) {
				t.Fatalf("overwrite: %v", err)
			}
			if err := es.RebuildTaskAuthorizationIndex(ctx); err != nil {
				t.Fatal(err)
			}
			checkAuthorization(t, es, target, action)
		})
	}
}

// A symlink names the same database, so it must select the same decisions.
func TestTaskAuthorizationWorkspaceAlias(t *testing.T) {
	ctx, workspace := t.Context(), t.TempDir()
	alias := workspaceAlias(t, workspace)
	target := authorizationTarget(t, "family", "user", "policy", "dest", "trace")
	refuse := TaskAuthorizationChange{ID: "one", Action: TaskRefusal, issuer: operatorSetting}
	if err := newBorrowTestStore(t, workspace).RecordTaskAuthorization(ctx, target, refuse); err != nil {
		t.Fatal(err)
	}
	es := newBorrowTestStore(t, alias)
	checkAuthorization(t, es, target, TaskRefusal)
	grant := TaskAuthorizationChange{ID: "two", Action: TaskGrant, issuer: operatorSetting}
	if err := es.RecordTaskAuthorization(ctx, target, grant); !errors.Is(err, ErrTaskAuthorization) {
		t.Fatalf("grant over refusal through alias: %v", err)
	}
}

func workspaceAlias(t *testing.T, workspace string) string {
	t.Helper()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(workspace, alias); err != nil {
		t.Fatal(err)
	}
	return alias
}

func TestOneTimeApprovalConcurrentSpend(t *testing.T) {
	ctx, workspace := t.Context(), t.TempDir()
	a, b := newBorrowTestStore(t, workspace), newBorrowTestStore(t, workspace)
	target := authorizationTarget(t, "family", "user", "policy", "dest", "trace")
	issue := TaskAuthorizationChange{ID: "one", Action: TaskApproval, issuer: trustedApproval, Expires: time.Now().Add(time.Hour)}
	if err := a.RecordTaskAuthorization(ctx, target, issue); err != nil {
		t.Fatal(err)
	}
	spend := TaskAuthorizationChange{ID: issue.ID, Action: TaskConsumption, issuer: runtimeSpend}
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, es := range []*EventStore{a, b} {
		go func() { <-start; results <- es.RecordTaskAuthorization(ctx, target, spend) }()
	}
	close(start)
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, ErrTaskAuthorization) {
		t.Fatalf("spend outcomes: %v / %v", first, second)
	}
	for _, es := range []*EventStore{a, b} {
		if err := es.Close(); err != nil {
			t.Fatal(err)
		}
	}
	es := newBorrowTestStore(t, workspace)
	if err := es.RebuildTaskAuthorizationIndex(ctx); err != nil {
		t.Fatal(err)
	}
	checkAuthorization(t, es, target, "")
	for _, retry := range []TaskAuthorizationChange{issue, spend} {
		if err := es.RecordTaskAuthorization(ctx, target, retry); !errors.Is(err, ErrTaskAuthorization) {
			t.Fatalf("retry %s: %v", retry.Action, err)
		}
	}
	events, err := es.ReadEvents()
	if err != nil || len(events) != 2 {
		t.Fatalf("durable event count=%d: %v", len(events), err)
	}
	if got, err := decodeTaskAuthorization(events[1]); err != nil || got.Action != TaskConsumption {
		t.Fatalf("last event %q: %v", got.Action, err)
	}
}

func TestTaskAuthorizationExpiryAndRevocation(t *testing.T) {
	ctx := t.Context()
	es := newBorrowTestStore(t, t.TempDir())
	target := authorizationTarget(t, "family", "user", "policy", "dest", "trace")
	issue := TaskAuthorizationChange{ID: "approval", issuer: trustedApproval, Action: TaskApproval, Expires: time.Now().UTC().Add(time.Hour)}
	spend := TaskAuthorizationChange{ID: issue.ID, issuer: runtimeSpend, Action: TaskConsumption}
	for _, bad := range []TaskAuthorizationChange{
		{ID: "temporary refusal", issuer: operatorSetting, Action: TaskRefusal, Expires: time.Now().Add(time.Hour)},
		{ID: "untrusted", issuer: 0, Action: TaskGrant},
		{ID: "expired", issuer: operatorSetting, Action: TaskApproval, Expires: time.Now().Add(-time.Hour)},
		spend,
	} {
		if err := es.RecordTaskAuthorization(ctx, target, bad); !errors.Is(err, ErrTaskAuthorization) {
			t.Fatalf("invalid %s: %v", bad.Action, err)
		}
	}
	if err := es.RecordTaskAuthorization(ctx, TaskAuthorizationTarget{}, issue); !errors.Is(err, ErrTaskAuthorization) {
		t.Fatalf("empty scope: %v", err)
	}
	if err := es.RecordTaskAuthorization(ctx, target, issue); err != nil {
		t.Fatal(err)
	}
	checkAuthorization(t, es, target, TaskApproval)
	wrong := spend
	wrong.ID = "wrong"
	if err := es.RecordTaskAuthorization(ctx, target, wrong); !errors.Is(err, ErrTaskAuthorization) {
		t.Fatalf("wrong decision: %v", err)
	}
	if err := es.RecordTaskAuthorization(ctx, authorizationTarget(t, "other", "user", "policy", "dest", "trace"), spend); !errors.Is(err, ErrTaskAuthorization) {
		t.Fatalf("wrong scope: %v", err)
	}
	revoke := TaskAuthorizationChange{ID: issue.ID, issuer: operatorSetting, Action: TaskRevocation}
	if err := es.RecordTaskAuthorization(ctx, target, revoke); err != nil {
		t.Fatal(err)
	}
	if err := es.RebuildTaskAuthorizationIndex(ctx); err != nil {
		t.Fatal(err)
	}
	if err := es.RecordTaskAuthorization(ctx, target, spend); !errors.Is(err, ErrTaskAuthorization) {
		t.Fatalf("revoked spend: %v", err)
	}
	checkAuthorization(t, es, target, "")
	events, err := es.ReadEvents()
	if err != nil || len(events) != 2 {
		t.Fatalf("events: %d, %v", len(events), err)
	}
	if _, err := es.AppendPersisted(events[0]); !errors.Is(err, ErrTaskAuthorization) {
		t.Fatalf("generic append: %v", err)
	}
	if _, err := replayTaskAuthorizations(events[1:]); !errors.Is(err, ErrTaskAuthorization) {
		t.Fatalf("orphan revoke: %v", err)
	}
	events[1].Timestamp = issue.Expires.Format(time.RFC3339Nano)
	if _, err := replayTaskAuthorizations(events); !errors.Is(err, ErrTaskAuthorization) {
		t.Fatalf("exact expiry: %v", err)
	}
	events[1].Timestamp = issue.Expires.Add(-time.Nanosecond).Format(time.RFC3339Nano)
	if _, err := replayTaskAuthorizations(events); err != nil {
		t.Fatal(err)
	}
	events[0].Payload = bytes.Replace(events[0].Payload, []byte(`"version":1`), []byte(`"version":2`), 1)
	if err := ValidateEventPayload(events[0]); !errors.Is(err, ErrTaskAuthorization) {
		t.Fatalf("unknown version: %v", err)
	}
}

func TestTaskAuthorizationIndexIntegrity(t *testing.T) {
	ctx := t.Context()
	es := newBorrowTestStore(t, t.TempDir())
	db := es.store.DB()
	target := authorizationTarget(t, "family", "user", "policy", "dest", "trace")
	issue := TaskAuthorizationChange{ID: "one", Action: TaskApproval, issuer: trustedApproval}
	spend := TaskAuthorizationChange{ID: issue.ID, Action: TaskConsumption, issuer: runtimeSpend}
	if err := es.RecordTaskAuthorization(ctx, target, issue); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{"UPDATE task_authorizations SET event_hash='wrong'", "DELETE FROM task_authorizations"} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
		if _, err := es.LookupTaskAuthorization(ctx, target); !errors.Is(err, ErrTaskAuthorizationIndex) {
			t.Fatalf("lookup after %s: %v", stmt, err)
		}
		if err := es.RecordTaskAuthorization(ctx, target, spend); !errors.Is(err, ErrTaskAuthorizationIndex) {
			t.Fatalf("spend after %s: %v", stmt, err)
		}
		if err := es.RebuildTaskAuthorizationIndex(ctx); err != nil {
			t.Fatal(err)
		}
		checkAuthorization(t, es, target, TaskApproval)
	}
	if _, err := db.ExecContext(ctx, `CREATE TRIGGER fail_spend BEFORE UPDATE ON task_authorizations BEGIN SELECT RAISE(ABORT,'injected'); END`); err != nil {
		t.Fatal(err)
	}
	if err := es.RecordTaskAuthorization(ctx, target, spend); err == nil || !strings.Contains(err.Error(), "injected") {
		t.Fatalf("rollback: %v", err)
	}
	checkAuthorization(t, es, target, TaskApproval)
	if _, err := db.ExecContext(ctx, "UPDATE events SET hash='broken'"); err != nil {
		t.Fatal(err)
	}
	if err := es.RebuildTaskAuthorizationIndex(ctx); err == nil {
		t.Fatal("rebuilt from broken chain")
	}
	if _, err := es.LookupTaskAuthorization(ctx, target); err == nil {
		t.Fatal("trusted broken chain")
	}
}

func TestTaskAuthorizationRejectsImportedAuthority(t *testing.T) {
	ctx, workspace := t.Context(), t.TempDir()
	es := newBorrowTestStore(t, workspace)
	target := authorizationTarget(t, "family", "user", "policy", "destination", "trace")
	var forged TaskAuthorizationChange
	if err := json.Unmarshal([]byte(`{"id":"one","action":"grant","issuer":1,"source":"operator"}`), &forged); err != nil {
		t.Fatal(err)
	}
	if err := es.RecordTaskAuthorization(ctx, target, forged); !errors.Is(err, ErrTaskAuthorization) {
		t.Fatalf("untrusted issuer: %v", err)
	}
	scope, err := es.authorizationScope(target)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(taskAuthorization{Version: 1, Scope: scope, Decision: authorizationDigest("one"), Source: "operator", Reason: "explicit_setting", Action: TaskGrant})
	if err != nil {
		t.Fatal(err)
	}
	event, err := es.prepareEvent(RunEvent{Type: string(EventTaskAuthorization), Actor: "runtime", Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	if err := json.NewEncoder(&log).Encode(event); err != nil {
		t.Fatal(err)
	}
	for _, destination := range []string{workspace, workspaceAlias(t, workspace)} {
		if _, err := ImportEventLog(ctx, destination, bytes.NewReader(log.Bytes())); !errors.Is(err, ErrEventLogInvalid) {
			t.Fatalf("matching import through %s: %v", destination, err)
		}
	}
	checkAuthorization(t, es, target, "")
}
