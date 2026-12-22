package team

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
)

// contractWarningDedup deduplicates contract_warning events per
// (todoID, code, message) within a single dispatch cycle. It is a shared
// pointer so that cloned/isolated coordinators (extra-models) participate in
// the same dedup set rather than each re-emitting the same warning for the
// same todoID. Refs: §4.3, WP-02 reviewer P2.
type contractWarningDedup struct {
	mu      sync.Mutex
	emitted map[string]bool
}

// newContractWarningDedup returns a fresh dedup set.
func newContractWarningDedup() *contractWarningDedup {
	return &contractWarningDedup{emitted: make(map[string]bool)}
}

// contractWarningsDedup returns the coordinator's shared contract-warning
// dedup set, initializing it exactly once under contractWarningsOnce. This
// is thread-safe for concurrent scheduler goroutines and parallel extra-model
// clones; it never reassigns a non-nil pointer, so the dedup set is never
// lost to a race. Refs: §4.3, WP-02.
func (c *Coordinator) contractWarningsDedup() *contractWarningDedup {
	c.contractWarningsOnce.Do(func() {
		if c.contractWarnings == nil {
			c.contractWarnings = newContractWarningDedup()
		}
	})
	return c.contractWarnings
}

// emitOnce reports whether this is the first time the given key is seen. If
// so it returns true (caller should emit) and records the key; otherwise it
// returns false (already emitted — suppress).
func (d *contractWarningDedup) emitOnce(key string) bool {
	if d == nil {
		return true
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.emitted == nil {
		d.emitted = make(map[string]bool)
	}
	if d.emitted[key] {
		return false
	}
	d.emitted[key] = true
	return true
}

// expandPipelineDeps rewrites the pipeline:true shorthand into explicit
// depends_on edges: a task with Pipeline set gains a dependency on the
// immediately preceding task in the batch. Pipeline on the first task has
// nothing to wait for and is ignored. Explicit depends_on entries are
// preserved (deduplicated). The input slice and its DependsOn backing
// arrays are never mutated.
func expandPipelineDeps(tasks []TaskDef) []TaskDef {
	out := make([]TaskDef, len(tasks))
	copy(out, tasks)
	for i := range out {
		if !out[i].Pipeline || i == 0 {
			continue
		}
		deps := make([]int, 0, len(out[i].DependsOn)+1)
		seen := make(map[int]bool, len(out[i].DependsOn)+1)
		for _, d := range out[i].DependsOn {
			if !seen[d] {
				seen[d] = true
				deps = append(deps, d)
			}
		}
		if !seen[i-1] {
			deps = append(deps, i-1)
		}
		out[i].DependsOn = deps
	}
	return out
}

func (c *Coordinator) ExecuteTasks(ctx context.Context, tasks []TaskDef) (_ string, retErr error) {
	ctx = c.tokenBudgetRoot().runIdle.Context(ctx)
	dispatched := false
	defer func() {
		if !dispatched && retErr != nil && (errors.Is(retErr, context.Canceled) || errors.Is(ctx.Err(), context.Canceled)) && c.phaseWorkflow != nil && c.phaseWorkflow.Enabled() {
			c.recordWorkflowCancellation("preflight")
		}
	}()
	tasks = withoutEmptyCollections(tasks)
	if err := validateNativeMediaBatch(tasks); err != nil {
		return "", err
	}
	if err := c.AdmitExecutionPolicy(); err != nil {
		return "", markCoordinatorFatal(err)
	}
	if err := c.rejectUncompiledCatalogTasks(tasks); err != nil {
		return "", err
	}
	var err error
	tasks, err = c.bindDelegatedImageInputs(ctx, tasks)
	if err != nil {
		return "", err
	}
	if err := validateNativeMediaBatch(tasks); err != nil {
		return "", err
	}
	// Bind once before expansion so a static contract can contribute its
	// artifact-backed FanOut definition to the coordinator's minimal goal
	// request. A second binding pass below preserves the historical behavior of
	// matching against the substituted child goal as well.
	tasks, err = c.bindTaskGoalContracts(tasks)
	if err != nil {
		return "", c.rejectDelegationPolicy(err.Error())
	}
	if err := c.validateRunInputDispatchForms(tasks); err != nil {
		return "", err
	}
	inventoryDispatch := slices.ContainsFunc(tasks, func(task TaskDef) bool { return task.EvidenceInventory != nil })
	evidenceCtx := ctx
	if inventoryDispatch {
		if err := artifactReadContextError(ctx); err != nil {
			return "", err
		}
		c.evidenceInventoryDispatchMu.Lock()
		defer c.evidenceInventoryDispatchMu.Unlock()
		evidenceCtx = c.withWorksetManifestValidation(ctx)
	}
	requestedTasks := tasks
	// Fan-out must expand before the final goal-contract binding: the final
	// pass matches against the real, substituted Goal text.
	tasks, err = c.expandFanOutTasks(evidenceCtx, tasks)
	if err != nil {
		// A malformed fan-out spec is a configuration/authoring error, not a
		// worker failure: fail the whole dispatch before any TODO/model call so
		// a coordinator mistake never produces some correct and some silently
		// wrong tasks.
		return "", c.rejectEvidencePreflight(ctx, err)
	}
	emptyInventory := inventoryDispatch && len(tasks) == 0
	tasks, err = c.bindInitialTaskContracts(tasks)
	if err != nil {
		// This is a compile-time configuration conflict, not a worker failure:
		// no TODO/model call has happened and no execution retry is consumed.
		return "", c.rejectDelegationPolicy(err.Error())
	}
	// Static contracts contribute context references before resolution. Resolve
	// each expanded task's template before the final goal-contract binding;
	// that binding preserves context already resolved under the same hash.
	tasks, err = c.resolveFactRefs(ctx, tasks)
	if err != nil {
		return "", c.rejectEvidencePreflight(ctx, err)
	}
	tasks, err = c.bindTaskGoalContracts(tasks)
	if err != nil {
		// A selector ambiguity is a static contract error. No TODO/model call has
		// happened and no execution retry is consumed.
		return "", c.rejectDelegationPolicy(err.Error())
	}
	tasks, err = c.materializeTaskActions(tasks)
	if err != nil {
		return "", c.rejectDelegationPolicy(err.Error())
	}
	if c.phaseWorkflow != nil {
		phaseTasks := tasks
		if emptyInventory {
			// Validate the requested contract's phase even if every source
			// already has an occurrence or the inventory is empty.
			phaseTasks = requestedTasks
		}
		if err := c.phaseWorkflow.validateTasks(phaseTasks); err != nil {
			return "", c.rejectDelegationPolicy(err.Error())
		}
	}
	tasks, err = c.bindInventoryEvidence(evidenceCtx, tasks)
	if err != nil {
		return "", c.rejectEvidencePreflight(ctx, err)
	}
	tasks, err = c.bindEvidenceSources(evidenceCtx, tasks)
	if err != nil {
		return "", c.rejectEvidencePreflight(ctx, err)
	}
	// A configured delegation policy is checked before workspace validation,
	// resource locking, TODO creation, or worker startup. It therefore leaves
	// previously successful independent work untouched on rejection.
	if err := c.validateDelegationPolicy(tasks); err != nil {
		return "", err
	}
	if c.session != nil {
		for _, task := range tasks {
			if err := validateSharedContextFiles(c.session.Workspace, task.ContextFiles); err != nil {
				return "", fmt.Errorf("invalid context_files for agent %q: %w", task.Agent, err)
			}
		}
	}
	if err := c.ValidateWorkspaceIsolation(); err != nil {
		return "", markCoordinatorFatal(err)
	}
	if err := c.ValidateResourceLocks(ctx); err != nil {
		return "", markCoordinatorFatal(err)
	}
	if err := c.ValidateRequiredResourceLocks(ctx, c.projectDir); err != nil {
		return "", markCoordinatorFatal(err)
	}
	if c.IsWrapUp() && !c.acceptanceRecovery.Load() {
		c.report(c.newEvent("step").withMessage("Wrap-up: refusing to start new tasks"))
		// A bare error here becomes errCoordinatorToolFailure (coordinator_task_run.go
		// OnToolResult): the model never sees "call finish immediately" and the run
		// hard-fails even when every dispatched task already succeeded. Route this
		// through the same bounded delegation-policy-repair path as any other
		// rejected delegation so the model gets a real, bounded chance to call
		// finish; if it still does not, the run self-finalizes gracefully with the
		// evidence already collected instead of terminating as coordinator failed.
		return "", c.rejectDelegationPolicy("wrap-up in progress: refusing to delegate new tasks. Call finish immediately with your best summary of work completed so far")
	}
	if emptyInventory {
		return "No new tasks required by the accepted evidence inventory.", nil
	}

	tasks = expandPipelineDeps(tasks)
	// A worker must normally make its terminal outcome explicit. This prevents
	// a prose failure report from being recorded as a completed task. Apply the
	// runtime invariant before structural preflight: a closed sequence
	// terminating in submit_result is coherent only when the worker is required
	// to submit that result.
	//
	// A sidecar is exempt because a tool-less call cannot invoke submit_result;
	// validateSidecarTaskContracts below rejects an unsafe sidecar contract.
	for i := range tasks {
		if !tasks[i].Sidecar && !c.allowsFreeTextWorkerResult(tasks[i]) {
			tasks[i].Execution.RequiresResult = true
		}
	}
	for _, task := range tasks {
		if err := validateTaskOutputMode(task); err != nil {
			return "", err
		}
		if err := c.validateAndReportContract(task, ""); err != nil {
			return "", err
		}
	}

	if detectTaskCycle(tasks) {
		return "", fmt.Errorf("tasks contain a dependency cycle — check depends_on indices")
	}
	if err := validateResourceClaims(tasks); err != nil {
		return "", err
	}

	if err := validateOnFailureTargets(tasks); err != nil {
		return "", fmt.Errorf("on_failure validation failed: %w", err)
	}

	// on_failure without max_retries is the natural way to request a retry
	// loop; default to a single retry so the loop actually triggers.
	// A sidecar has no tools, so it cannot be exempted from RequiresResult and
	// also be trusted to have changed something. Reject that combination before
	// any model call happens.
	if err := c.validateSidecarTaskContracts(tasks); err != nil {
		return "", err
	}

	for i := range tasks {
		if tasks[i].OnFailure != nil && tasks[i].MaxRetries < 1 {
			tasks[i].MaxRetries = 1
		}
	}

	// Validate all agents upfront to catch unknown agents early.
	// This must run regardless of whether session is nil — skipping
	// validation would allow invalid agent names to pass silently.
	var invalidAgents []string
	seenInvalid := make(map[string]bool)
	for _, t := range tasks {
		if _, _, err := c.AgentPool().ResolveAgentName(t.Agent); err != nil {
			if !seenInvalid[t.Agent] {
				invalidAgents = append(invalidAgents, err.Error())
				seenInvalid[t.Agent] = true
			}
		}
	}
	if len(invalidAgents) > 0 {
		return "", fmt.Errorf("agent validation failed:\n- %s", strings.Join(invalidAgents, "\n- "))
	}
	c.normalizeOutcomeTaskKinds(tasks)
	if err := c.validateTaskCriterionLinks(tasks); err != nil {
		return "", err
	}

	if c.forcePlanFirst {
		for i := range tasks {
			if tasks[i].PlanID == "" && tasks[i].CatalogAction == nil {
				tasks[i].PlanFirst = true
			}
		}
	}

	c.round++
	if c.session.Config.MaxRounds > 0 && c.round > c.session.Config.MaxRounds && !c.acceptanceRecovery.Load() {
		c.wrapUp.Store(1)
		detail := c.FailureDetail(fmt.Errorf("max rounds (%d) exceeded", c.session.Config.MaxRounds), FailureSourceMaxRoundsExceeded)
		c.PersistFailure("coordinator", fmt.Sprintf("max rounds (%d) exceeded", c.session.Config.MaxRounds), "", detail)
		return "", fmt.Errorf("max rounds (%d) exceeded: call finish immediately with your best summary of work completed so far", c.session.Config.MaxRounds)
	}

	callerID, _ := ctx.Value(todoIDKey{}).(string)

	// Budget circuit-breaker: when running unattended there is no human to stop
	// a runaway. If a configured wall-clock or token budget is exceeded, force
	// wrap-up, emit a notifiable event, and refuse to delegate new tasks.
	if exceeded, reason := c.budgetExceeded(); exceeded && !c.acceptanceRecovery.Load() {
		c.wrapUp.Store(1)
		detail := c.FailureDetail(fmt.Errorf("%s", reason), FailureSourceBudgetExceeded)
		agentName := c.getSnapshotField(func(s *currentSnapshot) string { return s.Agent })
		taskDesc := c.getSnapshotField(func(s *currentSnapshot) string { return s.Task })
		todoID := ""
		if callerID != "" && callerID != CoordTodoID {
			todoID = callerID
		}
		c.PersistFailure(agentName, taskDesc, todoID, detail)
		if c.budgetTripped.CompareAndSwap(false, true) {
			c.report(c.newEvent("budget_exceeded").withMessage(reason))
		}
		return "", fmt.Errorf("%s: call finish immediately with your best summary of work completed so far", reason)
	}

	// Bump the cache generation when the coordinator starts a new delegation
	// round. Worker-level ExecuteTasks calls carry a worker todoID in context,
	// not CoordTodoID, so they do NOT bump the generation. This means all
	// sub-tasks spawned by workers within the same coordinator round share the
	// same generation and can deduplicate against each other. When the
	// coordinator starts a new round (new agent call), the generation bumps,
	// making all previous cached results invalid — ensuring stale workspace
	// state is never reused.
	if callerID == "" || callerID == CoordTodoID {
		c.TaskCache().AdvanceGeneration()
	}

	c.report(c.newEvent("step").withMessage(fmt.Sprintf("Round %d: delegating %d task(s)", c.round, len(tasks))))

	duplicateWarnings, duplicateIndices, suppressedDuplicates := c.Planner().CheckDuplicate(ctx, tasks)
	worksetBatch := len(tasks) > 0 && !slices.ContainsFunc(tasks, func(task TaskDef) bool { return task.WorksetBinding == nil })
	// A complete workset or inventory join is published as a unit. A durable
	// prefix cannot be safely dispatched again.
	atomicBatch := worksetBatch || slices.ContainsFunc(tasks, func(task TaskDef) bool {
		return task.EvidenceInventory != nil && !task.EvidenceInventory.isExpansion()
	})
	preflightBeforeCreation := inventoryDispatch || worksetBatch
	// A batch that fails before its workers start must not leave anything
	// that refuses the same work later in this round.
	var created []*TodoItem
	defer func() {
		if retErr != nil && !dispatched {
			if err := c.withdrawUndispatchedBatch(ctx, tasks, duplicateIndices, created, retErr, atomicBatch); err != nil {
				retErr = markCoordinatorFatal(errors.Join(retErr, err))
			}
		}
	}()
	if len(duplicateWarnings) > 0 {
		c.report(c.newEvent("loop_warning").withMessage(fmt.Sprintf("Duplicate task delegation detected: %v", duplicateWarnings)))
	}
	if atomicBatch && len(duplicateIndices) > 0 {
		return "", c.rejectDelegationPolicy("bound task batch contains duplicate work: " + strings.Join(duplicateWarnings, "; "))
	}

	todoBatch := make([]TodoSpec, len(tasks))
	for i, t := range tasks {
		agentDef, _, resolveErr := c.AgentPool().ResolveAgentName(t.Agent)
		var resolvedModel string
		if resolveErr != nil {
			c.report(c.newEvent("step").withMessage(fmt.Sprintf("warning: could not resolve agent %q: %v", t.Agent, resolveErr)))
		} else if agentDef != nil {
			overrideModel := t.worksetModel
			if overrideModel == "" && len(c.modelList) > 0 {
				overrideModel = c.selectTaskModel(t, agentDef)
			}
			resolvedModel = c.resolveAgentModel(agentDef, overrideModel)
		} else {
			c.report(c.newEvent("step").withMessage(fmt.Sprintf("warning: unknown agent %q", t.Agent)))
		}
		desc := t.Goal
		if t.Constraints != "" {
			desc += "\nconstraints: " + t.Constraints
		}
		// Freeze the effective identity and execution policy once. The exact
		// TaskDef is then used for both admission and task_created, preventing a
		// resumed task from hashing a different model/agent/recovery contract than
		// the projection it will execute.
		var canonicalizeErr error
		t, canonicalizeErr = c.canonicalizeTaskOccurrence(t, agentDef, resolvedModel)
		if canonicalizeErr != nil {
			// An unknown subagent provider fails the whole dispatch before any
			// TODO/model call, exactly like the other admission-time contract
			// errors above (docs/architecture/execution-runtime.md).
			return "", c.rejectDelegationPolicy(canonicalizeErr.Error())
		}
		if agentDef != nil {
			t.ModelTopology = initialTaskModelTopology(agentDef, resolvedModel)
		}
		t.ExecutionTopology, canonicalizeErr = c.resolveCanonicalTaskTopology(t.ModelTopology, t.ResolvedExecutionTarget, t.SubagentProvider)
		if canonicalizeErr != nil {
			return "", c.rejectDelegationPolicy(canonicalizeErr.Error())
		}
		if canonicalizeErr = c.validateExtraModelExecutionTopology(t); canonicalizeErr != nil {
			return "", c.rejectDelegationPolicy(canonicalizeErr.Error())
		}
		// The extra-model leaves are known only now; a planning leaf on an
		// external agent backend would skip plan review like the primary.
		if canonicalizeErr = c.validatePlanFirstExecutionTarget(t); canonicalizeErr != nil {
			return "", c.rejectDelegationPolicy(canonicalizeErr.Error())
		}
		// Likewise, every leaf must seal a report its work declaration binds.
		if canonicalizeErr = c.validateWorkDeclarationTargets(t, agentDef); canonicalizeErr != nil {
			return "", c.rejectDelegationPolicy(canonicalizeErr.Error())
		}
		tasks[i] = t
		todoBatch[i] = TodoSpec{
			PlanTaskID:           t.ID,
			PlanFirst:            t.PlanFirst,
			PlanID:               t.PlanID,
			Phase:                t.Phase,
			Action:               cloneActionPtr(t.Action),
			ActionInputBindings:  append([]ActionInputBinding(nil), t.ActionInputBindings...),
			RunInputSnapshotID:   t.RunInputSnapshotID,
			RunInputSnapshotHash: t.RunInputSnapshotHash,
			MediaBinding:         t.MediaBinding.Clone(), MediaInputDigest: t.MediaInputDigest,
			MaterializedActionPayloadHash: t.MaterializedActionPayloadHash,
			BoundInputs:                   cloneStringMap(t.BoundInputs),
			InvariantVerification:         t.InvariantVerification,
			ContractID:                    t.ContractID,
			ContractHash:                  t.ContractHash,
			ContractRevision:              t.ContractRevision,
			Agent:                         strings.ToLower(t.Agent),
			Desc:                          desc,
			Goal:                          t.Goal,
			Constraints:                   t.Constraints,
			Model:                         resolvedModel,
			ModelTopology:                 cloneModelTopology(t.ModelTopology),
			ExecutionTarget:               t.ResolvedExecutionTarget,
			ExecutionTopology:             cloneExecutionTopology(t.ExecutionTopology),
			ResultContract:                t.ResultContract.clone(),
			DependencyResultView:          t.DependencyResultView.clone(),
			WorkerWorkspace:               t.WorkerWorkspace.clone(),
			WorkItem:                      t.WorkItem.clone(),
			ExecutionRoute:                t.ExecutionRoute.clone(),
			CatalogAction:                 t.CatalogAction.clone(),
			Sidecar:                       t.Sidecar,
			Summarize:                     t.Summarize,
			OutputMode:                    t.OutputMode,
			ContextFiles:                  append([]string(nil), t.ContextFiles...),
			Requires:                      append([]string(nil), t.Requires...),
			Source:                        TaskSourceCoordinator,
			ParentID:                      "",
			Verify:                        t.Verify,
			VerifyMode:                    t.VerifyMode,
			VerifySpec:                    cloneVerificationSpecPtr(t.VerifySpec),
			WorksetBinding:                cloneWorksetBinding(t.WorksetBinding),
			WorksetReceipt:                cloneWorksetReceipt(t.WorksetReceipt),
			MaxRetries:                    t.MaxRetries,
			OnFailureClasses:              append([]TaskFailureClass(nil), t.OnFailureClasses...),
			Escalate:                      t.Escalate,
			AdversarialVerify:             t.AdversarialVerify,
			SideEffect:                    t.SideEffect,
			Recovery:                      t.Recovery,
			ReconcileTool:                 t.ReconcileTool,
			Kind:                          t.Kind,
			Advances:                      append([]string(nil), t.Advances...),
			ExpectedStateChange:           t.ExpectedStateChange,
			RecoveryHypothesis:            t.RecoveryHypothesis,
			Execution:                     cloneExecutionContract(t.Execution),
			Optional:                      t.Optional,
			ResourceClaims:                append([]string(nil), t.ResourceClaims...),
			EvidenceInventoryBinding:      t.EvidenceInventoryBinding.clone(),
			EvidenceFrom:                  append([]string(nil), t.EvidenceFrom...),
			Resources:                     append([]ResourceClaim(nil), t.Resources...),
			DecisionProfile:               t.DecisionProfile,
			DecisionOptions:               append([]DecisionOption(nil), t.DecisionOptions...),
			DecisionAssumptions:           cloneDecisionAssumptions(t.DecisionAssumptions),
			DecisionFacts:                 cloneDecisionFacts(t.DecisionFacts),
			DecisionArtifacts:             append([]ArtifactRef(nil), t.DecisionArtifacts...),
			DecisionBaseRates:             cloneBaseRateEvidence(t.DecisionBaseRates),
			DecisionProvenance:            cloneEvidenceProvenance(t.DecisionProvenance),
		}
	}
	// The successful exact initial-policy validation above is the sole point at
	// which a fresh session may advance. Persist the phase before the creation
	// checkpoint callback so a crash cannot leave a task list and phase that
	// disagree on resume. If creation fails without committing any task, the
	// in-memory advance is reverted so a retry cannot bypass the initial-batch
	// policy with no durable task projection.
	advancedPhase := c.markInitialDelegationAccepted()
	// Reserve IDs first so index-based DAG/recovery edges can be resolved to
	// real todo IDs before the durable task_created payload is serialized. The
	// initial event must carry the complete execution contract (PR-05): a
	// dependent task must not be replayed as independent pending work, and an
	// on_failure loop must not be lost on restart or branch replay.
	if err := validateNativeMediaBatch(tasks); err != nil {
		return "", err
	}
	ids := c.taskTracker.TodoList().ReserveIDs(len(todoBatch))
	for i := range todoBatch {
		if err := c.finalizeMediaTaskSpec(ctx, &todoBatch[i], ids[i]); err != nil {
			return "", err
		}
		tasks[i].MediaBinding = todoBatch[i].MediaBinding.Clone()
		tasks[i].MediaInputDigest = todoBatch[i].MediaInputDigest
		agentDef, _, resolveErr := c.AgentPool().ResolveAgentName(tasks[i].Agent)
		if resolveErr != nil {
			if advancedPhase && c.sessionData != nil {
				c.sessionData.DelegationPhase = DelegationPhaseInitialPending
			}
			return "", c.rejectDelegationPolicy(resolveErr.Error())
		}
		snapshot, snapshotErr := c.resolveNewTaskToolAuthorization(ctx, tasks[i], agentDef)
		if snapshotErr != nil {
			if advancedPhase && c.sessionData != nil {
				c.sessionData.DelegationPhase = DelegationPhaseInitialPending
			}
			return "", c.rejectDelegationPolicy(snapshotErr.Error())
		}
		todoBatch[i].DynamicToolAuthorization = snapshot
	}
	worksetReceipts, receiptErr := buildWorksetReceipts(tasks, ids, c.executionRunID)
	if receiptErr != nil {
		if advancedPhase && c.sessionData != nil {
			c.sessionData.DelegationPhase = DelegationPhaseInitialPending
		}
		return "", c.rejectDelegationPolicy(receiptErr.Error())
	}
	firstReceipt := make(map[string]bool, len(worksetReceipts))
	for i, t := range tasks {
		if t.OnFailure != nil && *t.OnFailure >= 0 && *t.OnFailure < len(ids) {
			todoBatch[i].OnFailure = ids[*t.OnFailure]
		}
		todoBatch[i].DependsOn = schedulerPredecessorIDs(t.DependsOn, ids, i)
		todoBatch[i].OrderAfter = schedulerPredecessorIDs(t.OrderAfter, ids, i)
		if t.WorksetBinding != nil && !firstReceipt[t.WorksetBinding.WorksetID] {
			todoBatch[i].WorksetReceipt = cloneWorksetReceipt(worksetReceipts[t.WorksetBinding.WorksetID])
			firstReceipt[t.WorksetBinding.WorksetID] = true
		}
	}
	c.assignCatalogInvocationIDs(tasks, todoBatch, ids)
	// Freeze a conservative resource snapshot for every prospective occurrence
	// before any task_created event. Stage 3 intentionally classifies every
	// workspace surface as unenforceable, so these envelopes preserve the
	// historical whole-root serialization behavior.
	envelopes, envelopeErr := c.prepareNewTaskExecutionEnvelopes(ctx, tasks, todoBatch, ids, true)
	if envelopeErr != nil {
		if advancedPhase && c.sessionData != nil {
			c.sessionData.DelegationPhase = DelegationPhaseInitialPending
		}
		return "", envelopeErr
	}
	tasks = serializeConflictingMutationTasks(tasks, envelopes)
	if detectTaskCycle(tasks) {
		if advancedPhase && c.sessionData != nil {
			c.sessionData.DelegationPhase = DelegationPhaseInitialPending
		}
		return "", fmt.Errorf("tasks contain a dependency cycle after resource serialization")
	}
	if err := validateOnFailureTargets(tasks); err != nil {
		if advancedPhase && c.sessionData != nil {
			c.sessionData.DelegationPhase = DelegationPhaseInitialPending
		}
		return "", fmt.Errorf("on_failure validation after resource serialization failed: %w", err)
	}
	if c.phaseWorkflow != nil {
		if err := c.phaseWorkflow.validateTasks(tasks); err != nil {
			if advancedPhase && c.sessionData != nil {
				c.sessionData.DelegationPhase = DelegationPhaseInitialPending
			}
			return "", c.rejectDelegationPolicy(err.Error())
		}
	}
	for i := range todoBatch {
		todoBatch[i].DependsOn = schedulerPredecessorIDs(tasks[i].DependsOn, ids, i)
		todoBatch[i].OrderAfter = schedulerPredecessorIDs(tasks[i].OrderAfter, ids, i)
	}
	envelopes, envelopeErr = c.prepareNewTaskExecutionEnvelopes(ctx, tasks, todoBatch, ids, false)
	if envelopeErr != nil {
		if advancedPhase && c.sessionData != nil {
			c.sessionData.DelegationPhase = DelegationPhaseInitialPending
		}
		return "", envelopeErr
	}
	// With every identity, target, and edge bound, compare each task with
	// the failed strategies it would attempt again.
	replanEvaluations, replanErr := c.evaluateReplanBatch(todoBatch, ids)
	if replanErr != nil {
		if advancedPhase && c.sessionData != nil {
			c.sessionData.DelegationPhase = DelegationPhaseInitialPending
		}
		return "", replanErr
	}
	c.stepConfirmFnMu.RLock()
	stepFn := c.stepConfirmFn
	c.stepConfirmFnMu.RUnlock()
	if preflightBeforeCreation {
		// Bound occurrences can become runnable on recovery as soon as
		// they are created. Confirm the resolved batch before that boundary.
		if err := c.checkBatchPreflight(ctx, nil); err != nil {
			return "", err
		}
		if stepFn != nil {
			proposals := make([]TaskDef, len(tasks))
			for i, task := range tasks {
				proposals[i] = cloneTaskDef(task)
			}
			approved, err := stepFn(ctx, proposals)
			if err != nil {
				return "", err
			}
			if !approved {
				return "", c.declineTaskBatch(ctx, nil)
			}
		}
	}
	// Freeze decision admission before task_created makes an occurrence
	// recoverable. A failure leaves no executable task projection behind.
	if c.hasDurableEventJournal() {
		for i := range todoBatch {
			// IDs, finalized DAG edges, parent, and workset receipts are all
			// bound before this projection is admitted. CommitTaskCreation uses
			// the same Todo projection for task_created.
			projection, projectionErr := taskOccurrenceProjectionFromSpec(todoBatch[i], ids[i])
			if projectionErr != nil {
				if advancedPhase && c.sessionData != nil {
					c.sessionData.DelegationPhase = DelegationPhaseInitialPending
				}
				return "", markCoordinatorFatal(projectionErr)
			}
			if _, err := c.admitTaskOccurrence(ctx, projection, ids[i], 1); err != nil {
				if advancedPhase && c.sessionData != nil {
					c.sessionData.DelegationPhase = DelegationPhaseInitialPending
				}
				return "", markCoordinatorFatal(err)
			}
		}
	}
	if worksetBatch {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if c.IsWrapUp() && !c.acceptanceRecovery.Load() {
			return "", c.rejectDelegationPolicy("wrap-up in progress: refusing to publish the staged workset")
		}
	}
	todoItems, err := c.commitTaskCreationResolved(ctx, todoBatch, ids, atomicBatch)
	created = todoItems
	if err != nil {
		if advancedPhase && len(todoItems) == 0 && c.sessionData != nil {
			c.sessionData.DelegationPhase = DelegationPhaseInitialPending
		}
		return "", markCoordinatorFatal(err)
	}
	c.recordPlannedStrategyChanges(replanEvaluations)
	for i, item := range todoItems {
		if duplicateIndices[i] {
			continue
		}
		if err := c.recordResourceClaimsResolved(ctx, item); err != nil {
			return "", markCoordinatorFatal(err)
		}
	}
	// Account for each validated bounded expansion as one delegation.
	c.recordNoProgressTaskBatch(tasks)
	if !preflightBeforeCreation {
		if err := c.checkBatchPreflight(ctx, todoItems); err != nil {
			return "", err
		}
	}
	if len(suppressedDuplicates) > 0 {
		var removeIDs []string
		for idx := range suppressedDuplicates {
			if idx >= 0 && idx < len(todoItems) {
				removeIDs = append(removeIDs, todoItems[idx].ID)
			}
		}
		if err := c.CommitTaskRemoval(ctx, removeIDs...); err != nil {
			return "", markCoordinatorFatal(err)
		}
	}

	c.report(c.newEvent("todos_updated").withTodos(c.taskTracker.TodoList().Items()))

	if !preflightBeforeCreation && stepFn != nil {
		approved, err := stepFn(ctx, tasks)
		if err != nil {
			return "", err
		}
		if !approved {
			return "", c.declineTaskBatch(ctx, todoItems)
		}
	}

	// The step-confirm callback is intentionally allowed to inspect the
	// proposed tasks, but it is a mutable boundary. Re-read every occurrence
	// from the Todo projection immediately before DAG construction and fail
	// closed if the callback changed any executable semantics.
	schedulerTasks, err := c.reconstructSchedulerTaskDefs(tasks, todoItems, duplicateIndices)
	if err != nil {
		return "", markCoordinatorFatal(err)
	}
	scheduler, err := newDAGScheduler(c, schedulerTasks, todoItems, envelopes, duplicateIndices)
	if err != nil {
		return "", markCoordinatorFatal(err)
	}
	dispatched = true
	results, err := scheduler.run(ctx)
	if err != nil {
		if c.phaseWorkflow != nil && c.phaseWorkflow.Enabled() {
			if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
				c.recordWorkflowCancellation("scheduler")
			} else {
				_ = c.phaseWorkflow.fail("scheduler", "scheduler", CategoryInternalError, err.Error(), false)
				c.saveCheckpoint()
			}
		}
		return "", markCoordinatorFatal(err)
	}
	if c.phaseWorkflow != nil && c.phaseWorkflow.Enabled() {
		items := c.taskTracker.TodoList().Items()
		if pending := len(pendingTodoItems(items)); c.workflowDispatchDraining() && pending > 0 {
			c.saveCheckpoint()
			if c.wrapUp.Load() == wrapUpFromBudgetDrain {
				return fmt.Sprintf("%s. %d admitted tasks remain pending for resume.", c.budgetDrainReason(), pending), nil
			}
			return c.formatDelegatedResults(results, len(tasks), duplicateWarnings)
		}
		if err := c.phaseWorkflow.observe(items); err != nil {
			c.saveCheckpoint()
			return "", c.workflowFailureResult(err)
		}
		c.saveCheckpoint()
	}

	if c.forcePlanFirst {
		c.reviewSubmittedPlans(ctx, results)
	}

	c.checkpointSTM()

	// Check for skill patterns after completing a round
	c.checkSkillPatterns(ctx)

	// No-progress budget enforcement at the task-end / round boundary (§8.1,
	// WP-12). After a round of tasks completes, evaluate the three counters
	// against the configured limits. First threshold → replan (emit event,
	// force wrap-up turn, refuse further blind delegation); second threshold
	// → stop the run with a partial outcome and continuation record.
	if stopped, stopReason := c.enforceNoProgressBudget(); stopped {
		// The no-progress stop forbids another coordinator turn.
		return "", markCoordinatorFatal(fmt.Errorf("%s: call finish immediately with your best summary of work completed so far", stopReason))
	}

	return c.formatDelegatedResults(results, len(tasks), duplicateWarnings)
}

