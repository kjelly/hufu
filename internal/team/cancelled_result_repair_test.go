package team

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kjelly/hufu/internal/agent"
)

// cancelledRepairItem is a direct submission whose schema correction was
// cancelled before the repair model answered. change adjusts one condition.
func cancelledRepairItem(change func(*TodoItem)) *TodoItem {
	item := &TodoItem{
		ID: "2", Agent: "worker", Phase: PhaseExecute, Status: TaskError,
		ResultContract:  &ResultContractRef{ID: "schemas/review.json", SchemaSHA256: "x", RequireStructured: true},
		FailureEvent:    &FailureEventPayload{FailureClass: FailureCancelled},
		ResultCandidate: &ResultCandidate{Version: 1, Issues: []ResultSubmissionIssue{{Code: "max_length", Pointer: "/structured_payload/summary"}}},
		ExecutionReceipt: &ExecutionReceipt{
			TranscriptRef: "sha256-" + strings.Repeat("a", 64), FinishedAt: time.Unix(1, 0), WorkSubmissionFailure: RepairFailureInvalidSchema,
			RepairProvenance: &RepairProvenance{
				Attempted: true, RepairAttempts: 1, FailureReason: repairFailurePreparation,
				History: []RepairAttemptProvenance{{Attempt: 1, FailureReason: repairFailurePreparation}},
			},
		},
	}
	if change != nil {
		change(item)
	}
	return item
}

func continuationGrant() ResultRepairGrant {
	return ResultRepairGrant{RunID: "run-2", BranchID: "main", AfterAttempts: 1, AdditionalAttempts: cancelledRepairContinuationTurns}
}

func TestCancelledResultRepairTarget(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		change    func(*TodoItem)
		cancelled bool   // identified as a cancelled correction
		want      string // empty means the correction may continue
	}{
		{name: "cancelled before the repair model answered", cancelled: true},
		{name: "cancelled turn already produced a response", cancelled: true, want: "already produced a response", change: func(item *TodoItem) {
			item.ExecutionReceipt.RepairProvenance.History[0].Generation = RepairGenerationDiagnostic{Steps: 1, ToolCalls: 1}
		}},
		{name: "correction was rejected, not cancelled", cancelled: true, want: "cannot continue a cancelled correction", change: func(item *TodoItem) {
			item.ExecutionReceipt.RepairProvenance.FailureReason = RepairFailureInvalidSchema
		}},
		{name: "continuation already granted", cancelled: true, want: errCancelledRepairSpent.Error(), change: func(item *TodoItem) {
			item.ExecutionReceipt.RepairProvenance.OperatorGrants = []ResultRepairGrant{continuationGrant()}
		}},
		{name: "transcript missing", cancelled: true, want: "original transcript", change: func(item *TodoItem) {
			item.ExecutionReceipt.TranscriptRef = ""
		}},
		{name: "work receipt unfinished", cancelled: true, want: "original transcript", change: func(item *TodoItem) {
			item.ExecutionReceipt.FinishedAt = time.Time{}
		}},
		{name: "isolated workspace", cancelled: true, want: "isolated", change: func(item *TodoItem) {
			item.WorkerWorkspace = &WorkerWorkspacePolicy{EffectiveMode: agent.WorkerWorkspaceIsolated}
		}},
		{name: "revision already saved", want: "blocked protocol task", change: func(item *TodoItem) {
			item.ResultCandidate.Prepared = true
		}},
		{name: "no rejected submission kept", want: "blocked protocol task", change: func(item *TodoItem) {
			item.ResultCandidate = nil
		}},
		{name: "work cancelled before any submission", want: "blocked protocol task", change: func(item *TodoItem) {
			item.ExecutionReceipt.WorkSubmissionFailure = ""
		}},
		{name: "repair receipt missing", want: "blocked protocol task", change: func(item *TodoItem) {
			item.ExecutionReceipt.RepairProvenance = nil
		}},
		{name: "collector checkpoint owns the task", want: "blocked protocol task", change: func(item *TodoItem) {
			item.ExecutionReceipt.ResultCollection = &ResultCollectionCheckpoint{}
		}},
		{name: "failed for another reason", want: "blocked protocol task", change: func(item *TodoItem) {
			item.FailureEvent.FailureClass = FailureExecution
		}},
		// A continuation that stops again is an ordinary blocked protocol task
		// whose correction is spent.
		{name: "continuation stopped again", want: errCancelledRepairSpent.Error(), change: func(item *TodoItem) {
			item.Status, item.FailureEvent.FailureClass = TaskBlocked, FailureProtocol
			proof := item.ExecutionReceipt.RepairProvenance
			proof.RepairAttempts, proof.OperatorGrants = 2, []ResultRepairGrant{continuationGrant()}
			proof.History = append(proof.History, RepairAttemptProvenance{Attempt: 2, FailureReason: repairFailurePreparation})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			item := cancelledRepairItem(tt.change)
			if got := HasCancelledResultRepair(item); got != tt.cancelled {
				t.Fatalf("HasCancelledResultRepair = %v, want %v", got, tt.cancelled)
			}
			err := validateResultRepairTarget(item)
			switch {
			case tt.want == "" && err != nil:
				t.Fatalf("continuable correction refused: %v", err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Fatalf("error = %v, want mention of %q", err, tt.want)
			}
		})
	}
}

