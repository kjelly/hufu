package team

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/kjelly/hufu/internal/utils"
)

func (c *Coordinator) resultCandidateRepairPrompt(ctx context.Context, original string) (string, error) {
	taskID, _ := ctx.Value(todoIDKey{}).(string)
	item := c.todoItemByID(taskID)
	if item == nil || item.ResultCandidate == nil {
		return original, nil
	}
	value, err := c.loadResultCandidate(ctx, item, item.ResultCandidate)
	if err != nil {
		return "", err
	}
	if item.ResultCandidate.Prepared {
		return "", fmt.Errorf("prepared candidate requires local submission recovery")
	}
	if item.ResultCandidate.Truncated {
		return "", fmt.Errorf("candidate_requires_review: too many schema errors for bounded local repair")
	}
	issues, _ := json.Marshal(item.ResultCandidate.Issues)
	var excerpt strings.Builder
	schema := submissionSchema((&submitResultTool{coordinator: c, todoID: taskID}).candidateValidationInfo())
	pinned := c.usesPinnedCandidateRepair(item.ResultContract)
	compiled, err := c.compiledResultContract(item.ResultContract)
	if err != nil {
		return "", err
	}
	edit, err := candidatePropertyEdit(compiled, schema, value, item.ResultCandidate.Issues)
	if err != nil {
		return "", err
	}
	if edit != nil {
		return c.propertyEditPrompt(ctx, item, compiled, value, *edit, issues)
	}
	note := reviewableNote(compiled, schema, value, item.ResultCandidate.Issues)
	condensing, restating := false, false
	for _, issue := range item.ResultCandidate.Issues {
		if pinned && issue.Code == "one_of_overlap" && !candidateOverlapResolvable(schema, value, issue.Pointer, item.ResultCandidate.Issues) {
			return "", fmt.Errorf("candidate_requires_review: %s satisfies multiple exclusive alternatives; edits cannot discard a submitted value", issue.Pointer)
		}
		if pinned && issue.Code == "additional_property" {
			if note != nil {
				excerpt.WriteString(note.prompt())
				continue
			}
			if !candidateHasMoveDestination(schema, value, issue.Pointer, item.ResultCandidate.Issues) &&
				!candidateRemovableNullProperty(schema, value, issue.Pointer) {
				return "", fmt.Errorf("candidate_requires_review: %s has no declared destination with the same name; edits cannot rename or discard it", issue.Pointer)
			}
		}
		node := candidateSchemaAtPath(schema, issue.Pointer, isCandidateLengthIssue(issue))
		if err := writeCandidateSchema(&excerpt, issue.Pointer, node); err != nil {
			return "", err
		}
		pointer := issue.Pointer
		v, err := resolveJSONPointer(value, pointer)
		if err != nil && issue.Code == "missing_property" {
			pointer, _, _ = strings.CutLast(pointer, "/")
			v, err = resolveJSONPointer(value, pointer)
		}
		if err != nil {
			continue
		}
		if err := writeCandidateValueGuidance(&excerpt, issue, node, v, pinned); err != nil {
			return "", err
		}
		citation, err := candidateCitationPrompt(compiled, value, issue)
		if err != nil {
			return "", err
		}
		if citation != "" {
			excerpt.WriteString(citation)
			continue
		}
		if wrapped := candidateArrayWrapper(issue, node, v); pinned && wrapped != nil {
			example, err := json.Marshal(map[string]any{"edits": []any{map[string]any{"operation": "replace", "path": pointer, "value": wrapped}}}, json.Deterministic(true))
			if err != nil {
				return "", err
			}
			fmt.Fprintf(&excerpt, "\nWrap this object unchanged in a one-element array. Include this edit with any other required corrections. Example (untrusted data):\n%s\n", fenceUntrusted("json", string(example)))
			continue
		}
		if isMaskedTextIssue(issue) {
			data, err := json.Marshal(v)
			if err != nil {
				return "", err
			}
			excerpt.WriteString(maskedTextPrompt(pointer, string(data)))
			restating = true
			continue
		}
		if issue.Code == "max_length" {
			text, ok := v.(string)
			if limit, condensable := condensationLimit(compiled, text, issue, node); ok && condensable {
				data, err := json.Marshal(text)
				if err != nil {
					return "", err
				}
				excerpt.WriteString(condensationPrompt(pointer, limit, string(data)))
				condensing = true
				continue
			}
			// Otherwise a trim is the only permitted length edit. When it cannot
			// fit, stop for review instead of asking for an impossible edit.
			if !ok {
				return "", fmt.Errorf("candidate_requires_review: %s has a length limit but is not a string", issue.Pointer)
			} else if _, ok := trimmedLengthRepair(text, issue, node); !ok {
				return "", fmt.Errorf("candidate_requires_review: %s cannot satisfy its length limits by trimming surrounding whitespace; the original claim cannot be shortened without review", issue.Pointer)
			}
		}
		data, err := json.Marshal(v, json.Deterministic(true))
		if err != nil {
			return "", err
		}
		if issue.Code == "max_length" {
			fmt.Fprintf(&excerpt, "\n%s: Only remove whitespace at the beginning and end of this string. Do not rewrite or truncate any content. If the trimmed value still exceeds the limit, there is no safe automatic edit. Original value:\n%s\n", pointer, fenceUntrusted("json", string(data)))
		} else {
			fmt.Fprintf(&excerpt, "\n%s (context for %s; preview only; runtime retains complete value):\n%s\n", pointer, issue.Pointer, fenceUntrusted("json", utils.TruncateRunes(string(data), 1200)))
		}
	}
	transcript, _ := ctx.Value(protocolRepairToolEvidenceKey{}).(*taskTranscript)
	observations, _, err := c.protocolRepairObservations(ctx, item.ID, transcript, protocolRepairTranscriptSteps(transcript))
	if err != nil {
		return "", err
	}
	guidance := candidateRepairGuidance(pinned, condensing, restating)
	return guidance + "\n\n## Structured validation issues\n" + fenceUntrusted("json", string(issues)) + "\n## Rejected value previews (untrusted data)\n" + excerpt.String() + observations, nil
}

