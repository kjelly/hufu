package inspect

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/kjelly/hufu/internal/team"
	"github.com/kjelly/hufu/internal/tools"
)

func TestTraceShowsHumanVerificationStagesAndRequestIdentity(t *testing.T) {
	for _, status := range []string{"requested", "prompt_requested", "answer_rejected", "confirmed", "page_verified", "page_unresolved", "cancelled", "wait_failed"} {
		t.Run(status, func(t *testing.T) {
			payload, err := json.Marshal(tools.HumanVerificationObservation{RequestID: "human-request", URLSHA256: "page-digest", Status: status, Attempt: 2, Trigger: "explicit"})
			if err != nil {
				t.Fatal(err)
			}
			entry := eventTraceEntry(IndexedEvent{Ordinal: 7, Event: team.RunEvent{Type: string(team.EventHumanVerificationObserved), TaskID: "task-1", Attempt: 3, Payload: payload}})
			if entry.Status != status || entry.Ref.TaskID != "task-1" || entry.Ref.Attempt != 3 || !slices.Contains(entry.Refs, "human-request") || !slices.Contains(entry.Refs, "page-digest") {
				t.Fatalf("entry=%+v", entry)
			}
		})
	}
}

func TestTraceShowsCoordinatorDelegationRejection(t *testing.T) {
	payload := json.RawMessage(`{"reason_code":"coordinator_delegation_rejected","reason":"requested contract is not allowed in this phase","arguments":"contract_id=\"verify\" evidence_from=[\"4\",\"[REDACTED]\"]"}`)
	entry := eventTraceEntry(IndexedEvent{Ordinal: 7, Event: team.RunEvent{
		Type: string(team.EventPolicyDecision), RunID: "run", TaskID: team.CoordTodoID, Payload: payload,
	}})
	if entry.ReasonCode != "coordinator_delegation_rejected" || entry.DelegationRejection == nil ||
		entry.DelegationRejection.Reason != "requested contract is not allowed in this phase" ||
		entry.DelegationRejection.Arguments != `contract_id="verify" evidence_from=["4","[REDACTED]"]` {
		t.Fatalf("entry = %+v", entry)
	}
}

func TestTraceShowsProviderTerminationAndUsage(t *testing.T) {
	payload := json.RawMessage(`{"invocation_id":"provider-call","outcome":"success","finish_reason":"length","stream_diagnostics":{"wire_length":true,"wire_argument_bytes":9,"sdk_tool_calls":0},"usage":{"input_tokens":30,"output_tokens":20,"total_tokens":50,"reasoning_tokens":20}}`)
	entry := eventTraceEntry(IndexedEvent{Ordinal: 7, Event: team.RunEvent{
		Type: string(team.EventProviderInvocationSettled), TaskID: "task-1", Attempt: 3, Payload: payload,
	}})
	if entry.Ref.TaskID != "task-1" || entry.Ref.Attempt != 3 || entry.ReasonCode != "length" || entry.Status != "success" ||
		entry.ProviderInvocation == nil || entry.ProviderInvocation.InvocationID != "provider-call" ||
		entry.ProviderInvocation.StreamDiagnostics == nil || !entry.ProviderInvocation.StreamDiagnostics.WireLength || entry.ProviderInvocation.StreamDiagnostics.WireArgumentBytes != 9 ||
		entry.ProviderInvocation.Usage == nil || entry.ProviderInvocation.Usage.ReasoningTokens != 20 {
		t.Fatalf("entry = %+v", entry)
	}
}

