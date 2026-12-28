package team

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"charm.land/fantasy"
)

type resultPatchBaseKey struct{}
type originalSubmitResultSizeKey struct{}

type resultCandidateEdit struct {
	Operation string         `json:"operation"`
	Path      string         `json:"path"`
	From      string         `json:"from,omitempty"`
	Value     jsontext.Value `json:"value,omitempty"`
}

func resultPatchToolInfo(candidate *ResultCandidate) fantasy.ToolInfo {
	errors, _ := json.Marshal(candidate.Issues)
	return fantasy.ToolInfo{Name: submitResultToolName, Description: "Repair the runtime-pinned rejected candidate. Submit only edits, never regenerate the report. Move preserves an existing value; add fills a missing property or appends one missing_item at the offered array path followed by /-; replace corrects an explicitly rejected unknown key using an observed key, selects one original reference for an explicitly offered citation correction, fills an explicitly rejected empty_array or corrects its conflicting array_choice, corrects an invalid scalar or wraps an object unchanged in a singleton array when explicitly offered; remove withdraws only an undeclared additional_property whose value is null. Only for explicitly offered undeclared text, move appends verbatim or remove proposes withdrawal of formatting noise, subject to independent review. Never overwrite valid fields. Runtime revalidates the complete result and evidence before committing. Issues: " + string(errors), Required: []string{"edits"}, Parameters: map[string]any{
		"edits": map[string]any{"type": "array", "minItems": 1, "maxItems": 16, "items": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"operation", "path"}, "properties": map[string]any{
			"operation": map[string]any{"type": "string", "enum": []string{"add", "replace", "move", "remove"}},
			"path":      map[string]any{"type": "string", "description": "Destination or target JSON Pointer in the COMPLETE submit_result arguments."},
			"from":      map[string]any{"type": "string", "description": "For move only: existing misplaced value's JSON Pointer."},
			"value":     map[string]any{"description": "For add/replace only: corrected value. Omit for move and remove."},
		}}},
		// Agent instructions ask for these on every submission. Neither can
		// change the preserved result, so repeating them must not void the edits.
		"status":  map[string]any{"type": "string", "description": "Optional. The preserved status always stands; it cannot change here."},
		"summary": map[string]any{"type": "string", "description": "Optional note about these edits. Not stored in the result."},
	}}
}

