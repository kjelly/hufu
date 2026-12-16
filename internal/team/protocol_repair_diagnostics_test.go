package team

import (
	"context"
	"encoding/json/v2"
	"reflect"
	"testing"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/execution"
	"github.com/kjelly/hufu/internal/runtimestore"
)

func repairDiagnosticTurn(reason fantasy.FinishReason) scriptedTurn {
	return scriptedTurn{stream: func(context.Context, fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		return &fantasy.AgentResult{Steps: []fantasy.StepResult{{Response: fantasy.Response{
			FinishReason: reason,
			Usage:        fantasy.Usage{InputTokens: 200, OutputTokens: 100, ReasoningTokens: 90},
			Content: fantasy.ResponseContent{
				fantasy.TextContent{Text: "report ready"},
				fantasy.ReasoningContent{Text: "private reasoning"},
			},
		}}}}, nil
	}}
}

func TestProtocolRepairGenerationDiagnosticsPersist(t *testing.T) {
	t.Parallel()
	for _, resumed := range []bool{false, true} {
		t.Run(map[bool]string{false: "live", true: "resumed"}[resumed], func(t *testing.T) {
			c, id, task := toolEvidenceRepairFixture(t)
			c.repairAgentOverride = scriptWorker(repairDiagnosticTurn(fantasy.FinishReasonLength), repairDiagnosticTurn(fantasy.FinishReasonStop))
			ctx := withTestProtocolRepairInvocationContext(t.Context())
			if resumed {
				item := interruptedToolEvidenceFixture(t, c, id, task, 2)
				if _, err := c.resumeProtocolIncompleteTask(ctx, task, item); err == nil {
					t.Fatal("missing submission was accepted")
				}
			} else {
				c.workerAgentOverride = scriptWorker(observedDocumentTurn(t))
				if _, err := c.executeTask(ctx, task, id); err == nil {
					t.Fatal("missing submission was accepted")
				}
			}
			item := todoByID(t, c, id)
			history := item.ExecutionReceipt.RepairProvenance.History
			if len(history) != 2 {
				t.Fatalf("repair history count = %d", len(history))
			}
			for i, reason := range []fantasy.FinishReason{fantasy.FinishReasonLength, fantasy.FinishReasonStop} {
				d := history[i].Generation
				if d.Steps != 1 || d.FinishReason != string(reason) || d.InputTokens != 200 || d.OutputTokens != 100 || d.ReasoningTokens != 90 || d.TextBytes != len("report ready") || d.ReasoningBytes != len("private reasoning") || d.ToolCalls != 0 {
					t.Fatalf("repair %d lost its generation diagnostic: %#v", i+1, d)
				}
			}
			data, err := json.Marshal(taskTransitionPayload(item))
			if err != nil {
				t.Fatal(err)
			}
			store, err := NewEventStore(c.session.Workspace, "run-diagnostics", "session-diagnostics")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			if _, err := store.AppendPersisted(RunEvent{Type: string(EventTaskCreated), TaskID: id, Actor: "worker", Payload: data}); err != nil {
				t.Fatal(err)
			}
			events, err := store.ReadEvents()
			if err != nil {
				t.Fatal(err)
			}
			replayed := ReduceToTodoList(events)
			if len(replayed) != 1 || !reflect.DeepEqual(replayed[0].ExecutionReceipt.RepairProvenance.History, history) {
				t.Fatal("canonical task replay lost repair diagnostics")
			}
			session := NewSession()
			session.Tasks = []*TodoItem{item}
			if err := SaveSession(c.session.Workspace, session); err != nil {
				t.Fatal(err)
			}
			loaded, exists, err := LoadSessionReadOnly(c.session.Workspace)
			if err != nil || !exists || loaded == nil || len(loaded.Tasks) != 1 {
				t.Fatalf("diagnostic checkpoint cannot reload: exists=%v err=%v", exists, err)
			}
			if !reflect.DeepEqual(loaded.Tasks[0].ExecutionReceipt.RepairProvenance.History, history) {
				t.Fatal("checkpoint redaction changed diagnostic counters")
			}
		})
	}
}

func TestRepairGenerationDiagnosticLoadsLegacyRedaction(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{`90`, `"[REDACTED]"`, `"invalid"`} {
		t.Run(raw, func(t *testing.T) {
			var diagnostic RepairGenerationDiagnostic
			err := json.Unmarshal([]byte(`{"steps":1,"finish_reason":"length","output_tokens":24576,"reasoning_tokens":`+raw+`}`), &diagnostic)
			if raw == `"invalid"` {
				if err == nil {
					t.Fatal("invalid telemetry string was accepted")
				}
				return
			}
			want := int64(90)
			if raw == `"[REDACTED]"` {
				want = 0
			}
			if err != nil || diagnostic.ReasoningTokens != want || diagnostic.OutputTokens != 24576 || diagnostic.Steps != 1 || diagnostic.FinishReason != "length" {
				t.Fatalf("legacy diagnostic changed available evidence: %+v err=%v", diagnostic, err)
			}
			workspace := t.TempDir()
			putRuntimeDocument(t, workspace, runtimestore.DocumentSession, []byte(`{"tasks":[{"id":"1","execution_receipt":{"repair_provenance":{"history":[{"generation":{"steps":1,"reasoning_tokens":`+raw+`}}]}}}]}`))
			loaded, exists, err := LoadSessionReadOnly(workspace)
			if err != nil || !exists || loaded == nil || len(loaded.Tasks) != 1 {
				t.Fatalf("legacy diagnostic blocked session recovery: exists=%v err=%v", exists, err)
			}
			if got := loaded.Tasks[0].ExecutionReceipt.RepairProvenance.History[0].Generation; got.ReasoningTokens != want || got.Steps != 1 {
				t.Fatalf("nested legacy diagnostic = %+v", got)
			}
		})
	}
}

