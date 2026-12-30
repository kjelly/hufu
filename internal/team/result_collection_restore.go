package team

import (
	"context"
	"path/filepath"

	"github.com/kjelly/hufu/internal/tools"
)

type resultCollectionEvidenceKey struct{}
type resultCollectionReadCheckpointKey struct{}

// restoreCollectionContext reopens only the submission lease already persisted
// by dispatch or an explicit operator grant. Original work identity is retained.
func (c *Coordinator) restoreCollectionContext(ctx context.Context, expected *ResultCollectionCheckpoint) (context.Context, error) {
	if expected == nil {
		return nil, errResultCollectionStale
	}
	item := c.todoItemByID(expected.TaskID)
	receipt := collectionReceipt(item, expected)
	if receipt == nil || item.OccurrenceRevision != expected.SubmissionRevision || item.DispatchID != expected.SubmissionDispatchID {
		return nil, errResultCollectionStale
	}
	pinned, err := collectionDigest(expected)
	if err != nil {
		return nil, err
	}
	current, err := collectionDigest(receipt.ResultCollection)
	if err != nil || current != pinned {
		return nil, errResultCollectionStale
	}
	work, err := c.loadCollectionWork(ctx, item, expected)
	if err != nil {
		return nil, err
	}
	workspace, err := filepath.Abs(c.session.Workspace)
	if err != nil || workspace != work.Workspace {
		return nil, errResultCollectionStale
	}
	identity := submitResultRuntimeIdentity{RunID: expected.SourceRunID, TaskID: expected.TaskID, Attempt: expected.Attempt, Agent: expected.Agent,
		OccurrenceRevision: expected.SubmissionRevision, DispatchID: expected.SubmissionDispatchID}
	ctx, err = c.collectionReadContext(ctx, item, expected, work)
	if err != nil {
		return nil, err
	}
	if active, ok := c.activeTaskResultOccurrence(item.ID); ok {
		if !sameTaskResultOccurrence(active, identity) {
			return nil, errResultCollectionStale
		}
	} else {
		resuming, _ := ctx.Value(sessionResumeKey{}).(bool)
		if !resuming {
			return nil, errResultCollectionStale
		}
		if err := c.activateTaskDispatch(identity); err != nil {
			return nil, err
		}
	}
	return ctx, nil
}

// Construct read credentials from already authenticated work without opening
// an occurrence or granting a result write. Parent fanout preflight uses this
// context while its sibling slots still have private submission projections.
func (c *Coordinator) collectionReadContext(ctx context.Context, item *TodoItem, cp *ResultCollectionCheckpoint, work *resultCollectionWork) (context.Context, error) {
	if err := c.validateSelectedRepairContext(ctx, item, work.Receipt.ContextManifest); err != nil {
		return nil, err
	}
	evidence, err := c.restoreTranscriptEvidence(ctx, &work.Receipt, work.Receipt.RunID)
	if err != nil {
		return nil, err
	}
	ctx = withSubmitResultRuntimeIdentity(ctx, submitResultRuntimeIdentity{RunID: cp.SourceRunID, TaskID: cp.TaskID, Attempt: cp.Attempt, Agent: cp.Agent,
		OccurrenceRevision: cp.SubmissionRevision, DispatchID: cp.SubmissionDispatchID})
	ctx = context.WithValue(ctx, todoIDKey{}, cp.TaskID)
	ctx = context.WithValue(ctx, executionAttemptKey{}, cp.Attempt)
	ctx = context.WithValue(ctx, tools.AgentNameKey, cp.Agent)
	ctx = withInvocationMetadata(ctx, InvocationMetadata{RunID: cp.SourceRunID, TaskID: cp.TaskID, Attempt: cp.Attempt,
		AgentName: cp.Agent, AgentRole: "worker", ModelExecutionID: cp.ModelExecutionID})
	ctx = context.WithValue(ctx, taskTranscriptKey{}, (*taskTranscript)(nil))
	ctx = context.WithValue(ctx, resultCollectionEvidenceKey{}, evidence)
	ctx = context.WithValue(ctx, resultCollectionReadCheckpointKey{}, cp)
	ctx = c.withCollectedWorkArtifactScope(ctx, work)
	if work.Receipt.ContextManifest != nil {
		manifest, err := collectionContextManifest(item, cp, &work.Receipt)
		if err != nil {
			return nil, err
		}
		ctx = withInvocationMetadata(ctx, invocationMetadataFromManifest(manifest))
	}
	return ctx, nil
}

// Call only after sealed-work validation. Scope.RunID names the invocation
// exercising these capabilities; the original receipt and every artifact's
// provenance stay unchanged. Result collection never adds new references.
func (c *Coordinator) withCollectedWorkArtifactScope(ctx context.Context, work *resultCollectionWork) context.Context {
	return c.withVerifiedReceiptScope(ctx, &work.Receipt)
}

func (c *Coordinator) withVerifiedReceiptScope(ctx context.Context, receipt *ExecutionReceipt) context.Context {
	if receipt.ArtifactScope == nil {
		return ctx
	}
	scope := cloneArtifactAccessScope(receipt.ArtifactScope)
	if c.executionRunID != "" {
		scope.RunID = c.executionRunID
	}
	return context.WithValue(ctx, artifactAccessScopeKey, scope)
}

// Shared read-only provenance check used before either preview or lease-backed
// submission can consume the original context injection manifest.
func collectionContextManifest(item *TodoItem, cp *ResultCollectionCheckpoint, receipt *ExecutionReceipt) (*ContextInjectionManifest, error) {
	if receipt.ContextManifest == nil {
		return nil, nil
	}
	manifest, err := authoritativeTaskContextManifest(item, cp.Attempt, cp.ModelExecutionID)
	if err != nil {
		return nil, err
	}
	if manifest.Fingerprint != receipt.ContextManifest.Fingerprint {
		return nil, errResultCollectionStale
	}
	return manifest, nil
}
