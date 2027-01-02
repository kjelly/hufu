package team

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"github.com/kjelly/hufu/internal/lineage"
	"github.com/kjelly/hufu/internal/toolpolicy"
	"github.com/kjelly/hufu/internal/tools"
)

// The first evaluation and one subsequent attempt may fail. No tool is
// retried here. The normal scheduler owns whether there is another attempt.
const maxOperationFailures = 2

// Use the same request boundary as provider-token recovery. Compaction,
// model choice, task IDs and attempt IDs have no authority over this key.
func operationFamily(lineage []RunEvent) string {
	for i := len(lineage) - 1; i >= 0; i-- {
		event := lineage[i]
		switch EventType(event.Type) {
		case EventDerivedForkCreated:
			return ""
		case EventRunStarted:
			var start LifecycleEventPayload
			if json.Unmarshal(event.Payload, &start) != nil {
				return ""
			}
			if !start.SessionResume {
				return event.RunID
			}
		}
	}
	return ""
}

type operationRecoveryKey struct{}

// Reject unverified recovery before publishing a run_started boundary.
func (c *Coordinator) checkOperationRestore(ctx context.Context) error {
	if !tools.OperationPolicyEnabled(ctx) {
		return nil
	}
	resume, _ := ctx.Value(sessionResumeKey{}).(bool)
	if resume && (!c.sessionResume.Load() || c.restoreOperationFamily == "") {
		return ErrTaskAuthorization
	}
	if resume || ctx.Value(operationRecoveryKey{}) != nil {
		if c.executionPolicy == nil {
			return ErrTaskAuthorization
		}
	} else if c.restoresSessionTasks() && len(c.getInterruptedTasks()) != 0 {
		return ErrTaskAuthorization
	}
	return nil
}

// A targeted retry selects a durable task, without granting general session
// restore authority. Only its original request can supply the ledger.
func operationTaskFamily(lineage []RunEvent, taskID string) string {
	for i := len(lineage) - 1; i >= 0; i-- {
		event := lineage[i]
		if event.Type == string(EventTaskCreated) && event.TaskID == taskID {
			return operationFamily(lineage[:i])
		}
		if event.Type == string(EventDerivedForkCreated) {
			break
		}
	}
	return ""
}

// The restore grant belongs to the selected request. A follow-up on the
// same coordinator starts a new family even if the session was restored.
func (c *Coordinator) operationRunResume(ctx context.Context) bool {
	if !tools.OperationPolicyEnabled(ctx) {
		return c.sessionResume.Load()
	}
	resume, _ := ctx.Value(sessionResumeKey{}).(bool)
	return ctx.Value(operationRecoveryKey{}) != nil || resume && c.sessionResume.Load()
}

// Borrow the same workspace database as the ledger. Observation never waits
// for a writer. Missing lineage makes an observed upload unknown.
func (es *EventStore) operationLineage(ctx context.Context) (lineage.Store, error) {
	if tools.OperationPolicyEnabled(ctx) {
		if err := es.acquire(ctx); err != nil {
			return nil, err
		}
	} else {
		select {
		case <-es.mu:
		default:
			return nil, ErrTaskAuthorization
		}
	}
	defer es.release()
	if es.store == nil {
		return nil, ErrTaskAuthorization
	}
	store, err := lineage.New(es.store)
	if err != nil || tools.OperationPolicyEnabled(ctx) {
		return store, err
	}
	return shadowLineage{store, es.store.DB()}, nil
}

// runtime.sqlite has one shared connection. Avoid queuing behind a writer
// and bound the race between checking availability and obtaining a connection.
type shadowLineage struct {
	lineage.Store
	db *sql.DB
}

func (s shadowLineage) Revalidate(ctx context.Context, v lineage.Version) (lineage.Entry, error) {
	if s.db.Stats().InUse != 0 {
		return lineage.Entry{}, nil
	}
	probe, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
	defer cancel()
	return s.Store.Revalidate(probe, v)
}