func (t *submitResultTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	if !claimResultSubmissionTurn(ctx) {
		return fantasy.WithResponseMetadata(fantasy.NewTextErrorResponse("only the first submit_result call in a model invocation is admitted"), resultSubmissionFailure{
			Version: 1, Reason: ignoredSiblingSubmission,
		}), nil
	}
	if t.candidate != nil {
		return t.runPatch(ctx, call)
	}
	var splitRejection *fantasy.ToolResponse
	ctx, call, splitRejection = t.prepareSplitPayloadCall(ctx, call)
	if splitRejection != nil {
		return *splitRejection, nil
	}
	response, err := t.runFull(ctx, call)
	// A schema-valid judgment can be reconsidered in the next bounded
	// worker step. There is no structural edit to pin.
	if _, mismatch := err.(*evidencePlanMismatch); mismatch {
		return response, nil
	}
	if err != nil || !response.IsError || t.coordinator == nil {
		return response, err
	}
	if reason := submissionFailureMetadata(response.Metadata); reason != "" && reason != RepairFailureInvalidSchema {
		return response, nil
	}
	item := t.coordinator.todoItemByID(t.todoID)
	if item == nil || item.ResultContract == nil {
		return response, nil
	}
	pinnedRepair := t.coordinator.usesPinnedCandidateRepair(item.ResultContract)
	if item.ResultContract.Normalizer != "" || t.coordinator.artifactStoreRootPath() == "" {
		return unpinnableResultSubmission(response, pinnedRepair), nil
	}
	originalSize, _ := ctx.Value(originalSubmitResultSizeKey{}).(int)
	if !pinnedRepair && len(call.Input) > resultCandidateMaxBytes {
		return response, nil
	}
	if pinnedRepair && max(len(call.Input), originalSize) > resultCandidateMaxBytes {
		return submissionFailureResponse(RepairFailureContract, "candidate_requires_review: rejected submission exceeds the candidate preservation limit; full resubmission is not allowed"), nil
	}
	// Capture only a structurally rejected object or one unknown evidence key.
	// Other evidence, policy and verification failures are never converted into
	// an automatic formatting repair.
	issues, truncated, diagnosticErr := t.candidateIssues(ctx, call.Input)
	if diagnosticErr == nil && pinnedRepair && !truncated && len(issues) == 0 {
		if issue := t.unknownEvidenceIssue(ctx, item, call.Input); issue != nil {
			issues = append(issues, *issue)
		}
	}
	if diagnosticErr != nil || len(issues) == 0 || !pinnedRepair && len(issues) == 1 && issues[0].Code == "projected_status" {
		return unpinnableResultSubmission(response, pinnedRepair), nil
	}
	diagnostic, _ := json.Marshal(struct {
		Issues    []ResultSubmissionIssue `json:"issues"`
		Truncated bool                    `json:"truncated,omitzero"`
	}{issues, truncated})
	response.Content += "\nSubmission diagnostics: " + string(diagnostic)
	value, decodeErr := decodeResultContractJSON([]byte(call.Input))
	_, isObject := value.(map[string]any)
	if issues[0].Code == "invalid_json" || decodeErr != nil || !isObject {
		return unpinnableResultSubmission(response, pinnedRepair), nil
	}
	if _, identityErr := submitResultRuntimeIdentityFromContext(ctx, t.coordinator, t.todoID); identityErr != nil {
		return unpinnableResultSubmission(response, pinnedRepair), nil
	}
	if _, saveErr := t.coordinator.saveResultCandidate(ctx, t.todoID, call.Input, issues, truncated, nil); saveErr != nil {
		if errors.Is(saveErr, errResultCandidatePinned) {
			return submissionFailureResponse(RepairFailureContract, saveErr.Error()), nil
		}
		return resultPersistenceFailure(fmt.Errorf("result_candidate_persistence_failed: %w", saveErr)), nil
	}
	// Strict mode ends every turn that saved a candidate. Existing schemas
	// still end the turn on length rejection so the next call uses edits.
	response.StopTurn = response.StopTurn || pinnedRepair || slices.ContainsFunc(issues, isCandidateLengthIssue)
	return response, nil
}

// A canonical rejection is authoritative even when the portable schema
// cannot explain it. Strict mode must never offer a replacement report just
// because it could not capture an edits-only candidate.
func unpinnableResultSubmission(response fantasy.ToolResponse, pinnedRepair bool) fantasy.ToolResponse {
	if !pinnedRepair {
		return response
	}
	return submissionFailureResponse(RepairFailureContract, "candidate_requires_review: rejected submission could not be pinned for edits-only repair; full resubmission is not allowed\n"+response.Content)
}

func isCandidateLengthIssue(issue ResultSubmissionIssue) bool { return issue.Code == "max_length" }

