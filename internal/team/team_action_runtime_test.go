package team

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/kjelly/hufu/internal/agent"
)

// dynamicCatalogSession is a team without phases. withCatalog adds a
// one-entry action catalog, which is what opens the action runtime.
func dynamicCatalogSession(t *testing.T, provider ActionProvider, withCatalog bool) *TeamSession {
	t.Helper()
	registry := NewProviderRegistry()
	registry.Register("diagnostics", provider)
	session := &TeamSession{
		Workspace:        t.TempDir(),
		Config:           agent.TeamConfig{Name: "dynamic-catalog"},
		Agents:           map[string]*agent.AgentDef{"runtime-engineer": {Name: "runtime-engineer", Role: "worker"}},
		ProviderRegistry: registry,
	}
	if withCatalog {
		session.ActionCatalog = &ActionCatalogSnapshot{Version: actionCatalogSnapshotVersion, Hash: "sha256:catalog", Entries: []ActionCatalogEntry{{
			ID: "collect", Capability: "diagnostics", Type: "collect", Agent: "runtime-engineer", SideEffect: SideEffectNone,
			Recovery: RecoveryRetry, MaxInvocations: 1, Hash: "sha256:entry",
		}}}
	}
	return session
}

func newDynamicCatalogCoordinator(t *testing.T, session *TeamSession) (*Coordinator, *EventStore) {
	t.Helper()
	w, err := newRuntimeWorkflow(session)
	if err != nil {
		t.Fatal(err)
	}
	events, err := NewEventStore(session.Workspace, "run-dynamic-catalog", "session-dynamic-catalog")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = events.Close() })
	c := &Coordinator{session: session, taskTracker: NewTaskTracker(), phaseWorkflow: w, eventStore: events, executionRunID: "run-dynamic-catalog"}
	c.SetEventJournal(eventStoreJournal{store: events})
	return c, events
}

func catalogActionTask(binding *CatalogActionBinding) TaskDef {
	return TaskDef{
		Agent: "runtime-engineer", Goal: "collect diagnostics", SideEffect: SideEffectNone, Recovery: RecoveryRetry,
		Action:        &Action{Capability: "diagnostics", Type: "collect", Payload: `{"service":"api"}`},
		CatalogAction: binding,
	}
}

func addCatalogActionTodo(c *Coordinator, task TaskDef) (TaskDef, *TodoItem) {
	item := c.taskTracker.TodoList().AddBatch([]TodoSpec{{
		Agent: task.Agent, Desc: task.Goal, Action: task.Action, SideEffect: task.SideEffect, Recovery: task.Recovery,
		CatalogAction: task.CatalogAction.clone(),
	}})[0]
	return task, item
}

func actionLifecycleEvents(t *testing.T, events *EventStore) []RunEvent {
	t.Helper()
	stored, err := events.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	var result []RunEvent
	for _, event := range stored {
		if event.Type == "action_started" || event.Type == "action_completed" || event.Type == "action_failed" {
			result = append(result, event)
		}
	}
	return result
}

func TestDynamicTeamRunsCatalogActionWithoutPhases(t *testing.T) {
	t.Parallel()
	provider := &recordingActionProvider{result: ActionResult{Outputs: map[string]any{"summary": "ok"}}}
	session := dynamicCatalogSession(t, provider, true)
	c, events := newDynamicCatalogCoordinator(t, session)
	if c.phaseWorkflow.Enabled() || !c.phaseWorkflow.ActionsEnabled() {
		t.Fatalf("catalog-only workflow Enabled=%v ActionsEnabled=%v, want phase dispatch off and actions on", c.phaseWorkflow.Enabled(), c.phaseWorkflow.ActionsEnabled())
	}
	binding := &CatalogActionBinding{ActionID: "collect", EntryHash: "sha256:entry", CatalogHash: "sha256:catalog", ArgumentsHash: runInputHash([]byte(`{"service":"api"}`)), InvocationID: "tai_test"}
	// The binding is not durable until WP-5, so the test enters the action
	// runtime directly with the TaskDef the compiler will produce.
	task, item := addCatalogActionTodo(c, catalogActionTask(binding))
	if _, err := c.executeRuntimeAction(context.Background(), task, item.ID); err != nil {
		t.Fatalf("catalog action failed: %v", err)
	}
	if provider.executed != 1 {
		t.Fatalf("provider executions = %d, want 1", provider.executed)
	}
	got := c.taskTracker.TodoList().Items()[0]
	if got.Status != TaskDone || got.TypedResult == nil || got.TypedResult.Source != "runtime" {
		t.Fatalf("catalog task = status %s result %#v", got.Status, got.TypedResult)
	}
	lifecycle := actionLifecycleEvents(t, events)
	if len(lifecycle) != 2 || lifecycle[0].Type != "action_started" || lifecycle[1].Type != "action_completed" {
		t.Fatalf("action events = %v, want started then completed", lifecycle)
	}
	var payload LifecycleEventPayload
	if err := json.Unmarshal(lifecycle[1].Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Phase != "" || payload.ActionStatus != "success" || len(payload.Artifacts) == 0 || payload.Artifacts[0].Type != "runtime_action_receipt" {
		t.Fatalf("action_completed payload = %#v, want empty phase and a receipt", payload)
	}
}

func TestDynamicTeamRejectsNonCatalogActions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		withCatalog bool
		binding     *CatalogActionBinding
		want        string
	}{
		{name: "static action in a catalog team", withCatalog: true, want: "action invocation requires an enabled runtime workflow"},
		{name: "static action without a catalog", want: "action invocation requires an enabled runtime workflow"},
		{name: "catalog binding without a catalog", binding: &CatalogActionBinding{ActionID: "collect", InvocationID: "tai_test"}, want: "team_action_catalog_drift"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := &recordingActionProvider{result: "ok"}
			c, events := newDynamicCatalogCoordinator(t, dynamicCatalogSession(t, provider, tt.withCatalog))
			task, item := addCatalogActionTodo(c, catalogActionTask(tt.binding))
			_, err := c.executeRuntimeAction(context.Background(), task, item.ID)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("executeRuntimeAction error = %v, want %q", err, tt.want)
			}
			if provider.executed != 0 {
				t.Fatalf("provider executions = %d, want 0", provider.executed)
			}
			if lifecycle := actionLifecycleEvents(t, events); len(lifecycle) != 0 {
				t.Fatalf("rejected action emitted lifecycle events %v", lifecycle)
			}
		})
	}
}

