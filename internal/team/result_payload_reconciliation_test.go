package team

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/kjelly/hufu/internal/runtimestore"
	"github.com/kjelly/hufu/internal/tools"
)

func TestReconciledPayloadOnlyRestoresAttestedSymbol(t *testing.T) {
	t.Parallel()
	const original = `{"gaps":[{"subject":"Evaluate currentReviewTokenLimit","detail":"Inspect currentReviewTokenLimit."}],"severity":2}`
	redacted := strings.ReplaceAll(original, "currentReviewTokenLimit", "[REDACTED]")
	for _, tc := range []struct {
		name, before, after string
		valid               bool
	}{
		{"same symbol at two paths", original, redacted, true},
		{"other judgment changed", original, strings.Replace(redacted, `"severity":2`, `"severity":1`, 1), false},
		{"other text removed", original, strings.Replace(redacted, "Evaluate ", "", 1), false},
		{"other symbol masked", strings.Replace(original, "Inspect currentReviewTokenLimit", "Inspect differentPublicSymbol", 1), redacted, false},
		{"symbol truncation", original, strings.Replace(redacted, "Evaluate [REDACTED]", "Evaluate current[REDACTED]", 1), false},
		{"different array length", original, `{"gaps":[],"severity":2}`, false},
		{"no change", original, original, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			symbol, paths, err := reconciledPayloadDifference([]byte(tc.before), []byte(tc.after))
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%t, error=%v", tc.valid, err)
			}
			if tc.valid && (symbol != "currentReviewTokenLimit" || !slices.Equal(paths, []string{"/gaps/0/detail", "/gaps/0/subject"})) {
				t.Fatalf("unexpected symbol or changed paths: %q %v", symbol, paths)
			}
		})
	}
}

func TestResultPayloadReconciliationProofBindsEventHeadAndAttempt(t *testing.T) {
	t.Parallel()
	plan := ResultPayloadReconciliation{
		Version: 1, TaskID: "7", Attempt: 2, RunID: "run-original", BranchID: "review", JournalHeadID: "head", JournalHeadSHA256: strings.Repeat("f", 64),
		AcceptedEventID: "accepted", CompletionEventID: "later", ReceiptSHA256: strings.Repeat("a", 64),
		AcceptedSHA256: strings.Repeat("b", 64), ProjectedSHA256: strings.Repeat("c", 64), SymbolSHA256: strings.Repeat("d", 64),
		PublicSource: ResultPayloadPublicSource{ArtifactID: "sha256-" + strings.Repeat("e", 64), Range: tools.ArtifactByteRange{Start: 10, End: 32}},
		Paths:        []string{"/gaps/0/detail", "/gaps/0/subject"},
	}
	var err error
	plan.PlanSHA256, err = plan.fingerprint()
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	base := RunEvent{TaskID: plan.TaskID, RunID: plan.RunID, BranchID: plan.BranchID, PreviousID: plan.JournalHeadID, PreviousHash: plan.JournalHeadSHA256,
		Type: string(EventTaskResultPayloadReconciled), Actor: "operator", Attempt: plan.Attempt, Payload: payload,
		IdempotencyKey: "reconcile-result-payload:" + plan.PlanSHA256}
	if _, err := decodeResultPayloadReconciliation(base); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*RunEvent){
		func(event *RunEvent) { event.Attempt++ },
		func(event *RunEvent) { event.BranchID = "unrelated" },
		func(event *RunEvent) { event.PreviousID = "new-head" },
		func(event *RunEvent) { event.PreviousHash = strings.Repeat("0", 64) },
		func(event *RunEvent) { event.IdempotencyKey = "different-proof" },
	} {
		event := base
		change(&event)
		if _, err := decodeResultPayloadReconciliation(event); err == nil {
			t.Fatal("reconciliation proof accepted a changed event identity")
		}
	}
}

func TestReconciledPayloadPatchPreservesOtherCheckpointBytes(t *testing.T) {
	t.Parallel()
	const projected = `{"text":"[REDACTED]"}`
	const accepted = `{"text":"currentReviewTokenLimit"}`
	const document = `{
  "opaque_extension" : { "source" : "\u003cunknown\u003e" },
  "tasks" : [
    {"id":"1", "typed_result":{"structured_payload":{"value":{"text":"[REDACTED]"}}}},
    {"id":"7", "typed_result":{"structured_payload":{"value" : {"text":"[REDACTED]"}, "unknown":"keep"}}}
  ],
  "updated_at" : "unchanged"
}`
	plan := &ResultPayloadReconciliation{AcceptedSHA256: sha256HexBytes([]byte(accepted)), ProjectedSHA256: sha256HexBytes([]byte(projected))}
	modified, err := patchReconciledPayload([]byte(document), "tasks", 1, plan, []byte(accepted))
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(document, `"value" : `+projected, `"value" : `+accepted, 1)
	if string(modified) != want {
		t.Fatal("reconciliation changed bytes outside the selected payload")
	}
	duplicate := strings.Replace(document, `"tasks" : [`, `"tasks":[], "tasks" : [`, 1)
	for _, invalid := range []string{duplicate, want} {
		if _, err := patchReconciledPayload([]byte(invalid), "tasks", 1, plan, []byte(accepted)); err == nil {
			t.Fatal("reconciliation accepted an ambiguous or stale checkpoint")
		}
	}
}