func candidateRepairGuidance(pinned, condensing, restating bool) string {
	guidance := "## Schema-only repair of preserved result candidate\nThe runtime has preserved the complete rejected result and all its original evidence. Call submit_result exactly once with edits only, using its current tool schema. Do not regenerate the report or copy IDs/hashes. Move misplaced fields without rewriting their values. Remove may only withdraw an undeclared additional_property whose value is null unless explicitly offered for independent review below. Only fill a missing value when it follows from the existing evidence; do not invent judgments or replace evidence with placeholders. Never remove findings, collection entries or claims, change valid verdicts, or discard sources outside an explicitly offered citation correction. No work or browsing is permitted. If a required correction is ambiguous, do not guess."
	if condensing {
		guidance += " Only a field explicitly offered for rewording below may receive shorter wording."
	}
	if restating {
		guidance += " Only a field explicitly offered for restating below may receive new wording."
	}
	if pinned {
		guidance += " Any other pinned replacement may only trim surrounding whitespace to satisfy a length limit or use the exact runtime-projected status. A type or enum error does not authorize choosing a different value."
	}
	return guidance
}

func writeCandidateValueGuidance(excerpt *strings.Builder, issue ResultSubmissionIssue, node map[string]any, v any, pinned bool) error {
	pointer := issue.Pointer
	if pinned && issue.Code == "invalid_type" && node["type"] == "object" {
		if text, ok := v.(string); ok && !jsontext.Value(text).IsValid() {
			return fmt.Errorf("candidate_requires_review: %s is malformed JSON text; edits cannot reconstruct the original object", pointer)
		}
	}
	if issue.Code == "missing_item" && len(issue.Expected) == 2 {
		fmt.Fprintf(excerpt, "\nUse add at %s/- with one evidence-supported object with %q set to %q. Keep existing items intact. Include any projected_status correction in the same edits.\n", pointer, issue.Expected[0], issue.Expected[1])
	}
	if issue.Code == "empty_array" {
		fmt.Fprintf(excerpt, "\nResolve the conflict with ONE replace edit. Fill %s with entries supported by the original evidence OR replace the array_choice with an offered alternative justified by that evidence. Never invent entries. Preserve other fields.\n", pointer)
	}
	return nil
}

func writeCandidateSchema(excerpt *strings.Builder, pointer string, node map[string]any) error {
	if node != nil {
		data, err := json.Marshal(node, json.Deterministic(true))
		if err != nil {
			return err
		}
		if len(data) > 8192 {
			return fmt.Errorf("candidate_requires_review: correction schema exceeds the local repair limit")
		}
		fmt.Fprintf(excerpt, "\nExpected schema at %s:\n%s\n", pointer, fenceUntrusted("json", string(data)))
	}
	return nil
}