func (c *Coordinator) recordWorkflowCancellation(component string) {
	source := "context_canceled"
	message := "execution cancelled"
	if c.IsWrapUp() {
		source = "operator"
		message = "operator requested graceful wrap-up"
	}
	_ = c.phaseWorkflow.cancel(component, source, message)
	c.saveCheckpoint()
}

func schedulerPredecessorIDs(positions []int, ids []string, current int) []string {
	var predecessors []string
	for _, position := range positions {
		if position >= 0 && position < len(ids) && position != current {
			predecessors = append(predecessors, ids[position])
		}
	}
	return predecessors
}

// allowsFreeTextWorkerResult is an explicit compatibility escape hatch for
// providers that can reliably return a textual review but cannot invoke the
// submit_result tool. It is intentionally restricted to teams that opt in and
// agents which explicitly declare side_effect: none. Any task that may mutate
// workspace, external, infrastructure, or credential state retains the normal
// fail-closed structured-result protocol.
func (c *Coordinator) allowsFreeTextWorkerResult(task TaskDef) bool {
	if c == nil || c.session == nil || !c.session.Config.AllowFreeTextResults || task.Sidecar {
		return false
	}
	def, _, err := c.AgentPool().ResolveAgentName(task.Agent)
	if err != nil || def == nil || !strings.EqualFold(strings.TrimSpace(def.SideEffect), string(SideEffectNone)) {
		return false
	}
	return c.effectiveSideEffect(task) == SideEffectNone
}

