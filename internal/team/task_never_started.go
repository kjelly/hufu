package team

import (
	"context"
	"fmt"
)

// interruptedTaskNeverStarted reports whether durable evidence proves that no
// attempt of the pending task ever began. Every attempt, including a structured
// action, commits a task_started event before any worker or provider call, so
// a task whose recorded history is only its creation and dispatch records has
// run nothing. The creation record must exist: an absent history is not proof. A
// missing receipt alone is not evidence, and an unreadable journal proves
// nothing, so both leave the task for manual recovery.
func (c *Coordinator) interruptedTaskNeverStarted(ctx context.Context, item *TodoItem) (bool, error) {
	// Only the external_write class qualifies. Catalog actions and every
	// higher-risk class (infrastructure mutation, credentials, unknown) keep
	// their human confirmation even before any attempt.
	if item == nil || item.SideEffect != SideEffectExternalWrite || item.CatalogAction != nil || item.Status != TaskPending || !item.StartedAt.IsZero() ||
		item.ExecutionReceipt != nil || len(item.ExecutionReceipts) > 0 || item.ResultCandidate != nil ||
		(item.RecoveryState != "" && item.RecoveryState != RecoveryStateNotStarted) {
		return false, nil
	}
	if !c.hasDurableEventJournal() {
		return false, nil
	}
	events, err := c.readActiveLineageEvents(ctx)
	if err != nil {
		return false, fmt.Errorf("read start evidence: %w", err)
	}
	created := false
	for _, event := range events {
		if event.TaskID != item.ID {
			continue
		}
		if !preStartTaskEvent(event.Type) {
			return false, nil
		}
		created = created || EventType(event.Type) == EventTaskCreated
	}
	// A checkpoint-only or older task with no creation record has no history
	// to inspect, so an empty history proves nothing.
	return created, nil
}

// preStartTaskEvent lists the only task events that can exist before an
// attempt begins: creation, media binding and the admission and resource-claim records
// written while the task is dispatched. Everything else, including a task_started without the
// dispatch_attempt key written by older runs and action_started, counts as
// evidence that work may have begun.
func preStartTaskEvent(eventType string) bool {
	switch EventType(eventType) {
	case EventTaskCreated, EventTaskMediaBound, EventDecisionAdmitted, EventResourceClaimsResolved:
		return true
	default:
		return false
	}
}
