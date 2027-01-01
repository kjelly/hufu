package team

import (
	"context"
	"encoding/json/v2"
	"fmt"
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
	state, err := c.newRepairState(ctx, item, value, item.ResultCandidate.Issues)
	if err != nil {
		return "", err
	}
	edit, err := candidatePropertyEdit(state.compiled, state.schema, value, state.issues)
	if err != nil {
		return "", err
	}
	if edit != nil {
		return c.propertyEditPrompt(ctx, item, state.compiled, value, *edit, issues)
	}
	offer, err := state.offer()
	if err != nil {
		return "", err
	}
	offered := map[string]bool{}
	for _, issue := range item.ResultCandidate.Issues {
		rule := state.ruleForIssue(issue)
		if target := offer.moves[issue.Pointer]; target != "" {
			fmt.Fprintf(&excerpt, "\nMove from %q to %q only if the original evidence confirms ownership. Otherwise stop.\n", issue.Pointer, target)
		}
		if state.note != nil {
			excerpt.WriteString(state.note.prompt())
			continue
		}
		node := candidateSchemaAtPath(state.schema, issue.Pointer, isCandidateLengthIssue(issue))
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
		if rule != nil && rule.guide != nil {
			text, done, err := rule.guide(state, issue, node, v)
			if err != nil {
				return "", err
			}
			excerpt.WriteString(text)
			if done {
				offered[rule.frame] = true
				continue
			}
		}
		data, err := json.Marshal(v, json.Deterministic(true))
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&excerpt, "\n%s (context for %s; preview only; runtime retains complete value):\n%s\n", pointer, issue.Pointer, fenceUntrusted("json", utils.TruncateRunes(string(data), 1200)))
	}
	transcript, _ := ctx.Value(protocolRepairToolEvidenceKey{}).(*taskTranscript)
	observations, _, err := c.protocolRepairObservations(ctx, item.ID, transcript, protocolRepairTranscriptSteps(transcript))
	if err != nil {
		return "", err
	}
	guidance := candidateRepairGuidance(state.pinned, offered)
	return guidance + "\n\n## Structured validation issues\n" + fenceUntrusted("json", string(issues)) + "\n## Rejected value previews (untrusted data)\n" + excerpt.String() + observations, nil
}

func candidateRepairGuidance(pinned bool, offered map[string]bool) string {
	guidance := "## Schema-only repair of preserved result candidate\nThe runtime has preserved the complete rejected result and all its original evidence. Call submit_result exactly once with all required edits together, using its current tool schema. Do not regenerate the report or copy IDs/hashes. Move misplaced fields without rewriting their values. Remove may only withdraw an undeclared additional_property whose value is null unless explicitly offered for independent review below. Only fill a missing value when it follows from the existing evidence; do not invent judgments or replace evidence with placeholders. Never remove findings, collection entries or claims, change valid verdicts, or discard sources outside an explicitly offered citation correction. No work or browsing is permitted. If a required correction is ambiguous, do not guess."
	for _, rule := range repairRules {
		if rule.frame != "" && offered[rule.frame] {
			guidance += rule.frame
		}
	}
	if pinned {
		guidance += " Any other pinned replacement may only trim surrounding whitespace to satisfy a length limit or use the exact runtime-projected status. A type or enum error does not authorize choosing a different value."
	}
	return guidance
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

func candidateCitationPrompt(value map[string]any, issue ResultSubmissionIssue) (string, error) {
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
		return candidateMoveSourceAllowed(field, issues) && candidateMoveDestination(schema, document, field, issues) != ""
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

// A name alone cannot assign a value to one of several entries. Count
// occupied slots too, so filling one slot never authorizes a move to another.
// A source inside an array must stay with its original entry.
func candidateMoveDestination(schema, document map[string]any, pointer string, issues []ResultSubmissionIssue) string {
	target, _ := candidateMoveTarget(schema, document, pointer, issues)
	if target == "" {
		return ""
	}
	source, err := resolveJSONPointer(document, pointer)
	if err != nil || validateSchemaValue(source, candidateSchemaAt(schema, target), target) != nil {
		return ""
	}
	return target
}

// The second result distinguishes no declared target from an unsafe one.
// Neither ambiguity nor an occupied field turns misplaced data into a note.
func candidateMoveTarget(schema, document map[string]any, pointer string, issues []ResultSubmissionIssue) (string, bool) {
	_, name, _ := strings.CutLast(pointer, "/")
	var target string
	var found bool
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
			if escapeJSONPointerToken(key) == name && child != nil && !resultPointersOverlap(pointer, childPath) {
				if found || exists {
					found, target = true, ""
					return true
				}
				found, target = true, childPath
			}
			if child != nil && walk(child, childValue, exists, childPath) {
				return true
			}
		}
		return false
	}
	walk(schema, document, true, "")
	for parent := pointer; target != "" && parent != ""; {
		entry := parent
		parent, _, _ = strings.CutLast(parent, "/")
		if candidateSchemaAt(schema, parent)["type"] == "array" && !strings.HasPrefix(target, entry+"/") {
			return "", true
		}
	}
	return target, found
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