func TestResultPayloadReconciliationCommitsProjectionAtomically(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"verified checkpoint", "stale journal hash", "failed session write", "cached different attempt"} {
		t.Run(name, func(t *testing.T) {
			const beforeValue = `{"text":"[REDACTED]"}`
			const corrected = `{"text":"currentReviewTokenLimit"}`
			const runID = "run-payload-projection"
			ctx, workspace := t.Context(), t.TempDir()
			receipt := &ExecutionReceipt{RunID: runID, Attempt: 1, TaskID: "7", ResultPayloadSHA256: sha256HexBytes([]byte(corrected))}
			item := &TodoItem{ID: "7", Status: TaskDone, ExecutionReceipt: receipt, TypedResult: &TaskResult{StructuredPayload: &ResultPayload{
				Value: []byte(beforeValue), SHA256: receipt.ResultPayloadSHA256,
			}}}
			session := NewSession()
			session.Tasks = []*TodoItem{item}
			if err := SaveSession(workspace, session); err != nil {
				t.Fatal(err)
			}
			tree := NewSessionTree()
			cached := cloneTodoItem(item)
			if name == "cached different attempt" {
				cached.ExecutionReceipt.Attempt++
			}
			tree.Branches[tree.ActiveBranch].State.TaskPlan = []*TodoItem{cached}
			if err := SaveSessionTree(workspace, tree); err != nil {
				t.Fatal(err)
			}
			store, err := NewEventStore(workspace, runID, "session-payload-projection")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			head, err := store.AppendPersistedContext(ctx, RunEvent{Type: "projection_fixture", Actor: "operator"})
			if err != nil {
				t.Fatal(err)
			}
			digest, err := collectionDigest(receipt)
			if err != nil {
				t.Fatal(err)
			}
			plan := &ResultPayloadReconciliation{Version: 1, TaskID: item.ID, Attempt: 1, RunID: runID, BranchID: "main",
				JournalHeadID: head.ID, JournalHeadSHA256: head.Hash, AcceptedEventID: "accepted", CompletionEventID: "corrupt",
				ReceiptSHA256: digest, AcceptedSHA256: receipt.ResultPayloadSHA256, ProjectedSHA256: sha256HexBytes([]byte(beforeValue)),
				PublicSource: ResultPayloadPublicSource{ArtifactID: "sha256-" + strings.Repeat("e", 64), Range: tools.ArtifactByteRange{Start: 10, End: 32}},
				SymbolSHA256: sha256HexBytes([]byte("currentReviewTokenLimit")), Paths: []string{"/text"}}
			if name == "stale journal hash" {
				plan.JournalHeadSHA256 = strings.Repeat("0", 64)
			}
			plan.PlanSHA256, err = plan.fingerprint()
			if err != nil {
				t.Fatal(err)
			}
			before, _, err := runtimestore.GetDocument(ctx, store.store.DB(), runtimestore.DocumentSession)
			if err != nil {
				t.Fatal(err)
			}
			after, err := patchReconciledPayload(before, "tasks", 0, plan, []byte(corrected))
			if err != nil {
				t.Fatal(err)
			}
			if name == "failed session write" {
				if _, err := store.store.DB().ExecContext(ctx, `CREATE TRIGGER fail_reconciliation BEFORE UPDATE ON runtime_documents
BEGIN SELECT RAISE(ABORT, 'test projection interruption'); END`); err != nil {
					t.Fatal(err)
				}
			}
			err = appendReconciledPayloadProjection(ctx, store, plan, before, after, []byte(corrected))
			committed := name == "verified checkpoint" || name == "cached different attempt"
			if (err == nil) != committed || name == "stale journal hash" && !errors.Is(err, ErrEventHeadChanged) {
				t.Fatalf("commit=%t, err=%v", committed, err)
			}
			persisted, _, err := runtimestore.GetDocument(ctx, store.store.DB(), runtimestore.DocumentSession)
			if err != nil || committed && !bytes.Equal(persisted, after) || !committed && !bytes.Equal(persisted, before) {
				t.Fatalf("session projection does not match the transaction outcome: %v", err)
			}
			branches, err := LoadSessionTree(workspace)
			if err != nil {
				t.Fatal(err)
			}
			cachedValue := branches.Branches["main"].State.TaskPlan[0].TypedResult.StructuredPayload.Value
			if name == "verified checkpoint" && string(cachedValue) != corrected || name != "verified checkpoint" && string(cachedValue) != beforeValue {
				t.Fatal("transaction changed an unrelated cache entry or failed to update the selected cache entry")
			}
			events, err := store.ReadEvents()
			if err != nil || committed && len(events) != 2 || !committed && len(events) != 1 {
				t.Fatalf("reconciliation visibility differs from checkpoint visibility: events=%d, err=%v", len(events), err)
			}
			if committed {
				if _, err := decodeResultPayloadReconciliation(events[1]); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
