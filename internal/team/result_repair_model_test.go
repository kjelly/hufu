package team

import (
	"context"
	"testing"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/execution"
)

func TestResultRepairModelRequiresOriginalAndCurrentLLMAdmission(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"accepted", "unknown", "bare", "missing_original", "missing_current", "agent_backend"} {
		t.Run(mode, func(t *testing.T) {
			policy := &ExecutionPolicySnapshot{
				ModelRoutes: []ExecutionModelRouteSnapshot{{Model: "provider/submitter", Backend: "provider"}},
				Backends:    []ExecutionBackendPolicySnapshot{{Backend: "provider", Kind: string(execution.BackendKindLLM)}},
			}
			frozen, current := cloneExecutionPolicySnapshot(policy), cloneExecutionPolicySnapshot(policy)
			model := "provider/submitter"
			switch mode {
			case "unknown":
				model = "provider/other"
			case "bare":
				model = "submitter"
			case "missing_original":
				frozen.ModelRoutes = nil
			case "missing_current":
				current.ModelRoutes = nil
			case "agent_backend":
				frozen.Backends[0].Kind = string(execution.BackendKindAgent)
			}
			target, err := admittedResultRepairTarget(frozen, current, model)
			if (err == nil) != (mode == "accepted") {
				t.Fatalf("repair model %s target=%+v error=%v", mode, target, err)
			}
			if mode == "accepted" && target.String() != model {
				t.Fatal("repair silently retargeted the admitted model")
			}
		})
	}
}

func TestAutomaticRepairAdmission(t *testing.T) {
	t.Parallel()
	const model = "provider/submitter"
	original := execution.ExecutionTarget{Backend: "provider", Model: "worker"}
	policy := &ExecutionPolicySnapshot{ResultRepairFallbackModel: model, ModelRoutes: []ExecutionModelRouteSnapshot{{Model: model, Backend: "provider"}}, Backends: []ExecutionBackendPolicySnapshot{{Backend: "provider", Kind: string(execution.BackendKindLLM)}}}
	for _, mode := range []string{"allowed", "missing", "changed", "same", "unavailable", "no_journal"} {
		t.Run(mode, func(t *testing.T) {
			frozen, current := cloneExecutionPolicySnapshot(policy), cloneExecutionPolicySnapshot(policy)
			worker := original
			switch mode {
			case "missing":
				frozen.ResultRepairFallbackModel = ""
			case "changed":
				current.ResultRepairFallbackModel = "provider/other"
			case "same":
				worker.Model = "submitter"
			case "unavailable":
				current.ModelRoutes = nil
			case "no_journal":
				frozen = nil
			}
			target, ok := admittedAutomaticRepair(frozen, current, worker)
			if ok != (mode == "allowed") || ok && target.String() != model {
				t.Fatalf("target %v admitted %v", target, ok)
			}
		})
	}
}