// The grant restores the one cancelled turn. It neither adds a second turn nor
// is it extended by a grant of another kind.
func TestCancelledResultRepairBudget(t *testing.T) {
	t.Parallel()
	ordinary := ResultRepairGrant{RunID: "run-2", BranchID: "main", AfterAttempts: 1, AdditionalAttempts: 2}
	local := ResultRepairGrant{RunID: "run-2", BranchID: "main", AfterAttempts: 1}
	collector := continuationGrant()
	collector.Recovery = &ResultCollectionRecoveryAssessment{}
	tests := []struct {
		name         string
		grants       []ResultRepairGrant
		limit        int
		continuation bool
	}{
		{name: "no grant", limit: 1},
		{name: "continuation grant", grants: []ResultRepairGrant{continuationGrant()}, limit: 2, continuation: true},
		{name: "ordinary submission grant", grants: []ResultRepairGrant{ordinary}, limit: 1},
		{name: "local completion grant", grants: []ResultRepairGrant{local}, limit: 1},
		{name: "collector grant", grants: []ResultRepairGrant{collector}, limit: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			item := cancelledRepairItem(func(item *TodoItem) { item.ExecutionReceipt.RepairProvenance.OperatorGrants = tt.grants })
			if got := taskProtocolRepairAttemptLimit(item); got != tt.limit {
				t.Fatalf("repair attempt limit = %d, want %d", got, tt.limit)
			}
			if got := cancelledRepairContinued(item.ExecutionReceipt); got != tt.continuation {
				t.Fatalf("continued = %v, want %v", got, tt.continuation)
			}
			if err := validateResultRepairTarget(item); tt.continuation != errors.Is(err, errCancelledRepairSpent) {
				t.Fatalf("target after grants = %v", err)
			}
		})
	}
}

// A phase closed by a cancellation is attributable to one cancelled
// correction only, before its grant or after the continuation completed it.
func TestCancelledPhaseIsAttributedToItsSingleRepair(t *testing.T) {
	t.Parallel()
	cancelled := PhaseResult{Status: PhaseStatusCancelled, Errors: []ExecutionError{{Phase: PhaseExecute, Component: "scheduler", Source: "context_canceled", Category: CategoryCancelled}}}
	completed := func(grants ...ResultRepairGrant) *TodoItem {
		return cancelledRepairItem(func(item *TodoItem) {
			item.Status, item.FailureEvent = TaskDone, nil
			item.ExecutionReceipt.RepairProvenance.OperatorGrants = grants
		})
	}
	blocked := cancelledRepairItem(func(item *TodoItem) { item.Status, item.FailureEvent.FailureClass = TaskBlocked, FailureProtocol })
	tests := []struct {
		name   string
		result PhaseResult
		phase  Phase
		items  []*TodoItem
		want   bool
	}{
		{name: "cancelled correction", result: cancelled, phase: PhaseExecute, items: []*TodoItem{cancelledRepairItem(nil)}, want: true},
		{name: "completed by its continuation", result: cancelled, phase: PhaseExecute, items: []*TodoItem{completed(continuationGrant())}, want: true},
		{name: "completed without a continuation grant", result: cancelled, phase: PhaseExecute, items: []*TodoItem{completed()}},
		{name: "two cancelled tasks", result: cancelled, phase: PhaseExecute, items: []*TodoItem{cancelledRepairItem(nil), cancelledRepairItem(nil)}},
		{name: "no task", result: cancelled, phase: PhaseExecute},
		{name: "blocked task in a cancelled phase", result: cancelled, phase: PhaseExecute, items: []*TodoItem{blocked}},
		{name: "cancellation of another phase", result: cancelled, phase: PhaseAudit, items: []*TodoItem{cancelledRepairItem(func(item *TodoItem) { item.Phase = PhaseAudit })}},
		{name: "task of another phase", result: cancelled, phase: PhaseExecute, items: []*TodoItem{cancelledRepairItem(func(item *TodoItem) { item.Phase = PhaseAudit })}},
		{name: "phase failed for another reason", result: PhaseResult{Status: PhaseStatusFailure, Errors: cancelled.Errors}, phase: PhaseExecute, items: []*TodoItem{cancelledRepairItem(nil)}},
		{name: "blocked phase keeps its own attribution", phase: PhaseExecute, items: []*TodoItem{blocked}, want: true,
			result: PhaseResult{Status: PhaseStatusBlocked, Errors: []ExecutionError{{Phase: PhaseExecute, Component: "worker", Source: "worker", Category: "TASK_BLOCKED"}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := directFailuresMatchTasks(tt.result, tt.phase, tt.items); got != tt.want {
				t.Fatalf("attributed = %v, want %v", got, tt.want)
			}
		})
	}
}