func (t *submitResultTool) runPatch(ctx context.Context, call fantasy.ToolCall) (response fantasy.ToolResponse, runErr error) {
	defer func() {
		response = tagSubmissionFailure(response, RepairFailureInvalidSchema)
		if submissionFailureMetadata(response.Metadata) == RepairFailureInvalidSchema {
			response.StopTurn = true
		}
	}()
	c := t.coordinator
	if c == nil {
		return submissionFailureResponse(RepairFailureSource, "candidate_unavailable"), nil
	}
	identity, err := submitResultRuntimeIdentityFromContext(ctx, c, t.todoID)
	if err != nil || identity.Attempt != t.candidate.Attempt {
		return submissionFailureResponse(RepairFailureSource, "candidate_stale"), nil
	}
	item := c.todoItemByID(t.todoID)
	value, err := c.loadResultCandidate(ctx, item, t.candidate)
	if err != nil {
		return submissionFailureResponse(RepairFailureSource, "candidate_stale: "+err.Error()), nil
	}
	if t.candidate.Prepared {
		return submissionFailureResponse(RepairFailureContract, "candidate already prepared; resume its local submission"), nil
	}
	if t.candidate.Truncated {
		return submissionFailureResponse(RepairFailureContract, "candidate_requires_review: diagnostic limit exceeded"), nil
	}
	if issue := validateToolArguments(call.Input, t.Info()); issue != nil {
		return fantasy.NewTextErrorResponse(buildToolSchemaValidationPrompt(submitResultToolName, issue, t.Info())), nil
	}
	patch, err := decodeCandidatePatch(call.Input)
	if err != nil {
		return fantasy.NewTextErrorResponse(err.Error()), nil
	}
	compiled, err := c.compiledResultContract(item.ResultContract)
	if err != nil {
		return submissionFailureResponse(RepairFailureSource, "candidate_unavailable: "+err.Error()), nil
	}
	pinnedRepair := c.usesPinnedCandidateRepair(item.ResultContract)
	schema := submissionSchema(t.candidateValidationInfo())
	note := reviewableNote(compiled, schema, value, t.candidate.Issues)
	if note != nil && len(patch.Edits) != 1 {
		return fantasy.NewTextErrorResponse("invalid_patch: expected exactly one note edit"), nil
	}
	if len(t.candidate.Issues) == 1 && t.candidate.Issues[0].Code == unknownEvidenceIssue {
		if err := c.correctUnknownEvidence(ctx, item, compiled, value, t.candidate.Issues[0], patch.Edits); err != nil {
			return fantasy.NewTextErrorResponse("invalid_patch: " + err.Error()), nil
		}
		patch.Edits = nil
	}
	var condensed []resultCondensation
	for _, edit := range patch.Edits {
		var field *resultCondensation
		if note != nil {
			field, err = note.apply(value, edit)
		} else {
			field, err = restateMaskedField(value, edit, t.candidate.Issues)
		}
		if err == nil && field == nil {
			field, err = condenseCandidateField(value, edit, t.candidate.Issues, schema, compiled)
		}
		if err != nil {
			return fantasy.NewTextErrorResponse("invalid_patch: " + err.Error()), nil
		}
		if field != nil {
			condensed = append(condensed, *field)
			continue
		}
		if slices.ContainsFunc(t.candidate.Issues, func(issue ResultSubmissionIssue) bool {
			return issue.Pointer == edit.Path && singleEvidenceIssue(compiled, issue)
		}) {
			if err := replaceCandidateEvidence(value, edit); err != nil {
				return fantasy.NewTextErrorResponse("invalid_patch: " + err.Error()), nil
			}
			continue
		}
		if err := applyResultCandidateEdit(value, edit, t.candidate.Issues, schema, pinnedRepair); err != nil {
			return fantasy.NewTextErrorResponse("invalid_patch: " + err.Error()), nil
		}
	}
	// A different status may retract the result.
	if patch.Status != nil && value["status"] != *patch.Status {
		return fantasy.NewTextErrorResponse("invalid_patch: status differs from the preserved result; omit it"), nil
	}
	data, err := json.Marshal(value, json.Deterministic(true))
	if err != nil {
		return fantasy.ToolResponse{}, err
	}
	if err := checkRewordings(t.candidate.Issues, condensed, string(data)); err != nil {
		return fantasy.NewTextErrorResponse("invalid_patch: " + err.Error()), nil
	}
	issues, truncated, err := t.candidateIssues(ctx, string(data))
	if err != nil {
		return fantasy.ToolResponse{}, err
	}
	if err := incompleteCandidateEdit(t.candidate.Issues, issues, truncated, len(condensed) > 0); err != nil {
		return fantasy.NewTextErrorResponse(err.Error()), nil
	}
	if rejection, err := c.reviewCondensations(ctx, item, t.candidate.Attempt, condensed); err != nil {
		return fantasy.ToolResponse{}, err
	} else if rejection != nil {
		return *rejection, nil
	}
	prepared, err := c.saveResultCandidate(ctx, t.todoID, string(data), issues, truncated, t.candidate)
	if err != nil {
		if errors.Is(err, errResultCandidateRedaction) {
			return fantasy.NewTextErrorResponse(err.Error()), nil
		}
		return resultPersistenceFailure(fmt.Errorf("persist candidate: %w", err)), nil
	}
	if len(issues) > 0 {
		encoded, _ := json.Marshal(issues)
		return fantasy.NewTextErrorResponse("invalid_schema: candidate preserved; remaining issues: " + string(encoded)), nil
	}
	wire, err := c.preparedResultCandidateArguments(ctx, c.todoItemByID(t.todoID), prepared)
	if err != nil {
		return submissionFailureResponse(RepairFailureSource, err.Error()), nil
	}
	call.Input = wire
	ctx = context.WithValue(ctx, originalSubmitResultInputKey{}, wire)
	// Use the same stored arguments as replay and the ordinary admission path.
	return t.runFull(context.WithValue(ctx, resultPatchBaseKey{}, prepared.SHA256), call)
}