func TestRepeatedEmptyOutputLimit(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"live", "resumed", "missing", "partial", "unparsed", "text", "incomplete", "wire_error", "sdk_call", "different_finish"} {
		t.Run(mode, func(t *testing.T) {
			c, id, task := toolEvidenceRepairFixture(t)
			c.session.Agents["worker"].MaxSteps = 2 // read and terminal generation, then result-only repair
			empty := func(ctx context.Context, change bool) fantasy.StepResult {
				s := &agent.StreamDiagnostics{WireEvents: 2, WireDone: true, WireLength: true, WireReasoningBytes: 42}
				if change {
					switch mode {
					case "missing":
						s = nil
					case "partial":
						s.WireToolFragments = 1
					case "unparsed":
						s.WireUnparsed = 1
					case "text":
						s.WireTextBytes = 1
					case "incomplete":
						s.WireDone = false
					case "wire_error":
						s.WireErrors = 1
					case "sdk_call":
						s.SDKToolCalls = 1
					case "different_finish":
						s.WireLength = false
					}
				}
				observeOutputLimit(ctx, agent.ProviderInvocationResult{StreamDiagnostics: s, FinishReason: fantasy.FinishReasonLength, Outcome: agent.ProviderInvocationSuccess})
				return fantasy.StepResult{Response: fantasy.Response{FinishReason: fantasy.FinishReasonLength}}
			}
			worker := observedDocumentTurn(t)
			observe := worker.stream
			worker.stream = func(ctx context.Context, call fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
				result, err := observe(ctx, call)
				if err != nil {
					return nil, err
				}
				result.Steps = append(result.Steps, empty(ctx, false))
				result.Response = result.Steps[len(result.Steps)-1].Response
				return result, err
			}
			repairs := scriptWorker(scriptedTurn{stream: func(ctx context.Context, _ fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
				return &fantasy.AgentResult{Steps: []fantasy.StepResult{empty(ctx, true)}}, nil
			}}, submitEvidenceRepairTurn(t, c, id))
			work := scriptWorker(worker)
			c.workerAgentOverride, c.repairAgentOverride = work, repairs
			ctx := context.WithValue(withTestProtocolRepairInvocationContext(t.Context()), taskTranscriptKey{}, &taskTranscript{todoID: "parent-task"})
			var err error
			if mode == "resumed" {
				item := interruptedToolEvidenceFixture(t, c, id, task, 1)
				item.ExecutionReceipt.WorkEmptyOutputLimit = true
				if e := c.setAttemptReceipt(id, item.ExecutionReceipt); e != nil {
					t.Fatal(e)
				}
				_, err = c.resumeProtocolIncompleteTask(ctx, task, item)
			} else {
				_, err = c.executeTask(ctx, task, id)
			}
			item := todoByID(t, c, id)
			if mode == "live" || mode == "resumed" {
				if err == nil || repairs.Calls() != 1 || item.Status != TaskBlocked || work.Calls() > 1 {
					t.Fatalf("status %v calls %d, err %v", item.Status, repairs.Calls(), err)
				}
				h := protocolRepairHistory(item.ExecutionReceipt)
				if len(h) != 1 || h[0].RetryDecision != stopEmptyLimit || taskProtocolRepairAttemptLimit(item) != 1 || validateResultRepairTarget(item) != nil {
					t.Fatalf("repair no longer recoverable: %v", validateResultRepairTarget(item))
				}
			} else if err != nil || repairs.Calls() != 2 || item.Status != TaskDone {
				t.Fatalf("inconclusive telemetry changed retries: %v", err)
			}
		})
	}
}

func TestReservedFallbackDoesNotReplay(t *testing.T) {
	t.Parallel()
	c, id, task := toolEvidenceRepairFixture(t)
	item := interruptedToolEvidenceFixture(t, c, id, task, 1)
	history := []RepairAttemptProvenance{{Attempt: 1, EmptyOutputLimit: true, RetryDecision: switchEmptyLimit, FailureReason: RepairFailureNoToolCall}}
	if err := c.reserveEmptyLimitFallback(item, "worker", "ollama/other", history); err != nil {
		t.Fatal(err)
	}
	reserved := todoByID(t, c, id)
	repair := scriptWorker(textTurn("must not run"))
	c.repairAgentOverride = repair
	if _, err := c.resumeProtocolIncompleteTask(t.Context(), task, reserved); err == nil || repair.Calls() != 0 {
		t.Fatal("replayed reserved fallback")
	}
	p := reserved.ExecutionReceipt.RepairProvenance
	if !p.History[1].FallbackReserved || p.RepairAttempts != 2 || p.History[1].Model != "ollama/other" {
		t.Fatal("missing reservation")
	}
	p.History[1].FailureReason = RepairFailureInvalidSchema
	if taskProtocolRepairAttemptLimit(reserved) != 2 {
		t.Fatal("schema rejection granted a third turn")
	}
}