func (c *Coordinator) bindOperationAuthorization(ctx context.Context) (context.Context, error) {
	if tools.OperationMonitored(ctx) && c.eventStore != nil {
		store, err := c.eventStore.operationLineage(ctx)
		if err != nil && tools.OperationPolicyEnabled(ctx) {
			return nil, ErrTaskAuthorization
		}
		if err == nil {
			ctx = tools.WithResourceLineage(ctx, store)
		}
	}
	if !tools.OperationPolicyEnabled(ctx) {
		if c.operationMode() != operationLogOnly {
			return ctx, nil
		}
		// Each entry point checks run admission after this, as it does when off.
		// Read the same local restrictions, without reserving or recording a decision.
		if c.eventStore == nil {
			return ctx, nil
		}
		family := c.executionRunID
		if resume, _ := ctx.Value(sessionResumeKey{}).(bool); resume {
			family = c.restoreOperationFamily
		}
		return c.withOperationLedger(ctx, operationLedger{c.eventStore, family}), nil
	}
	if c.eventStore == nil {
		return nil, ErrTaskAuthorization
	}
	resume, _ := ctx.Value(sessionResumeKey{}).(bool)
	if err := c.checkRunAdmission(); err != nil {
		return nil, err
	}
	lineage, err := c.readActiveLineageEvents(ctx)
	if err != nil {
		return nil, err
	}
	family := operationFamily(lineage)
	expected := c.executionRunID
	if taskID, ok := ctx.Value(operationRecoveryKey{}).(string); ok {
		expected = operationTaskFamily(lineage, taskID)
	} else if resume {
		expected = c.restoreOperationFamily
	}
	if family == "" || family != expected {
		return nil, ErrTaskAuthorization
	}
	ledger := operationLedger{store: c.eventStore, family: family}
	return c.withOperationLedger(ctx, ledger), nil
}

// Recovery may redispatch a child directly, without ExecuteSubAgent. Its
// own tool list cannot establish what the parent permitted. Require the
// live delegation chain before allowing a protected operation in that case.
func (c *Coordinator) withOperationLedger(ctx context.Context, ledger operationLedger) context.Context {
	return tools.WithOperationLookup(ctx, func(callCtx context.Context, op toolpolicy.Operation) (tools.OperationAccess, string) {
		id := op.Trace().TaskID
		if id == "" {
			id, _ = callCtx.Value(todoIDKey{}).(string)
		}
		if item := c.todoItemByID(id); item != nil && item.Source == TaskSourceSubagent && callCtx.Value(delegationChainKey{}) == nil {
			return tools.OperationAccess{}, "operation_delegation_required"
		}
		if !tools.OperationPolicyEnabled(callCtx) {
			return ledger.observe(callCtx, op)
		}
		return ledger.lookup(callCtx, op)
	})
}

type operationLedger struct {
	store  *EventStore
	family string
}

// Positive authority always uses the complete C1 fingerprint. Only negative
// constraints and unresolved dispatches span delegates. Never use these
// broader keys to look up grants.
type operationScopes struct {
	exact, restriction, pending, failures string
}

func (l operationLedger) scopes(op toolpolicy.Operation) (operationScopes, error) {
	exact, err := l.store.authorizationScope(TaskAuthorizationTarget{Family: l.family, Operation: op})
	if err != nil {
		return operationScopes{}, err
	}
	workspace, _, _ := strings.Cut(exact, ":")
	// Leave out Destination. It repeats an argument for built-in tools, and for
	// MCP it includes a descriptor digest that the server can change at will.
	key := authorizationDigest(l.family) + authorizationDigest(op.Scope().LogicalTool) + authorizationDigest(op.Arguments())
	scoped := func(kind string) string { return workspace + ":" + authorizationDigest(kind+key) }
	return operationScopes{exact, scoped("restriction"), scoped("pending"), scoped("failure")}, nil
}

// Observation must never queue behind an authorization transaction or
// consume an approval. Only the last validated in-process view is available.
// Enforced dispatch always verifies the current durable history below.
func (l operationLedger) observe(ctx context.Context, op toolpolicy.Operation) (tools.OperationAccess, string) {
	select {
	case <-l.store.mu:
		defer l.store.release()
	default:
		return tools.OperationAccess{}, "operation_state_busy"
	}
	if !l.store.stateValid || l.store.closed {
		return tools.OperationAccess{}, "operation_state_error"
	}
	scopes, err := l.scopes(op)
	if err != nil {
		return tools.OperationAccess{}, "operation_state_error"
	}
	history, err := replayTaskAuthorizations(l.store.cachedEvents)
	if err != nil {
		return tools.OperationAccess{}, "operation_state_error"
	}
	a := operationAdmission{l.store, scopes, history}
	access, reason := a.access(ctx)
	return tools.OperationAccess{Refused: access.Refused, Approved: access.Approved}, reason
}