func incompleteCandidateEdit(original, issues []ResultSubmissionIssue, truncated, reworded bool) error {
	if len(issues) == 0 && !truncated {
		return nil
	}
	// An append and its projected status are one correction. Never pin a
	// partial edit that could consume another slot or change the projection.
	if slices.ContainsFunc(original, func(i ResultSubmissionIssue) bool { return i.Code == "missing_item" }) {
		return errors.New("invalid_schema: supply the required item and any projected status together")
	}
	if reworded {
		encoded, _ := json.Marshal(issues)
		return fmt.Errorf("invalid_schema: condensed fields were not stored; remaining issues: %s", encoded)
	}
	return nil
}

type resultCandidatePatch struct {
	Edits   []resultCandidateEdit `json:"edits"`
	Status  *string               `json:"status"`
	Summary string                `json:"summary"`
}

func decodeCandidatePatch(input string) (resultCandidatePatch, error) {
	var patch resultCandidatePatch
	if _, err := decodeUniqueJSON([]byte(input)); err != nil {
		return patch, fmt.Errorf("invalid_json: %w", err)
	}
	if err := json.Unmarshal([]byte(input), &patch, json.RejectUnknownMembers(true)); err != nil {
		return patch, fmt.Errorf("invalid_patch: %w", err)
	}
	if err := validateCandidateEditSet(patch.Edits); err != nil {
		return patch, fmt.Errorf("invalid_patch: %w", err)
	}
	if patch.Status != nil && *patch.Status == TaskResultStatusSuccess {
		patch.Status = nil // It may describe the repair itself; the preserved status stands.
	}
	return patch, nil
}

func applyResultCandidateEdit(document map[string]any, edit resultCandidateEdit, issues []ResultSubmissionIssue, schema map[string]any, pinnedRepair bool) error {
	if edit.Path == "" || validateJSONPointer(edit.Path) != nil {
		return fmt.Errorf("invalid destination pointer")
	}
	if pinnedRepair && edit.Operation == "add" && edit.From == "" {
		for _, issue := range issues {
			if issue.Code != "missing_item" || edit.Path != issue.Pointer+"/-" || len(issue.Expected) != 2 {
				continue
			}
			parent, key, err := candidateObjectParent(document, issue.Pointer)
			if err != nil {
				return err
			}
			current, array := parent[key].([]any)
			proposed, err := decodeResultContractJSON(edit.Value)
			row, ok := proposed.(map[string]any)
			if !array || err != nil || !ok || row[issue.Expected[0]] != issue.Expected[1] {
				return fmt.Errorf("add must supply the missing item with its required tag")
			}
			parent[key] = append(current, row)
			return nil
		}
	}
	if edit.Operation == "move" {
		return moveResultCandidateValue(document, edit, issues, schema)
	}
	if edit.Operation == "remove" {
		return removeResultCandidateValue(document, edit, issues, schema)
	}
	if edit.Operation != "add" && edit.Operation != "replace" {
		return fmt.Errorf("unknown edit operation")
	}
	return correctResultCandidateValue(document, edit, issues, schema, pinnedRepair)
}

func removeResultCandidateValue(document map[string]any, edit resultCandidateEdit, issues []ResultSubmissionIssue, schema map[string]any) error {
	if edit.From != "" || len(edit.Value) != 0 {
		return fmt.Errorf("remove cannot specify from or value")
	}
	allowed := false
	for _, issue := range issues {
		if issue.Code == "additional_property" && issue.Pointer == edit.Path {
			allowed = true
			break
		}
	}
	if !allowed {
		return fmt.Errorf("remove requires a diagnosed additional_property at the target path")
	}
	if candidateSchemaAt(schema, edit.Path) != nil {
		return fmt.Errorf("remove cannot delete a declared schema property")
	}
	parent, key, err := candidateObjectParent(document, edit.Path)
	if err != nil {
		return err
	}
	v, exists := parent[key]
	if !exists || v != nil {
		return fmt.Errorf("remove only withdraws an undeclared property whose value is null")
	}
	delete(parent, key)
	return nil
}