// validateObjectiveVerification rejects interactive trec-drive tasks that do
// validateObjectiveVerification validates structured execution contracts for tasks.
// Execution risk and verification requirements are driven by ValidateExecutionContract without inspecting Goal prose.
func validateObjectiveVerification(tasks []TaskDef) error {
	for _, task := range tasks {
		if err := ValidateExecutionContract(task); err != nil {
			return err
		}
	}
	return nil
}

// validateAndReportContract runs the pre-dispatch contract preflight for a
// single task (called by ExecuteTasks before TODOs are created). It enforces
// error-severity findings (blocks dispatch) and records contract-class
// failures, but does NOT emit contract_warning events — the per-task
// execution path (executeTask → validateContractStructural) is the single
// warning emitter so a warn-mode task emits exactly one contract_warning per
// dispatch regardless of entry point (scheduler or crash-resume).
// Refs: §4.3, WP-02 reviewer P2.
func (c *Coordinator) validateAndReportContract(task TaskDef, todoID string) error {
	lintMode := ""
	if c.session != nil {
		lintMode = c.session.Config.Reliability.VerifierLintMode
	}
	result := ValidateExecutionContractFull(task, lintMode)
	if err := result.Error(); err != nil {
		c.recordContractFailure(task, todoID, result.Findings)
		return err
	}
	return nil
}