func (l operationLedger) lookup(ctx context.Context, op toolpolicy.Operation) (tools.OperationAccess, string) {
	scopes, err := l.scopes(op)
	if err != nil {
		return tools.OperationAccess{}, "operation_state_error"
	}
	var history authorizationHistory
	readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err = l.store.withTaskAuthorizationHistory(readCtx, func(tx *sql.Tx, h authorizationHistory) error {
		history = h
		return h.verify(readCtx, tx)
	})
	if err != nil {
		return tools.OperationAccess{}, "operation_state_error"
	}
	a := operationAdmission{l.store, scopes, history}
	return a.access(ctx)
}

type operationAdmission struct {
	store   *EventStore
	scopes  operationScopes
	history authorizationHistory
}

func (a operationAdmission) access(ctx context.Context) (tools.OperationAccess, string) {
	h, s := a.history, a.scopes
	if h.heads[s.pending].Action == taskPending {
		return tools.OperationAccess{}, "operation_reconciliation_required"
	}
	if h.failures[s.failures] >= maxOperationFailures {
		return tools.OperationAccess{}, "operation_evaluation_exhausted"
	}
	var access tools.OperationAccess
	for _, scope := range []string{s.exact, s.restriction} {
		head := h.heads[scope]
		if head.Action == TaskRefusal {
			if head.Source != "approval" {
				return tools.OperationAccess{}, "operation_denied"
			}
			access.Refused = true
		}
	}
	exact := h.heads[s.exact]
	access.Approved = exact.active(time.Now()) && (exact.Action == TaskApproval || exact.Action == TaskGrant)
	access.Refuse = func(human bool) error {
		issuer := runtimeSpend
		if human {
			if h.heads[s.restriction].Action == TaskRefusal {
				return nil
			}
			issuer = trustedApproval
		}
		return a.record(context.WithoutCancel(ctx), s.restriction, TaskRefusal, issuer)
	}
	access.Failure = func() error {
		// Cancellation says nothing about the evaluator, so keep its budget.
		if ctx.Err() != nil {
			return nil
		}
		return a.record(context.WithoutCancel(ctx), s.failures, taskEvaluationError, runtimeSpend)
	}
	access.Reserve = func(useStored bool) (tools.OperationFinish, string) { return a.reserve(ctx, useStored) }
	return access, ""
}

func (a operationAdmission) record(ctx context.Context, scope string, action TaskAuthorizationAction, issuer authorizationIssuer) error {
	return a.store.appendTaskAuthorization(ctx, taskAuthorization{Version: 1, Scope: scope, Action: action, Source: issuer.source(), Decision: authorizationDigest(generateEventID())}, nil)
}

func (a operationAdmission) reserve(ctx context.Context, useStored bool) (tools.OperationFinish, string) {
	s := a.scopes
	exact := a.history.heads[s.exact]
	spend := useStored && exact.Action == TaskApproval
	if spend {
		// C1 stores the digest, never the raw approval ID. Compare and spend
		// that exact decision under the journal's immediate write transaction.
		change := taskAuthorization{Version: 1, Scope: s.exact, Decision: exact.Decision, Action: TaskConsumption, Source: runtimeSpend.source()}
		if err := a.store.appendTaskAuthorization(ctx, change, nil); err != nil {
			return nil, "operation_state_error"
		}
	}
	// Check only the relevant heads under the dispatch write lock. Concurrent
	// unrelated telemetry must not invalidate a human approval.
	check := func(_ context.Context, _ *sql.Tx) error {
		h, err := replayTaskAuthorizations(a.store.cachedEvents)
		if err != nil {
			return err
		}
		for _, scope := range []string{s.restriction, s.failures, s.pending} {
			if h.heads[scope].eventID != a.history.heads[scope].eventID {
				return ErrTaskAuthorization
			}
		}
		current := h.heads[s.exact]
		if spend {
			if current.Action != TaskConsumption || current.Decision != exact.Decision {
				return ErrTaskAuthorization
			}
		} else if current.eventID != exact.eventID || useStored && !current.active(time.Now()) {
			return ErrTaskAuthorization
		}
		return nil
	}
	pending := taskAuthorization{Version: 1, Scope: s.pending, Decision: authorizationDigest(generateEventID()), Action: taskPending, Source: runtimeSpend.source()}
	if err := a.store.appendTaskAuthorization(ctx, pending, check); err != nil {
		return nil, "operation_state_error"
	}
	return func() error {
		settled := pending
		settled.Action = taskSettled
		return a.store.appendTaskAuthorization(context.WithoutCancel(ctx), settled, nil)
	}, ""
}