func candidateRemovableNullProperty(schema, document map[string]any, pointer string) bool {
	if pointer == "" || validateJSONPointer(pointer) != nil || candidateSchemaAt(schema, pointer) != nil {
		return false
	}
	parent, key, err := candidateObjectParent(document, pointer)
	if err != nil {
		return false
	}
	v, exists := parent[key]
	return exists && v == nil
}

func moveResultCandidateValue(document map[string]any, edit resultCandidateEdit, issues []ResultSubmissionIssue, schema map[string]any) error {
	parent, key, err := candidateMoveParent(document, edit.Path, issues, schema)
	if err != nil {
		return err
	}
	_, present := parent[key]
	if edit.From == "" || len(edit.Value) != 0 || resultPointersOverlap(edit.From, edit.Path) || !candidateMoveSourceAllowed(edit.From, issues) {
		return fmt.Errorf("move must preserve a rejected value at disjoint pointers")
	}
	_, sourceName, _ := strings.CutLast(edit.From, "/")
	_, targetName, _ := strings.CutLast(edit.Path, "/")
	if sourceName != targetName {
		return fmt.Errorf("move cannot rename a field or collection key")
	}
	if candidateSchemaAt(schema, edit.Path) == nil {
		return fmt.Errorf("move destination is not a declared model field")
	}
	source, sourceKey, err := candidateObjectParent(document, edit.From)
	if err != nil {
		return err
	}
	v, exists := source[sourceKey]
	if !exists || present && !reflect.DeepEqual(parent[key], v) {
		return fmt.Errorf("move source missing or destination would overwrite data")
	}
	parent[key] = v
	delete(source, sourceKey)
	return nil
}

// A singleton wrapper changes only the container. The normal submission
// checks still validate the item and its evidence against the bound contract.
func candidateArrayWrapper(issue ResultSubmissionIssue, node map[string]any, value any) []any {
	items, _ := node["items"].(map[string]any)
	object, ok := value.(map[string]any)
	if issue.Code != "invalid_type" || node["type"] != "array" || items["type"] != "object" || !ok {
		return nil
	}
	return []any{object}
}

func singleEvidenceIssue(compiled *CompiledResultContract, issue ResultSubmissionIssue) bool {
	return runtimeOwnsFilesRead(compiled) && compiled.pinnedCandidateRepair &&
		issue.Code == "max_items" && slices.Equal(issue.Expected, []string{"1"}) &&
		selectsPayloadField(compiled.evidenceKeys.Pointers, issue.Pointer+"/0")
}

// Preserve the entire entry. Only the original worker chooses the citation;
// normal submission still authenticates it against the task's observations.
func replaceCandidateEvidence(document map[string]any, edit resultCandidateEdit) error {
	parent, key, err := candidateObjectParent(document, edit.Path)
	if err != nil {
		return err
	}
	original, _ := parent[key].([]any)
	var refs []string
	if edit.Operation != "replace" || edit.From != "" || len(original) < 2 ||
		json.Unmarshal(edit.Value, &refs) != nil || len(refs) != 1 || !slices.Contains(original, any(refs[0])) {
		return fmt.Errorf("candidate_requires_review: %s requires exactly one original evidence reference supporting the entire entry (maximum 1)", edit.Path)
	}
	parent[key] = []any{refs[0]}
	return nil
}

func repairArrayConflict(document map[string]any, edit resultCandidateEdit, issue ResultSubmissionIssue, schema map[string]any) error {
	if issue.Code == "array_choice" {
		var choice string
		if json.Unmarshal(edit.Value, &choice) != nil || !slices.Contains(issue.Expected, choice) {
			return fmt.Errorf("use an offered alternative for the conflicting array choice")
		}
		return replaceJSONPointer(document, fixedCollectionPointerTokens(edit.Path), choice)
	}
	parent, key, err := candidateObjectParent(document, edit.Path)
	if err != nil {
		return err
	}
	current, ok := parent[key].([]any)
	proposed, err := decodeResultContractJSON(edit.Value)
	items, array := proposed.([]any)
	if !ok || len(current) != 0 || candidateSchemaAt(schema, edit.Path)["type"] != "array" ||
		err != nil || !array || len(items) == 0 {
		return fmt.Errorf("empty_array repair may only fill a rejected empty array")
	}
	parent[key] = items
	return nil
}