// validateContractStructural enforces the blocking (error-severity) findings
// from the contract preflight AND emits contract_warning events for
// warning-severity findings. It is the single warning emitter: every
// executeTask invocation (whether reached via the scheduler or via
// crash-resume) routes through it. emitContractWarnings deduplicates per
// (todoID, code, message) so a task retried within a dispatch cycle does not
// re-emit the same warning. Refs: §4.3, WP-02 reviewer P1 (todoID) & P2.
func (c *Coordinator) validateContractStructural(task TaskDef, todoID string) error {
	lintMode := ""
	if c.session != nil {
		lintMode = c.session.Config.Reliability.VerifierLintMode
	}
	result := ValidateExecutionContractFull(task, lintMode)
	if err := result.Error(); err != nil {
		c.recordContractFailure(task, todoID, result.Findings)
		return err
	}
	c.emitContractWarnings(todoID, result.Findings)
	return nil
}

// emitContractWarnings emits a contract_warning event for each warning-severity
// finding, but at most once per (todoID, code) within a dispatch cycle. This
// ensures a warn-mode task emits exactly one contract_warning per finding
// whether it reaches execution via the scheduler (preflight + executeTask) or
// via crash-resume (executeTask only). Refs: §4.3, WP-02 reviewer P2.
func (c *Coordinator) emitContractWarnings(todoID string, findings []ContractFinding) {
	if c == nil || len(findings) == 0 {
		return
	}
	dedup := c.contractWarningsDedup()
	for _, f := range findings {
		if f.Severity != FindingSeverityWarning {
			continue
		}
		key := todoID + "|" + f.Code + "|" + f.Message
		if !dedup.emitOnce(key) {
			continue
		}
		c.report(c.newEvent("contract_warning").
			withMessage(fmt.Sprintf("%s: %s", f.Code, f.Message)))
	}
}

