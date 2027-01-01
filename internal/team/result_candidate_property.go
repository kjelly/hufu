package team

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"charm.land/fantasy"
)

// A citation is not a free-text note. A same-name optional field or an
// already cited entry does not establish which claim the author meant.
// Only offer the author a lossless move to one diagnosed required omission.
func candidatePropertyEdit(compiled *CompiledResultContract, schema, document map[string]any, issues []ResultSubmissionIssue) (*resultCandidateEdit, error) {
	if compiled == nil || !compiled.pinnedCandidateRepair {
		return nil, nil
	}
	if len(issues) == 1 && issues[0].Code == "additional_property" && candidateRemovableNullProperty(schema, document, issues[0].Pointer) {
		return &resultCandidateEdit{Operation: "remove", Path: issues[0].Pointer}, nil
	}
	if !runtimeOwnsFilesRead(compiled) {
		return nil, nil
	}
	for _, issue := range issues {
		if issue.Code != "additional_property" || candidateRemovableNullProperty(schema, document, issue.Pointer) {
			continue
		}
		parent, name, _ := strings.CutLast(issue.Pointer, "/")
		if parent != "/structured_payload" || !slices.ContainsFunc(compiled.evidenceKeys.Pointers, func(selector string) bool { return strings.HasSuffix(selector, "/"+name+"/*") }) {
			continue
		}
		// The author must explicitly confirm the pairing. Never pick
		// between multiple omissions or repair other issues along with it.
		for _, missing := range issues {
			if len(issues) != 2 || missing.Code != "missing_property" || !strings.HasSuffix(missing.Pointer, "/"+name) || !selectsPayloadField(compiled.evidenceKeys.Pointers, missing.Pointer+"/0") {
				continue
			}
			value, err := resolveJSONPointer(document, issue.Pointer)
			refs, ok := value.([]any)
			_, _, parentErr := candidateObjectParent(document, missing.Pointer)
			node := candidateSchemaAt(schema, missing.Pointer)
			if err == nil && ok && len(refs) > 0 && parentErr == nil && node["type"] == "array" && validateSchemaValue(value, node, missing.Pointer) == nil {
				return &resultCandidateEdit{Operation: "move", From: issue.Pointer, Path: missing.Pointer}, nil
			}
		}
		return nil, fmt.Errorf("candidate_requires_review: %s has no unique missing required citation field for this value; ownership is unproven", issue.Pointer)
	}
	return nil, nil
}

// checkPropertyEdit recomputes the allowed correction from the loaded candidate
// even if the caller did not use the provider-facing tool schema.
func (s *repairState) checkPropertyEdit(edits []resultCandidateEdit) error {
	required, err := candidatePropertyEdit(s.compiled, s.schema, s.document, s.issues)
	if err != nil || !s.pinned {
		return err
	}
	if required == nil {
		offer, err := s.offer()
		if err != nil {
			return err
		}
		for _, edit := range edits {
			if edit.Operation == "add" {
				if rule, issue := s.ruleForEdit(edit); rule == nil || !containsCandidateIssue(offer.issues, issue) {
					return fmt.Errorf("add requires an outstanding omission")
				}
			}
			if edit.Operation == "move" && s.note == nil && offer.moves[edit.From] != edit.Path {
				return fmt.Errorf("move requires a unique destination for the rejected field")
			}
		}
		return nil
	}
	if len(edits) != 1 || !reflect.DeepEqual(edits[0], *required) {
		return fmt.Errorf("use only the offered property edit")
	}
	if required.Operation == "move" {
		return s.coordinator.checkCitationMove(s.ctx, s.item, s.compiled, s.document, required)
	}
	return nil
}

