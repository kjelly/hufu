package team

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// An invalid selection is model-authored data, not a failure of the observed
// source. Construct this only after authenticating the complete observation set.
type resultEvidenceChoiceError struct {
	Reference string
	Hint      string
	Pointer   string
}

func (e *resultEvidenceChoiceError) Error() string {
	if e.Pointer != "" {
		return fmt.Sprintf("%s: evidence_reference_unknown: %q was not observed in this work attempt. %s", e.Pointer, e.Reference, e.Hint)
	}
	return fmt.Sprintf("evidence_reference_unknown: %q was not observed in this work attempt; %s", e.Reference, e.Hint)
}

func (c *Coordinator) verifiedResultEvidenceKeyRefs(ctx context.Context, taskID string, compiled *CompiledResultContract) (map[string]ArtifactRef, error) {
	refs, err := c.resultEvidenceKeyRefs(ctx, taskID, compiled)
	return c.verifyArtifactObservationRefs(ctx, refs, err)
}

func (c *Coordinator) verifyFanoutArtifactObservations(ctx context.Context, todoID string, compiled *CompiledResultContract) error {
	if compiled == nil || (compiled.evidenceKeys == nil && !hasResultDecisions(compiled)) {
		return nil
	}
	refs, err := c.resultArtifactObservationRefs(ctx, todoID, compiled, true)
	_, err = c.verifyArtifactObservationRefs(ctx, refs, err)
	return err
}

func (c *Coordinator) verifyArtifactObservationRefs(ctx context.Context, refs map[string]ArtifactRef, err error) (map[string]ArtifactRef, error) {
	if err != nil || len(refs) == 0 {
		return refs, err
	}
	root := c.artifactStoreRootPath()
	if scope, ok := artifactAccessScopeFromContext(ctx); ok && scope.StoreRoot != "" {
		root = scope.StoreRoot
	}
	store, err := OpenFileArtifactStoreReadOnly(root, c.projectDir)
	if err != nil {
		return nil, err
	}
	for _, ref := range refs {
		current, ok := c.authorizedDecisionEvidence(ctx, ref.ID)
		if !ok || current.SHA256 != ref.SHA256 {
			return nil, fmt.Errorf("observed artifact source is unauthorized")
		}
		if err := store.Verify(ctx, current); err != nil {
			return nil, fmt.Errorf("observed artifact source integrity: %w", err)
		}
	}
	return refs, nil
}

// Finite choices are a model-facing projection only. Canonical storage still
// contains exact full IDs; no approximate matching can create an evidence grant.
func constrainResultEvidenceChoices(schema map[string]any, spec *resultEvidenceKeysSpec, refs map[string]ArtifactRef) {
	if spec == nil || !spec.RuntimeOwnedFilesRead {
		return
	}
	choices := make([]string, 0, 2*len(refs))
	for key, ref := range refs {
		choices = append(choices, key, ref.ID)
	}
	slices.Sort(choices)
	choices = slices.Compact(choices)
	for _, pointer := range spec.Pointers {
		constrainEvidenceChoicePath(schema, fixedCollectionPointerTokens(pointer), choices)
	}
}

func constrainEvidenceChoicePath(schema map[string]any, tokens, choices []string) {
	if schema == nil {
		return
	}
	if len(tokens) == 0 {
		if schema["type"] == "string" {
			if len(choices) == 0 {
				// enum must be nonempty. Empty evidence arrays remain available.
				schema["not"] = map[string]any{}
			} else {
				schema["enum"] = slices.Clone(choices)
			}
		}
		return
	}
	properties, _ := schema["properties"].(map[string]any)
	if tokens[0] == "*" {
		if items, ok := schema["items"].(map[string]any); ok {
			constrainEvidenceChoicePath(items, tokens[1:], choices)
			return
		}
		for _, raw := range properties {
			child, _ := raw.(map[string]any)
			constrainEvidenceChoicePath(child, tokens[1:], choices)
		}
		return
	}
	child, _ := properties[tokens[0]].(map[string]any)
	constrainEvidenceChoicePath(child, tokens[1:], choices)
}

// A bad selection may consume the existing format-repair allowance only after
// independent receipts, bindings and settled decisions have also been checked.
func (c *Coordinator) collectionEvidenceRejection(ctx context.Context, cp *ResultCollectionCheckpoint, work *resultCollectionWork, raw string, err error) error {
	return c.resultEvidenceRejection(ctx, cp.TaskID, work.Workspace, raw, cp, err)
}

func (c *Coordinator) localEvidenceRejection(ctx context.Context, taskID, raw string, err error) error {
	return c.resultEvidenceRejection(ctx, taskID, c.session.Workspace, raw, nil, err)
}