// recordContractFailure records a contract-class failure (no dispatch) with
// structured evidence so the failure is self-contained (§5, §9, WP-02).
// todoID is passed through to PersistFailure so the resumed task is marked
// terminal (TaskError/TaskBlocked) rather than left pending and re-driven
// forever on the next crash-resume (reviewer P1).
func (c *Coordinator) recordContractFailure(task TaskDef, todoID string, findings []ContractFinding) {
	if c != nil {
		preflightFailures := 0
		nonAsserting := 0
		for _, finding := range findings {
			if finding.Severity != FindingSeverityError {
				continue
			}
			preflightFailures++
			if finding.Code == FindingVerifierNotAsserting {
				nonAsserting++
			}
		}
		if preflightFailures > 0 {
			c.metricsMu.Lock()
			c.preflightFailuresCaught += preflightFailures
			c.nonAssertingVerifiersRejected += nonAsserting
			c.metricsMu.Unlock()
		}
	}
	agentName := task.Agent
	taskDesc := task.Goal
	var msgs []string
	for _, f := range findings {
		if f.Severity == FindingSeverityError {
			msgs = append(msgs, fmt.Sprintf("%s (%s): %s", f.Field, f.Code, f.Message))
		}
	}
	detail := fmt.Errorf("contract preflight failed: %s", strings.Join(msgs, "; "))
	c.PersistFailure(agentName, taskDesc, todoID, c.FailureDetail(detail, string(FailureContract)))
}
