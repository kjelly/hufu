package team

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// Most evidence consumers inspect a few sources. Larger fan-in is opt-in,
// configuration-owned, and bounded independently of model-authored input.
const maxEvidenceSources = 8
const maxConfiguredEvidenceSources = 64

func evidenceSourceLimit(contract ExecutionContract) (int, error) {
	limit := contract.MaxEvidenceSources
	if limit < 0 || limit > maxConfiguredEvidenceSources {
		return 0, fmt.Errorf("execution.max_evidence_sources must be between 0 and %d", maxConfiguredEvidenceSources)
	}
	if limit == 0 {
		limit = maxEvidenceSources
	}
	return limit, nil
}

// bindEvidenceSources validates each task's evidence_from before any TODO
// exists. An evidence task must be a completed task with a successful typed
// result, because its result and the artifacts it was given are what the new
// task reads. A contract with requires-evidence rejects a dispatch without
// one: a critic sent only goal prose has no finding or diff to check, and in
// the 2026-10-01 review run it spent its turns searching memory and runtime
// logs and ended without a result.
func (c *Coordinator) bindEvidenceSources(ctx context.Context, tasks []TaskDef) ([]TaskDef, error) {
	bound := append([]TaskDef(nil), tasks...)
	var progress *runtimeValidationProgress
	if c.worksetManifestValidation(ctx) != nil && slices.ContainsFunc(bound, func(task TaskDef) bool { return len(task.EvidenceFrom) > 0 }) {
		progress = c.beginRuntimeValidation("evidence_sources", "")
		defer progress.close()
	}
	for index := range bound {
		task := &bound[index]
		limit, err := evidenceSourceLimit(task.Execution)
		if err != nil {
			return nil, fmt.Errorf("tasks[%d]: %w", index, err)
		}
		ids := make([]string, 0, len(task.EvidenceFrom))
		for _, raw := range task.EvidenceFrom {
			if id := strings.TrimSpace(raw); id != "" && !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
		if len(ids) > limit {
			return nil, fmt.Errorf("tasks[%d] evidence_from names %d tasks; at most %d are allowed", index, len(ids), limit)
		}
		for _, id := range ids {
			source := c.todoItemByID(id)
			if source == nil {
				return nil, fmt.Errorf("tasks[%d] evidence_from %q is not a task of this run", index, id)
			}
			if source.Status != TaskDone || source.TypedResult == nil || !taskResultStatusIsSuccessful(source.TypedResult.Status) {
				return nil, fmt.Errorf("tasks[%d] evidence_from %q is %s, not a completed task with a successful result", index, id, source.Status)
			}
			if err := c.validateAcceptedDependencyPayloadWithContext(ctx, source); err != nil {
				return nil, fmt.Errorf("tasks[%d] evidence_from %q: %w", index, id, err)
			}
			if progress != nil {
				progress.checked("task " + id)
			}
		}
		if task.Execution.RequiresEvidence && len(ids) == 0 {
			return nil, fmt.Errorf("tasks[%d] contract %q requires evidence_from: set it to the ID of the completed task whose result this task checks, such as the review that reported the finding", index, firstNonEmpty(task.ContractID, task.Agent))
		}
		task.EvidenceFrom = nil
		if len(ids) > 0 {
			task.EvidenceFrom = ids
		}
	}
	return bound, nil
}

// resultDependencyIDs lists the tasks whose results a task receives: its
// batch dependencies and its evidence_from tasks.
func resultDependencyIDs(item *TodoItem) []string {
	if item == nil {
		return nil
	}
	ids := append([]string(nil), item.DependsOn...)
	for _, id := range item.EvidenceFrom {
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// dependencyResultsForTask supplies the worker view, including separately
// authorized inputs reviewed by direct evidence sources.
func (c *Coordinator) dependencyResultsForTask(todoID string) []TaskResult {
	return c.dependencyResultsForTaskWithContext(context.Background(), todoID)
}

func (c *Coordinator) dependencyResultsForTaskWithContext(ctx context.Context, todoID string) []TaskResult {
	return c.dependencyResultViews(ctx, todoID, true)
}

// dependencyResultsForBinding supplies accepted result data without adding
// worker input capabilities. Payload bindings never consume those extra
// artifacts; re-authorizing them here repeatedly replays historical receipts
// for every source in a large fan-in.
func (c *Coordinator) dependencyResultsForBinding(todoID string) []TaskResult {
	return c.dependencyResultViews(context.Background(), todoID, false)
}

func (c *Coordinator) dependencyResultViews(ctx context.Context, todoID string, includeReviewedInputs bool) []TaskResult {
	c = c.dependencyViewOwner(todoID)
	if c.taskTracker == nil || c.taskTracker.TodoList() == nil {
		return nil
	}
	items := c.taskTracker.TodoList().Items()
	var currentTodo *TodoItem
	for _, item := range items {
		if item.ID == todoID {
			currentTodo = item
			break
		}
	}
	dependencies := resultDependencyIDs(currentTodo)
	if len(dependencies) == 0 {
		return nil
	}
	var authorizer *artifactInputAuthorizer
	var progress *runtimeValidationProgress
	if includeReviewedInputs && currentTodo.WorksetBinding == nil && len(currentTodo.EvidenceFrom) > 0 {
		authorizer = c.newArtifactInputAuthorizer(ctx, items)
		progress = c.beginRuntimeValidation("reviewed_inputs", todoID)
		defer progress.close()
	}
	depSet := make(map[string]bool, len(dependencies))
	for _, depID := range dependencies {
		depSet[depID] = true
	}
	var depResults []TaskResult
	for _, item := range items {
		if authorizer != nil && ctx.Err() != nil {
			return nil
		}
		if depSet[item.ID] && item.Status == TaskDone {
			if res := c.GetTaskResult(item.ID); res != nil {
				projected := projectDependencyResultForWorker(res, currentTodo.WorksetBinding)
				if authorizer != nil && slices.Contains(currentTodo.EvidenceFrom, item.ID) {
					// Name the inputs the evidence task reviewed so the worker
					// can open them by artifact_ref; its scope authorizes them.
					projected.Artifacts = appendMissingArtifactRefs(projected.Artifacts, authorizer.reviewedInputs(item))
					progress.checked("dependency " + item.ID)
				}
				depResults = append(depResults, projected)
			}
		}
	}
	return depResults
}

// dependencyReviewedInputs returns the workset inputs a bound dependency was
// given, each re-authorized against that dependency's committed workset
// receipt. An unbound dependent that checks the dependency's result, such as a
// critic, needs the diff and source it reviewed, which are not part of the
// dependency's own result.
func (c *Coordinator) dependencyReviewedInputs(ctx context.Context, dependency *TodoItem) []ArtifactRef {
	if c == nil || c.taskTracker == nil || dependency == nil || dependency.WorksetBinding == nil {
		return nil
	}
	return c.newArtifactInputAuthorizer(ctx, c.taskTracker.TodoList().Items()).reviewedInputs(dependency)
}

func (v *artifactInputAuthorizer) reviewedInputs(dependency *TodoItem) []ArtifactRef {
	if dependency.WorksetBinding == nil {
		return nil
	}
	refs := make([]ArtifactRef, 0, len(dependency.WorksetBinding.Inputs))
	for _, input := range dependency.WorksetBinding.Inputs {
		if ref, _, err := v.resolve(dependency, input.ID); err == nil {
			refs = append(refs, ref)
		}
	}
	return refs
}

func appendMissingArtifactRefs(refs []ArtifactRef, extra []ArtifactRef) []ArtifactRef {
	for _, ref := range extra {
		if !slices.ContainsFunc(refs, func(existing ArtifactRef) bool { return existing.ID == ref.ID }) {
			ref.Path = ""
			refs = append(refs, ref)
		}
	}
	return refs
}