func TestInspectTraceOrdersAnchoredEntriesAndPlacesUnanchoredLast(t *testing.T) {
	fixture := buildRunFixture(t)
	index, err := team.OpenDecisionIndex(fixture.workspace)
	if err != nil {
		t.Fatal(err)
	}
	if err := index.Append(team.DecisionIndexEntry{
		DecisionID: "decision-unanchored", RunID: fixture.runID, TaskID: fixture.taskID,
		RecordRef: team.ArtifactRef{ID: "decision-record", SHA256: "decision-digest", Path: "/private/decision"},
		IndexedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	terminalJSON, err := json.Marshal([]team.TerminalSession{{
		ID: "terminal-unanchored", RunID: fixture.runID, OwnerTaskID: fixture.taskID,
		Agent: "worker", Command: []string{"echo", "private-terminal-command"}, State: team.TerminalSessionExited,
	}})
	if err != nil {
		t.Fatal(err)
	}
	writeTerminalSessions(t, fixture.workspace, terminalJSON)

	query := InspectQuery{Workspace: fixture.workspace, RunID: fixture.runID}
	first, err := InspectTrace(t.Context(), query)
	if err != nil {
		t.Fatal(err)
	}
	second, err := InspectTrace(t.Context(), query)
	if err != nil {
		t.Fatal(err)
	}
	firstJSON, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	secondJSON, err := json.Marshal(second)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(firstJSON, secondJSON) {
		t.Fatalf("trace output is not deterministic:\n%s\n%s", firstJSON, secondJSON)
	}
	data := first.Data.(TraceData)
	seenUnanchored := false
	var lastOrdinal int64
	sources := map[string]bool{}
	for _, entry := range data.Entries {
		sources[entry.Ref.Source] = true
		if entry.Ref.ParentEventID != "" {
			t.Fatalf("trace invented a parent event: %#v", entry)
		}
		if entry.AnchorEventOrdinal == 0 {
			seenUnanchored = true
			if entry.Ref.Source != "event_store" && entry.ReasonCode != ReasonMissingAnchor {
				t.Fatalf("unanchored entry lacks reason: %#v", entry)
			}
			continue
		}
		if seenUnanchored {
			t.Fatalf("anchored entry appeared after unanchored entries: %#v", entry)
		}
		if entry.AnchorEventOrdinal < lastOrdinal {
			t.Fatalf("anchor ordinals regressed: %d after %d", entry.AnchorEventOrdinal, lastOrdinal)
		}
		lastOrdinal = entry.AnchorEventOrdinal
	}
	for _, source := range []string{"event_store", "execution_receipt", "context_manifest", "memory_manifest", "evidence_manifest", "decision_index", "terminal_projection"} {
		if !sources[source] {
			t.Fatalf("trace missing source %q: %#v", source, data.Entries)
		}
	}
	for _, forbidden := range [][]byte{[]byte("secret task output"), []byte("true --with-secret"), []byte("private-terminal-command"), []byte("/private/")} {
		if bytes.Contains(firstJSON, forbidden) {
			t.Fatalf("trace exposed %q: %s", forbidden, firstJSON)
		}
	}
}

func TestTraceSupplementalEntriesKeepZeroEventOrdinal(t *testing.T) {
	fixture := buildRunFixture(t)
	envelope, err := InspectTrace(t.Context(), InspectQuery{Workspace: fixture.workspace, RunID: fixture.runID})
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range envelope.Data.(TraceData).Entries {
		if entry.Ref.Source != "event_store" && entry.Ref.EventOrdinal != 0 {
			t.Fatalf("supplemental entry claims durable ordinal: %#v", entry)
		}
	}
}

func TestEventStatusAndReasonProjectsActionLifecycleStatus(t *testing.T) {
	tests := []struct {
		name    string
		payload team.LifecycleEventPayload
		want    string
	}{
		{name: "failed action", payload: team.LifecycleEventPayload{ActionStatus: "failure"}, want: "failure"},
		{name: "completed action", payload: team.LifecycleEventPayload{ActionStatus: "success"}, want: "success"},
		{name: "run outcome wins", payload: team.LifecycleEventPayload{Outcome: "completed", ActionStatus: "failure"}, want: "completed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payload, err := json.Marshal(tt.payload)
			if err != nil {
				t.Fatal(err)
			}
			if status, _ := eventStatusAndReason(payload); status != tt.want {
				t.Fatalf("action trace status = %q, want %q", status, tt.want)
			}
		})
	}
}

func TestEventStatusAndReasonProjectsRunCancellationCause(t *testing.T) {
	payload, err := json.Marshal(team.RunCancellationRequestedPayload{
		Status: "cancellation_requested", ReasonCode: string(team.RunCancellationGracefulTimeout),
	})
	if err != nil {
		t.Fatal(err)
	}
	status, reason := eventStatusAndReason(payload)
	if status != "cancellation_requested" || reason != string(team.RunCancellationGracefulTimeout) {
		t.Fatalf("cancellation trace metadata = status:%q reason:%q", status, reason)
	}
}