func TestCatalogActionBindingCloneNormalizesProposals(t *testing.T) {
	t.Parallel()
	var nilBinding *CatalogActionBinding
	if nilBinding.clone() != nil {
		t.Fatal("clone of nil binding is not nil")
	}
	empty := (&CatalogActionBinding{ActionID: "collect", ProposalIDs: []string{}}).clone()
	if empty.ProposalIDs != nil {
		t.Fatalf("empty proposal IDs = %#v, want nil", empty.ProposalIDs)
	}
	original := &CatalogActionBinding{ActionID: "collect", ProposalIDs: []string{"tap_a"}}
	clone := original.clone()
	clone.ProposalIDs[0] = "tap_b"
	if original.ProposalIDs[0] != "tap_a" {
		t.Fatal("clone shares proposal IDs with the original")
	}
}

func TestStaticActionAdmissionFailurePersistsTerminalOccurrence(t *testing.T) {
	t.Parallel()
	provider := &recordingActionProvider{result: ActionResult{}}
	c, events := newDynamicCatalogCoordinator(t, dynamicCatalogSession(t, provider, true))
	c.sessionData = NewSession()
	c.SetSessionData(c.sessionData)
	task, item := addCatalogActionTodo(c, catalogActionTask(nil))
	_, err := c.executeRuntimeAction(t.Context(), task, item.ID)
	if err == nil || !strings.Contains(err.Error(), "action invocation requires an enabled runtime workflow") {
		t.Fatalf("dispatch err=%v", err)
	}
	current := c.todoItemByID(item.ID)
	if current.Status != TaskError || current.FailureEvent == nil || !strings.Contains(current.Detail, err.Error()) || provider.executed != 0 {
		t.Fatalf("occurrence=%+v calls=%d", current, provider.executed)
	}
	saved := LoadSession(c.session.Workspace)
	if saved == nil || len(saved.Tasks) != 1 || saved.Tasks[0].Status != TaskError {
		t.Fatalf("checkpoint=%+v", saved)
	}
	foundFailure := false
	for _, event := range mustReadEvents(t, events) {
		if event.Type == string(EventTaskFailed) && event.TaskID == item.ID {
			foundFailure = true
		}
	}
	if !foundFailure {
		t.Fatal("admission rejection has no canonical task_failed event")
	}
}

// A failed native action leaves its attempts in lifecycle events only: the
// execution receipt is written on success. Inspect projections count attempts
// from both sources, so this pins the shape their offline fixture replays.
func TestFailedCatalogActionRetryRecordsDispatchAttemptsWithoutReceipts(t *testing.T) {
	t.Parallel()
	provider := &recordingActionProvider{err: errors.New("prepare failed")}
	c, events := newDynamicCatalogCoordinator(t, dynamicCatalogSession(t, provider, true))
	c.sessionData = NewSession()
	c.SetSessionData(c.sessionData)
	binding := &CatalogActionBinding{ActionID: "collect", EntryHash: "sha256:entry", CatalogHash: "sha256:catalog", ArgumentsHash: runInputHash([]byte(`{"service":"api"}`)), InvocationID: "tai_test"}
	task, item := addCatalogActionTodo(c, catalogActionTask(binding))
	wantStatuses := []TaskStatus{TaskError, TaskBlocked}
	for index, want := range wantStatuses {
		if _, err := c.executeRuntimeAction(t.Context(), task, item.ID); err == nil {
			t.Fatalf("execution %d succeeded, want provider failure", index+1)
		}
		current := c.todoItemByID(item.ID)
		if current.Status != want || len(current.ExecutionReceipts) != 0 {
			t.Fatalf("execution %d: status=%s receipts=%d, want %s and no receipt", index+1, current.Status, len(current.ExecutionReceipts), want)
		}
	}
	var dispatchAttempts []int
	for _, event := range mustReadEvents(t, events) {
		if event.Type != string(EventTaskStarted) || event.TaskID != item.ID {
			continue
		}
		var payload map[string]json.RawMessage
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if raw, ok := payload[taskStartedDispatchAttemptKey]; ok {
			var attempt int
			if err := json.Unmarshal(raw, &attempt); err != nil {
				t.Fatal(err)
			}
			dispatchAttempts = append(dispatchAttempts, attempt)
		}
	}
	if !slices.Equal(dispatchAttempts, []int{1, 2}) {
		t.Fatalf("dispatch attempts = %v, want [1 2]", dispatchAttempts)
	}
}