func isResultEvidenceFormatError(err error) bool {
	_, worksetShape := errors.AsType[*resultWorksetPathShapeError](err)
	return worksetShape || isResultReferenceChoiceError(err) || localResultRejectionReason(err) == RepairFailureInvalidSchema
}

func (c *Coordinator) resultEvidenceRejection(ctx context.Context, taskID, workspace, raw string, cp *ResultCollectionCheckpoint, err error) error {
	if !isResultEvidenceFormatError(err) {
		return rejectResultSourceRead(err)
	}
	ref, compiled, sourceErr := c.boundResultContract(taskID)
	if sourceErr != nil {
		return rejectResultSourceRead(sourceErr)
	}
	if sourceErr := c.validateSubmissionSourceEnvelope(ctx, taskID, workspace, raw, cp, compiled); sourceErr != nil &&
		localResultRejectionReason(sourceErr) != RepairFailureInvalidSchema {
		return rejectResultSourceRead(sourceErr)
	}
	if sourceErr := c.validateIndependentSubmissionSources(ctx, taskID, compiled, submissionSourceOmissions(compiled, raw, cp == nil)); sourceErr != nil {
		return rejectResultSourceRead(sourceErr)
	}
	if ref == nil || ref.Normalizer == "" {
		if sourceErr := c.validateReadablePayloadSources(ctx, taskID, compiled, raw, cp == nil); sourceErr != nil {
			return sourceErr
		}
	}
	return rejectLocalResult(RepairFailureInvalidSchema, err)
}

// A portable string schema cannot identify an unissued key. Diagnose only
// the original, otherwise well-shaped submission. Never infer a replacement.
const unknownEvidenceIssue = "evidence_reference_unknown"

// Tasks that also cite earlier results need a mapping back to those
// results. An observation alone cannot prove that correspondence.
func allowsObservedKeyCorrection(item *TodoItem, compiled *CompiledResultContract) bool {
	return runtimeOwnsFilesRead(compiled) && compiled.pinnedCandidateRepair && len(item.EvidenceFrom) == 0
}

func (t *submitResultTool) unknownEvidenceIssue(ctx context.Context, item *TodoItem, raw string) *ResultSubmissionIssue {
	compiled, err := t.coordinator.compiledResultContract(item.ResultContract)
	if err != nil || !allowsObservedKeyCorrection(item, compiled) {
		return nil
	}
	value, err := decodeResultContractJSON([]byte(raw))
	if err != nil {
		return nil
	}
	refs, err := t.coordinator.verifiedResultEvidenceKeyRefs(ctx, item.ID, compiled)
	if err != nil || len(refs) == 0 {
		return nil
	}
	var issue *ResultSubmissionIssue
	inspect := func(key, path string) (any, error) {
		if _, known := refs[key]; !known {
			if issue != nil {
				return nil, fmt.Errorf("multiple unknown references")
			}
			issue = &ResultSubmissionIssue{Code: unknownEvidenceIssue, Pointer: path}
		}
		return key, nil
	}
	for _, selector := range compiled.evidenceKeys.Pointers {
		if _, err := transformEvidenceKeyPath(value, append([]string{"structured_payload"}, fixedCollectionPointerTokens(selector)...), "", inspect); err != nil {
			return nil
		}
	}
	return issue
}

// Check the exact pinned slot and authenticate the selection again before
// persisting a prepared successor (which may be submitted after a restart).
func (c *Coordinator) correctUnknownEvidence(ctx context.Context, item *TodoItem, compiled *CompiledResultContract, document map[string]any, issue ResultSubmissionIssue, edits []resultCandidateEdit) error {
	if !allowsObservedKeyCorrection(item, compiled) || !selectsPayloadField(compiled.evidenceKeys.Pointers, issue.Pointer) ||
		len(edits) != 1 || edits[0].Operation != "replace" || edits[0].Path != issue.Pointer || edits[0].From != "" {
		return fmt.Errorf("replace only the rejected evidence key at %s", issue.Pointer)
	}
	refs, err := c.verifiedResultEvidenceKeyRefs(ctx, item.ID, compiled)
	if err != nil {
		return err
	}
	old, err := resolveJSONPointer(document, issue.Pointer)
	key, ok := old.(string)
	var selected string
	if err != nil || !ok || !strings.HasPrefix(key, evidenceKeyPrefix) || refs[key].ID != "" || json.Unmarshal(edits[0].Value, &selected) != nil {
		return fmt.Errorf("invalid evidence correction at %s", issue.Pointer)
	}
	source, observed := refs[selected]
	if !observed || item.WorksetBinding != nil && !slices.ContainsFunc(item.WorksetBinding.Inputs, func(input ArtifactRef) bool {
		return input.ID == source.ID && input.SHA256 == source.SHA256
	}) {
		return fmt.Errorf("choose an observed key from the assigned inputs")
	}
	return replaceJSONPointer(document, fixedCollectionPointerTokens(issue.Pointer), selected)
}