func TestFallbackSubmissionSurvivesRestart(t *testing.T) {
	t.Parallel()
	c, id, task := toolEvidenceRepairFixture(t)
	item := interruptedToolEvidenceFixture(t, c, id, task, 1)
	receipt := cloneExecutionReceipt(item.ExecutionReceipt)
	receipt.WorkEmptyOutputLimit = true
	receipt.ExecutionTarget = execution.ExecutionTarget{Backend: "ollama", Model: "worker"}
	if err := c.setAttemptReceipt(id, &receipt); err != nil {
		t.Fatal(err)
	}
	history := []RepairAttemptProvenance{{Attempt: 1, Model: "ollama/worker", EmptyOutputLimit: true, RetryDecision: switchEmptyLimit, FailureReason: RepairFailureNoToolCall}}
	if err := c.reserveEmptyLimitFallback(todoByID(t, c, id), "worker", "ollama/fallback", history); err != nil {
		t.Fatal(err)
	}
	item = todoByID(t, c, id)
	transcript, err := c.restoreProtocolRepairToolEvidence(t.Context(), item)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := validateStructuredResultPayload(c.session.ResultContracts[item.ResultContract.ID], *item.ResultContract, []byte(evidenceTestPayload), transcript.evidenceRecords())
	if err != nil {
		t.Fatal(err)
	}
	item.TypedResult = &TaskResult{TaskID: id, Attempt: 1, StructuredPayload: payload, Agent: "worker", Source: "submitted", Status: TaskResultStatusSuccess, Summary: "captured before interruption"}
	store, err := NewEventStore(c.session.Workspace, "run-before", "session-before")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendPersisted(RunEvent{Type: string(EventTaskCreated), TaskID: id, Actor: "worker", Payload: mustProjectionJSON(t, item)}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenEventStoreReadOnly(c.session.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	events, err := reopened.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	restored := ReduceToSessionData(events)
	next := newTestCoordinator(t)
	next.session = cloneSession(c.session, c.session.Workspace)
	next.SetSessionData(restored)
	repair := scriptWorker(textTurn("unexpected replay"))
	next.repairAgentOverride = repair
	var completed StatusEvent
	next.reportStatus = func(e StatusEvent) {
		if e.Type == "done" {
			completed = e
		}
	}
	replay := todoByID(t, next, id)
	if _, err := next.resumeProtocolIncompleteTask(t.Context(), task, replay); err != nil {
		t.Fatal(err)
	}
	accepted := todoByID(t, next, id)
	p := accepted.ExecutionReceipt.RepairProvenance
	if repair.Calls() != 0 || accepted.Status != TaskDone || p.RepairAttempts != 2 || len(p.History) != 2 || !p.History[1].Success || p.History[1].FallbackReserved || completed.RepairModel != "ollama/fallback" || accepted.ExecutionReceipt.ExecutionTarget != receipt.ExecutionTarget {
		t.Fatalf("restart changed submission: status %s, attempts %d, model %s", accepted.Status, p.RepairAttempts, completed.RepairModel)
	}
}

func TestWorkerLimitUsesLastSettlement(t *testing.T) {
	t.Parallel()
	var observation outputLimitObservation
	ctx := observation.bind(t.Context())
	steps := []fantasy.StepResult{{Response: fantasy.Response{FinishReason: fantasy.FinishReasonLength}}}
	for _, tc := range []struct {
		name      string
		wire, sdk int64
		text      string
		want      uint32
	}{
		{"reasoning only", 12, 12, "", reasoningOnlyLimit},
		{"wire only", 12, 0, "", emptyLimit},
		{"SDK only", 0, 12, "", emptyLimit},
		{"no reasoning", 0, 0, "", emptyLimit},
		{"partial answer", 12, 12, "partial", noEmptyLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &agent.StreamDiagnostics{WireEvents: 2, WireDone: true, WireLength: true, WireReasoningBytes: tc.wire, SDKReasoningBytes: tc.sdk}
			observeOutputLimit(ctx, agent.ProviderInvocationResult{StreamDiagnostics: s, FinishReason: fantasy.FinishReasonLength, Outcome: agent.ProviderInvocationSuccess})
			steps[0].Content = fantasy.ResponseContent{fantasy.TextContent{Text: tc.text}}
			if got := observation.confirmedLimit(steps); got != tc.want {
				t.Fatalf("limit = %d, want %d", got, tc.want)
			}
		})
	}
}