func correctResultCandidateValue(document map[string]any, edit resultCandidateEdit, issues []ResultSubmissionIssue, schema map[string]any, pinnedRepair bool) error {
	if edit.Operation == "replace" && edit.From == "" {
		for _, issue := range issues {
			if issue.Pointer != edit.Path {
				continue
			}
			if pinnedRepair && (issue.Code == "array_choice" || issue.Code == "empty_array") {
				return repairArrayConflict(document, edit, issue, schema)
			}
			if pinnedRepair && issue.Code == "invalid_type" {
				parent, key, err := candidateObjectParent(document, edit.Path)
				if err != nil {
					return err
				}
				wrapped := candidateArrayWrapper(issue, candidateSchemaAt(schema, edit.Path), parent[key])
				proposed, err := decodeResultContractJSON(edit.Value)
				if wrapped == nil || err != nil || !reflect.DeepEqual(proposed, wrapped) {
					return fmt.Errorf("pinned type repair must wrap the unchanged object in a single-element array")
				}
				parent[key] = wrapped
				return nil
			}
			if issue.Code == "projected_status" {
				var status string
				if len(issue.Expected) != 1 || json.Unmarshal(edit.Value, &status) != nil || status != issue.Expected[0] {
					return fmt.Errorf("status must match the declared items projection")
				}
				document["status"] = status
				return nil
			}
			if issue.Code == "max_length" {
				return trimResultCandidateString(document, edit, issue, candidateSchemaAtPath(schema, edit.Path, true))
			}
		}
	}
	// A type or enum error diagnoses a representation mismatch; it does
	// not tell us which value preserves the model's original judgment.
	if pinnedRepair && edit.Operation == "replace" {
		return fmt.Errorf("pinned replacement requires an exact length trim or runtime-projected status")
	}
	parent, key, err := candidateObjectParent(document, edit.Path)
	if err != nil {
		return err
	}
	_, present := parent[key]
	code := "missing_property"
	if edit.Operation == "replace" {
		code = "invalid_type"
	}
	allowed := false
	for _, issue := range issues {
		if issue.Pointer == edit.Path && (issue.Code == code || edit.Operation == "replace" && issue.Code == "invalid_enum") {
			allowed = true
		}
	}
	if !allowed || edit.From != "" || len(edit.Value) == 0 || edit.Operation == "add" && present || edit.Operation == "replace" && !present {
		return fmt.Errorf("edit is outside the rejected fields")
	}
	if _, ok := parent[key].(map[string]any); ok {
		return fmt.Errorf("cannot replace an object")
	}
	if _, ok := parent[key].([]any); ok {
		return fmt.Errorf("cannot replace an array")
	}
	if candidateSchemaAt(schema, edit.Path) == nil {
		return fmt.Errorf("destination is not a declared model field")
	}
	v, err := decodeResultContractJSON(edit.Value)
	if err != nil {
		return err
	}
	parent[key] = v
	return nil
}

// A schema limit says nothing about meaning. Accept only a mechanically
// verifiable trim of the pinned string, never a paraphrase or truncation.
func trimResultCandidateString(document map[string]any, edit resultCandidateEdit, issue ResultSubmissionIssue, schema map[string]any) error {
	original, err := resolveJSONPointer(document, edit.Path)
	text, ok := original.(string)
	if err != nil || !ok || schema["maxLength"] == nil || len(issue.Expected) != 1 {
		return fmt.Errorf("length repair requires a bounded string at the rejected field")
	}
	trimmed, ok := trimmedLengthRepair(text, issue, schema)
	if !ok {
		return fmt.Errorf("length repair cannot fit the original content within its length limits by trimming surrounding whitespace")
	}
	value, err := decodeResultContractJSON(edit.Value)
	if replacement, ok := value.(string); err != nil || !ok || replacement != trimmed {
		return fmt.Errorf("length repair must preserve the original text except for surrounding whitespace")
	}
	return replaceJSONPointer(document, fixedCollectionPointerTokens(edit.Path), trimmed)
}