func TestProtocolRepairGenerationDiagnosticAvailability(t *testing.T) {
	t.Parallel()
	for _, steps := range [][]fantasy.StepResult{nil, {{}}} {
		d := protocolRepairGenerationDiagnostic(steps)
		if d.Steps != len(steps) || (d.FinishReason == "unknown") != (len(steps) > 0) {
			t.Fatalf("missing generation and unknown termination were conflated: %#v", d)
		}
	}
}

func TestProtocolRepairAfterTruncationReasoning(t *testing.T) {
	t.Parallel()
	c := newTestCoordinator(t)
	def := c.session.Agents["worker"]
	target := execution.ExecutionTarget{Backend: "ollama", Model: "test"}
	def.ReasoningEffortByModel = map[string]string{target.String(): "low"}
	capped := RepairAttemptProvenance{FailureReason: RepairFailureNoToolCall, Generation: RepairGenerationDiagnostic{FinishReason: "length", OutputTokens: 16384, ReasoningBytes: 241}}
	for _, tc := range []struct {
		name   string
		change func(*RepairAttemptProvenance)
		want   string
	}{
		{"reasoning only", func(*RepairAttemptProvenance) {}, "none"},
		{"text", func(a *RepairAttemptProvenance) { a.Generation.TextBytes = 1 }, "low"},
		{"schema", func(a *RepairAttemptProvenance) { a.FailureReason = RepairFailureInvalidSchema }, "low"},
		{"stop", func(a *RepairAttemptProvenance) { a.Generation.FinishReason = "stop" }, "low"},
		{"unknown", func(a *RepairAttemptProvenance) { a.Generation.ReasoningBytes = 0 }, "low"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			last := capped
			tc.change(&last)
			retry := c.repairGenerationDef(def, target, nil, []RepairAttemptProvenance{last})
			if c.effectiveReasoningEffort(retry, target) != tc.want || c.effectiveReasoningEffort(def, target) != "low" || retry.Generation.MaxTokens != def.Generation.MaxTokens {
				t.Fatal("incorrect effort, changed worker policy or changed output limit")
			}
		})
	}
}

func TestFirstRepairReasoningFromWorkerReceipt(t *testing.T) {
	t.Parallel()
	c := newTestCoordinator(t)
	target := execution.ExecutionTarget{Backend: "ollama", Model: "test"}
	c.session.Config.Generation.ReasoningEffort = ""
	for _, tc := range []struct {
		name, effort, want string
		change             func(*ExecutionReceipt)
	}{
		{"confirmed", "low", "none", nil},
		{"unconfigured", "", "", nil},
		{"disabled", "none", "none", nil},
		{"legacy", "medium", "medium", func(r *ExecutionReceipt) { r.WorkReasoningOnlyLimit = false }},
		{"unconfirmed", "low", "low", func(r *ExecutionReceipt) { r.WorkEmptyOutputLimit = false }},
		{"schema", "high", "high", func(r *ExecutionReceipt) { r.WorkSubmissionFailure = RepairFailureInvalidSchema }},
		{"operator", "low", "low", func(r *ExecutionReceipt) {
			r.RepairProvenance = &RepairProvenance{OperatorGrants: []ResultRepairGrant{{RunID: "grant"}}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			def := cloneAgentDef(c.session.Agents["worker"])
			def.Generation.ReasoningEffort = tc.effort
			receipt := ExecutionReceipt{WorkEmptyOutputLimit: true, WorkReasoningOnlyLimit: true}
			if tc.change != nil {
				tc.change(&receipt)
			}
			data, err := json.Marshal(receipt)
			if err != nil {
				t.Fatal(err)
			}
			var restored ExecutionReceipt
			if err := json.Unmarshal(data, &restored); err != nil {
				t.Fatal(err)
			}
			repair := c.repairGenerationDef(def, target, &restored, nil)
			if got := c.effectiveReasoningEffort(repair, target); got != tc.want || c.effectiveReasoningEffort(def, target) != tc.effort {
				t.Fatalf("repair effort %q, want %q, worker effort %q", got, tc.want, c.effectiveReasoningEffort(def, target))
			}
		})
	}
}