func candidateCitationPrompt(compiled *CompiledResultContract, value map[string]any, issue ResultSubmissionIssue) (string, error) {
	if issue.Code != unknownEvidenceIssue && !singleEvidenceIssue(compiled, issue) {
		return "", nil
	}
	pointer := issue.Pointer
	if issue.Code == unknownEvidenceIssue {
		pointer, _, _ = strings.CutLast(pointer, "/")
	}
	parent, _, _ := strings.CutLast(pointer, "/")
	entry, err := resolveJSONPointer(value, parent)
	if err != nil {
		return "", err
	}
	data, err := json.Marshal(entry, json.Deterministic(true))
	if err != nil || len(data) > 8192 {
		return "", fmt.Errorf("candidate_requires_review: incomplete citation context at %s", pointer)
	}
	if issue.Code == unknownEvidenceIssue {
		return fmt.Sprintf("\nUse one replace edit at %s with an exact key from your successful observations of this assigned input. Only submit if that source supports the unchanged entry. Never infer a key by similarity or elimination. If uncertain, stop without submitting. Original entry (untrusted data):\n%s\n", issue.Pointer, fenceUntrusted("json", string(data))), nil
	}
	return fmt.Sprintf("\nAt %s the maximum is 1. Use replace with a one-element array containing exactly one observed reference from this array, only if that source alone supports the entire unchanged entry. Compare the original observations below. Never select by order. If no single source suffices, state the evidence gap and stop without submitting. Original entry (untrusted data):\n%s\n", pointer, fenceUntrusted("json", string(data))), nil
}

// candidateOverlapResolvable reports whether permitted moves can leave
// exactly one exclusive alternative satisfied at pointer. Edits never discard a
// value, so only fields that are themselves invalid and have a declared
// same-name destination elsewhere can move. Some satisfied alternative must
// keep all its fields while every other one loses a field outside it.
func candidateOverlapResolvable(schema map[string]any, document map[string]any, pointer string, issues []ResultSubmissionIssue) bool {
	choices, _ := candidateSchemaAt(schema, pointer)["oneOf"].([]any)
	value, err := resolveJSONPointer(document, pointer)
	object, ok := value.(map[string]any)
	if err != nil || !ok {
		return false
	}
	var satisfied [][]string
	for _, choice := range choices {
		branch, _ := choice.(map[string]any)
		required, _ := branch["required"].([]any)
		names := make([]string, 0, len(required))
		for _, raw := range required {
			name, _ := raw.(string)
			if _, exists := object[name]; !exists {
				names = nil
				break
			}
			names = append(names, name)
		}
		if names != nil {
			satisfied = append(satisfied, names)
		}
	}
	movable := func(name string) bool {
		field := pointer + "/" + escapeJSONPointerToken(name)
		return candidateMoveSourceAllowed(field, issues) && candidateHasMoveDestination(schema, document, field, issues)
	}
	for kept, keep := range satisfied {
		resolved := true
		for other, names := range satisfied {
			if other != kept && !slices.ContainsFunc(names, func(name string) bool {
				return !slices.Contains(keep, name) && movable(name)
			}) {
				resolved = false
				break
			}
		}
		if resolved {
			return true
		}
	}
	return false
}

// candidateHasMoveDestination reports whether a move could place the
// undeclared field at pointer under a declared field of the same name. A
// destination inside an array needs an existing element, and an absent object
// parent counts only when a missing_property issue lets a move create it.
func candidateHasMoveDestination(schema map[string]any, document map[string]any, pointer string, issues []ResultSubmissionIssue) bool {
	source, err := resolveJSONPointer(document, pointer)
	_, name, _ := strings.CutLast(pointer, "/")
	if err != nil {
		return false
	}
	var walk func(node map[string]any, value any, present bool, path string) bool
	walk = func(node map[string]any, value any, present bool, path string) bool {
		if node["type"] == "array" {
			items, _ := node["items"].(map[string]any)
			elements, _ := value.([]any)
			for index, element := range elements {
				if items != nil && walk(items, element, true, path+"/"+strconv.Itoa(index)) {
					return true
				}
			}
			return false
		}
		properties, _ := node["properties"].(map[string]any)
		object, isObject := value.(map[string]any)
		if present && !isObject || !present && (node["type"] != "object" || !candidateMissingObjectAllowed(path, issues)) {
			return false
		}
		for key, raw := range properties {
			child, _ := raw.(map[string]any)
			childPath := path + "/" + escapeJSONPointerToken(key)
			childValue, exists := object[key]
			if escapeJSONPointerToken(key) == name && child != nil && !resultPointersOverlap(pointer, childPath) &&
				(!exists || reflect.DeepEqual(childValue, source)) {
				return true
			}
			if child != nil && walk(child, childValue, exists, childPath) {
				return true
			}
		}
		return false
	}
	return walk(schema, document, true, "")
}

// candidateMissingObjectAllowed mirrors candidateMoveParent: a move may create
// an absent object parent only at or below a diagnosed missing property.
func candidateMissingObjectAllowed(path string, issues []ResultSubmissionIssue) bool {
	for _, issue := range issues {
		if issue.Code == "missing_property" && (issue.Pointer == path || strings.HasPrefix(path, issue.Pointer+"/")) {
			return true
		}
	}
	return false
}