// trimmedLengthRepair returns the only length correction a candidate edit can
// make: the original text without surrounding whitespace, when that fits the
// rejected limit and the field's minLength. Content is never shortened, so any
// other overlength value needs review rather than a model turn.
func trimmedLengthRepair(text string, issue ResultSubmissionIssue, schema map[string]any) (string, bool) {
	if issue.Code != "max_length" || len(issue.Expected) != 1 {
		return "", false
	}
	limit, err := strconv.Atoi(issue.Expected[0])
	trimmed := strings.TrimSpace(text)
	length := utf8.RuneCountInString(trimmed)
	if err != nil || trimmed == text || length > limit {
		return "", false
	}
	if minimum, ok := schemaInt(schema["minLength"]); ok && length < minimum {
		return "", false
	}
	return trimmed, true
}

func candidateMoveSourceAllowed(pointer string, issues []ResultSubmissionIssue) bool {
	if pointer == "" || validateJSONPointer(pointer) != nil {
		return false
	}
	for _, issue := range issues {
		switch issue.Code {
		case "missing_item", "missing_property", "max_items", "empty_array", "array_choice", "max_length", "projected_status", "one_of_overlap", maskedTextIssue:
			continue
		}
		if issue.Pointer == pointer || strings.HasPrefix(issue.Pointer, pointer+"/") {
			return true
		}
	}
	return false
}

func candidateObjectParent(document any, pointer string) (map[string]any, string, error) {
	parent, key, ok := strings.CutLast(pointer, "/")
	if !ok {
		return nil, "", fmt.Errorf("invalid pointer")
	}
	v := document
	var err error
	if parent != "" {
		v, err = resolveJSONPointer(document, parent)
	}
	object, ok := v.(map[string]any)
	if err != nil || !ok {
		return nil, "", fmt.Errorf("destination parent must be an existing object")
	}
	key = strings.ReplaceAll(strings.ReplaceAll(key, "~1", "/"), "~0", "~")
	return object, key, nil
}

// A misplaced collection may have no destination container yet. Materialize
// only schema-declared object parents below a diagnosed missing property; no
// values, array membership or required sibling fields are synthesized.
func candidateMoveParent(document map[string]any, pointer string, issues []ResultSubmissionIssue, schema map[string]any) (map[string]any, string, error) {
	if parent, key, err := candidateObjectParent(document, pointer); err == nil {
		return parent, key, nil
	}
	tokens := fixedCollectionPointerTokens(pointer)
	parent := document
	path := ""
	for _, token := range tokens[:len(tokens)-1] {
		path += "/" + escapeJSONPointerToken(token)
		value, exists := parent[token]
		if !exists {
			node := candidateSchemaAt(schema, path)
			allowed := false
			for _, issue := range issues {
				if issue.Code == "missing_property" && (issue.Pointer == path || strings.HasPrefix(path, issue.Pointer+"/")) {
					allowed = true
				}
			}
			if !allowed || node["type"] != "object" {
				return nil, "", fmt.Errorf("move parent is not a declared missing object")
			}
			value = make(map[string]any)
			parent[token] = value
		}
		next, ok := value.(map[string]any)
		if !ok {
			return nil, "", fmt.Errorf("move parent must be an object")
		}
		parent = next
	}
	return parent, tokens[len(tokens)-1], nil
}

func candidateSchemaAt(schema map[string]any, pointer string) map[string]any {
	return candidateSchemaAtPath(schema, pointer, false)
}

func candidateSchemaAtPath(schema map[string]any, pointer string, allowAdditional bool) map[string]any {
	node := schema
	for _, token := range fixedCollectionPointerTokens(pointer) {
		if node["type"] == "array" {
			index, err := strconv.Atoi(token)
			if err != nil || index < 0 || strconv.Itoa(index) != token {
				return nil
			}
			node, _ = node["items"].(map[string]any)
		} else {
			properties, _ := node["properties"].(map[string]any)
			if property, declared := properties[token]; declared {
				node, _ = property.(map[string]any)
			} else if allowAdditional {
				node, _ = node["additionalProperties"].(map[string]any)
			} else {
				return nil
			}
		}
		if node == nil {
			return nil
		}
	}
	return node
}

func validateCandidateEditSet(edits []resultCandidateEdit) error {
	var changed []string
	for _, edit := range edits {
		paths := []string{edit.Path}
		if edit.Operation == "move" {
			paths = append(paths, edit.From)
		}
		for _, path := range paths {
			for _, prior := range changed {
				if resultPointersOverlap(prior, path) {
					return fmt.Errorf("overlapping edits require a new validated candidate version")
				}
			}
		}
		changed = append(changed, paths...)
	}
	return nil
}