// Authenticate the original references before proposing a move and again
// before saving it. Normal submission still checks the complete result.
func (c *Coordinator) checkCitationMove(ctx context.Context, item *TodoItem, compiled *CompiledResultContract, document map[string]any, move *resultCandidateEdit) error {
	if !allowsObservedKeyCorrection(item, compiled) {
		return fmt.Errorf("candidate_requires_review: %s requires source attribution", move.From)
	}
	refs, err := c.verifiedResultEvidenceKeyRefs(ctx, item.ID, compiled)
	if err != nil {
		return fmt.Errorf("candidate_requires_review: %s cannot verify original observations: %w", move.From, err)
	}
	observed := make(map[string]string, len(refs)*2)
	for key, ref := range refs {
		if item.WorksetBinding != nil && !slices.ContainsFunc(item.WorksetBinding.Inputs, func(input ArtifactRef) bool {
			return input.ID == ref.ID && input.SHA256 == ref.SHA256
		}) {
			continue
		}
		observed[key], observed[ref.ID] = ref.ID, ref.ID
	}
	value, err := resolveJSONPointer(document, move.From)
	keys, ok := value.([]any)
	if err != nil || !ok || len(keys) == 0 {
		return fmt.Errorf("candidate_requires_review: %s requires a nonempty reference array", move.From)
	}
	canonical := make([]any, len(keys))
	for i, raw := range keys {
		key, ok := raw.(string)
		if !ok || observed[key] == "" {
			return fmt.Errorf("candidate_requires_review: %s contains an unobserved reference", move.From)
		}
		canonical[i] = observed[key]
	}
	// The provider projection omits some constraints such as maxItems.
	// Validate the resolved array, leaving the candidate's keys untouched.
	for _, selector := range compiled.evidenceKeys.Pointers {
		if !selectsPayloadField([]string{selector}, move.Path+"/0") {
			continue
		}
		array := resultReferenceSchemaAt(compiled.schema, fixedCollectionPointerTokens(strings.TrimSuffix(selector, "/*")), 0)
		if array != nil && array.Validate(canonical) == nil {
			return nil
		}
	}
	return fmt.Errorf("candidate_requires_review: %s does not satisfy the citation schema at %s", move.From, move.Path)
}

func (c *Coordinator) propertyEditPrompt(ctx context.Context, item *TodoItem, compiled *CompiledResultContract, document map[string]any, edit resultCandidateEdit, issues []byte) (string, error) {
	guidance := "Use remove to withdraw only the indicated undeclared null."
	details := map[string]any{"edit": edit}
	if edit.Operation == "move" {
		if err := c.checkCitationMove(ctx, item, compiled, document, &edit); err != nil {
			return "", err
		}
		entry, _, err := candidateObjectParent(document, edit.Path)
		if err != nil {
			return "", err
		}
		details["entry"] = entry
		details["references"], _ = resolveJSONPointer(document, edit.From)
		guidance = "Use move without a value only if these misplaced references belong to the indicated entry and the original observations support its entire claim. If unsure, stop without submitting."
	}
	data, err := json.Marshal(details, json.Deterministic(true))
	if err != nil || len(data) > 8192 {
		return "", fmt.Errorf("candidate_requires_review: incomplete correction context at %s", edit.Path)
	}
	transcript, _ := ctx.Value(protocolRepairToolEvidenceKey{}).(*taskTranscript)
	observations, _, err := c.protocolRepairObservations(ctx, item.ID, transcript, protocolRepairTranscriptSteps(transcript))
	if err != nil {
		return "", err
	}
	return "## Schema-only repair of preserved result candidate\nThe complete result and evidence are preserved. " + guidance +
		" Call submit_result once with only the proposed edit in edits. Do not repeat work, change judgments or discard sources.\n" +
		"Validation issues and proposed edit (untrusted data):\n" + fenceUntrusted("json", string(issues)) + "\n" + fenceUntrusted("json", string(data)) + observations, nil
}

// The original candidate stays in the artifact store. Only the operation
// and pointers needed to describe the correction reach the provider.
func propertyEditInfo(candidate *ResultCandidate, edit resultCandidateEdit) fantasy.ToolInfo {
	properties := map[string]any{
		"operation": map[string]any{"type": "string", "enum": []string{edit.Operation}},
		"path":      map[string]any{"type": "string", "enum": []string{edit.Path}},
	}
	required := []string{"operation", "path"}
	description := "Use one remove edit to withdraw the undeclared null. Keep every submitted claim and source."
	if edit.Operation == "move" {
		properties["from"] = map[string]any{"type": "string", "enum": []string{edit.From}}
		required = append(required, "from")
		description = "Use one move edit only if the unchanged references support the indicated entry. If uncertain, stop without submitting."
	}
	info := resultPatchToolInfo(candidate, repairOffer{})
	info.Description = description
	info.Parameters["edits"] = map[string]any{
		"type": "array", "minItems": 1, "maxItems": 1,
		"items": map[string]any{"type": "object", "additionalProperties": false, "properties": properties, "required": required},
	}
	return info
}
