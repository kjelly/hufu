package team

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/kjelly/hufu/internal/tools"
	"github.com/kjelly/hufu/internal/utils"
)

func TestAcceptedPayloadHashSurvivesLaterSourceIdentifierDiscovery(t *testing.T) {
	t.Parallel()
	compiled, ref := compiledReviewContract(t, true)
	payload, err := validateStructuredResultPayload(compiled, ref, []byte(`{"verdict":"approve","findings":[{"summary":"DOCUMENT_API_KEY, defaultMaxReviewInputTokens, (defaultMaxReviewInputTokens), “defaultMaxReviewInputTokens” and **defaultMaxReviewInputTokens** are documented source spellings"},{"summary":"Public path references /etc/secrets, (../review-output), “~/workspace”, (./scratch-output) and (/etc/secrets)"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	result := &TaskResult{TaskID: "1", Agent: "worker", Status: TaskResultStatusSuccess, Summary: "review complete", Source: "submitted", StructuredPayload: payload}
	item := &TodoItem{ID: "1", Agent: "worker", Status: TaskDone, TypedResult: result}
	keyBefore := taskTransitionEventKey(item)
	workspace := t.TempDir()
	session := NewSession()
	session.Tasks = []*TodoItem{item}
	if err := SaveSession(workspace, session); err != nil {
		t.Fatal(err)
	}
	// Later source/model text resembles an assignment but its value names a
	// public environment variable. It must not become a process-wide secret.
	utils.RedactSecrets("api_key: DOCUMENT_API_KEY")
	utils.RedactSecrets("api_key: `DOCUMENT_API_KEY`")
	const identifier = "defaultMaxReviewInputTokens"
	for _, suffix := range []string{"", ".", "...", "…", ";", ":", ")", "。", "!", "?"} {
		for _, token := range []string{
			identifier + suffix,
			"`" + identifier + "`" + suffix,
			"`" + identifier + suffix + "`.",
			"(" + identifier + ")" + suffix,
			"“" + identifier + "”" + suffix,
			"**" + identifier + "**" + suffix,
			"“(`" + identifier + suffix + "`)”" + suffix,
		} {
			utils.RedactSecrets("api_key: " + token)
		}
	}
	for _, path := range []string{"/etc/secrets", "../review-output", "~/workspace", "./scratch-output"} {
		for _, token := range []string{path + ".", "(" + path + ").", "“`" + path + "`”。"} {
			utils.RedactSecrets("api_key: " + token)
		}
	}
	utils.RedactSecrets("Missing credential: fail-closed before any network call")
	if keyAfter := taskTransitionEventKey(item); keyAfter != keyBefore {
		t.Fatalf("unchanged task acquired a different event idempotency key: %q != %q", keyAfter, keyBefore)
	}
	assertPayload := func(got *ResultPayload) {
		t.Helper()
		if got == nil || got.SHA256 != payload.SHA256 {
			t.Fatalf("accepted payload changed after source discovery: %#v", got)
		}
		value, err := decodeResultContractJSON(got.Value)
		if err != nil {
			t.Fatal(err)
		}
		canonical, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if string(canonical) != string(payload.Value) {
			t.Fatal("accepted payload content changed after source discovery")
		}
		sum := sha256.Sum256(canonical)
		if hex.EncodeToString(sum[:]) != got.SHA256 {
			t.Fatal("persisted payload no longer matches its hash")
		}
	}
	if err := SaveSession(workspace, session); err != nil {
		t.Fatal(err)
	}
	loaded := LoadSession(workspace)
	if loaded == nil || len(loaded.Tasks) != 1 {
		t.Fatalf("reload: session=%#v", loaded)
	}
	assertPayload(loaded.Tasks[0].TypedResult.StructuredPayload)

	store, err := NewEventStore(workspace, "run-source-discovery", "session-source-discovery")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	encoded, err := json.Marshal(map[string]any{"typed_result": result})
	if err != nil {
		t.Fatal(err)
	}
	persisted, err := store.AppendPersistedContext(t.Context(), RunEvent{Type: "payload_hash_probe", Actor: "worker", Payload: encoded})
	if err != nil {
		t.Fatal(err)
	}
	var event struct {
		Result TaskResult `json:"typed_result"`
	}
	if err := json.Unmarshal(persisted.Payload, &event); err != nil {
		t.Fatal(err)
	}
	assertPayload(event.Result.StructuredPayload)
	if err := store.VerifyHashChain(); err != nil {
		t.Fatal(err)
	}

	journal, err := openTaskJournal(workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = journal.Close() }()
	c := &Coordinator{taskTracker: NewTaskTracker(), journal: journal, executionRunID: "run-source-discovery"}
	tracked := c.taskTracker.TodoList().AddBatch([]TodoSpec{{Agent: "worker", Desc: "review"}})[0]
	tracked.Status, tracked.TypedResult = TaskDone, result
	c.recordTerminalTypedTaskResult(tracked.ID)
	data, err := readTaskJournalLog(workspace)
	if err != nil {
		t.Fatal(err)
	}
	var record journalRecord
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	if record.TypedResult == nil {
		t.Fatal("journal omitted the typed result")
	}
	assertPayload(record.TypedResult.StructuredPayload)
	if strings.Contains(string(data), "[REDACTED]") {
		t.Fatal("source identifier was redacted in the journal")
	}
}

func TestCompletedTaskWriteRejectsNewRedactionOfAcceptedPayload(t *testing.T) {
	t.Parallel()
	const credential = "LateJournalCredential9274!"
	for _, tc := range []struct {
		name, claim string
		maskDigest  bool
	}{
		{"learned credential in claims", "Observed " + credential + " in the input", false},
		{"registered value equals receipt digest", "Reviewed the immutable assignment", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			compiled, ref := compiledReviewContract(t, true)
			raw, err := json.Marshal(map[string]any{
				"verdict": "approve", "findings": []map[string]string{{"summary": tc.claim}},
			})
			if err != nil {
				t.Fatal(err)
			}
			payload, err := validateStructuredResultPayload(compiled, ref, raw)
			if err != nil {
				t.Fatal(err)
			}
			result := &TaskResult{TaskID: "1", Agent: "worker", Status: TaskResultStatusSuccess, Summary: "review complete", Source: "submitted", StructuredPayload: payload}
			data, err := json.Marshal(map[string]any{
				"id": "1", "status": TaskDone, "typed_result": result,
				"execution_receipt": ExecutionReceipt{ResultPayloadSHA256: payload.SHA256},
			})
			if err != nil {
				t.Fatal(err)
			}
			store, err := NewEventStore(t.TempDir(), "run-result-digest", "session-result-digest")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			event := RunEvent{Type: string(EventTaskCompleted), TaskID: "1", Actor: "worker", Payload: data}
			original, err := store.AppendPersistedContext(t.Context(), event)
			if err != nil {
				t.Fatal(err)
			}
			if tc.maskDigest {
				registry := tools.NewSecretRegistry()
				if err := registry.Register(tools.SecretRef{Name: "test.receipt", Source: "fixture", ExactValue: payload.SHA256}); err != nil {
					t.Fatal(err)
				}
				utils.RegisterSecretRedactor(registry)
			} else {
				utils.RedactSecrets("api_key: " + credential)
			}
			if _, err := store.AppendPersistedContext(t.Context(), event); err == nil {
				t.Fatal("published a completion whose accepted claims or digest changed during redaction")
			}
			events, err := store.ReadEvents()
			if err != nil || len(events) != 1 || events[0].Hash != original.Hash {
				t.Fatalf("failed append changed durable completion: events=%d, err=%v", len(events), err)
			}
			if err := store.VerifyHashChain(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
