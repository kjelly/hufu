package inspect

import (
	"context"
	"time"

	"github.com/kjelly/hufu/internal/team"
)

// LifecycleAttemptSummary counts a run's dispatches from lifecycle events.
// A dispatch is failed when the worker hub reports it error or blocked.
type LifecycleAttemptSummary struct {
	Total  int `json:"total"`
	Failed int `json:"failed"`
}

// DispatchData is one dispatch of a task as the worker hub projects it. It
// exists whether or not the dispatch produced an execution receipt; Attempts
// lists the receipts, and the two are not joined.
type DispatchData struct {
	Attempt           int    `json:"attempt"`
	OccurrenceAttempt int    `json:"occurrence_attempt"`
	Status            string `json:"status"`
	FailureClass      string `json:"failure_class,omitempty"`
}

// runDispatches projects the selected run's dispatches with the worker hub's
// projection over the run's own events. A derived branch's fork marker is
// left out, so a run the branch inherited keeps its dispatches here while the
// branch's worker hub starts empty.
func runDispatches(ctx context.Context, tasks []*team.TodoItem, lineage Lineage, query InspectQuery) ([]WorkerAttemptView, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	events := runIndexedEvents(lineage, query)
	scoped := make([]IndexedEvent, 0, len(events))
	for _, indexed := range events {
		if indexed.Event.Type != string(team.EventDerivedForkCreated) {
			scoped = append(scoped, indexed)
		}
	}
	return projectWorkerAttemptsContext(ctx, tasks, scoped, time.Time{})
}

func summarizeDispatches(views []WorkerAttemptView) LifecycleAttemptSummary {
	summary := LifecycleAttemptSummary{Total: len(views)}
	for _, view := range views {
		if isFailedWorkerStatus(team.TaskStatus(view.TaskStatus)) {
			summary.Failed++
		}
	}
	return summary
}

func taskDispatches(views []WorkerAttemptView, query InspectQuery) []DispatchData {
	var out []DispatchData
	for _, view := range views {
		if view.TaskID != query.TaskID || query.Attempt > 0 && view.Attempt != query.Attempt {
			continue
		}
		out = append(out, DispatchData{
			Attempt: view.Attempt, OccurrenceAttempt: view.OccurrenceAttempt,
			Status: view.TaskStatus, FailureClass: view.FailureClass,
		})
	}
	return out
}
