package team

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"charm.land/fantasy"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
)

const maxResultIssues = 16

// ResultSubmissionIssue carries machine-readable JSON Pointers. Recovery never
// parses the human-facing error string to decide which fields it may change.
type ResultSubmissionIssue struct {
	Code     string   `json:"code"`
	Pointer  string   `json:"pointer"`
	Expected []string `json:"expected,omitempty"`
}

func submissionSchema(info fantasy.ToolInfo) map[string]any {
	return map[string]any{"type": "object", "properties": info.Parameters, "required": info.Required, "additionalProperties": false}
}

func resultSubmissionIssues(raw string, info fantasy.ToolInfo) ([]ResultSubmissionIssue, bool, error) {
	return resultSubmissionIssuesForSchema(raw, submissionSchema(info))
}

func resultSubmissionIssuesForSchema(raw string, sourceSchema map[string]any) ([]ResultSubmissionIssue, bool, error) {
	return submissionSchemaIssues(raw, sourceSchema, false)
}

func submissionSchemaIssues(raw string, sourceSchema map[string]any, candidate bool) ([]ResultSubmissionIssue, bool, error) {
	if _, err := decodeUniqueJSON([]byte(raw)); err != nil {
		return []ResultSubmissionIssue{{Code: "invalid_json", Pointer: ""}}, false, nil
	}
	value, err := decodeResultContractJSON([]byte(raw))
	if err != nil {
		return nil, false, err
	}
	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft2020)
	compiler.UseLoader(denyResultContractLoader{})
	const url = "hufu-submission:///arguments"
	encoded, err := json.Marshal(sourceSchema)
	if err != nil {
		return nil, false, err
	}
	document, err := decodeResultContractJSON(encoded)
	if err != nil {
		return nil, false, err
	}
	if err := compiler.AddResource(url, document); err != nil {
		return nil, false, err
	}
	schema, err := compiler.Compile(url)
	if err != nil {
		return nil, false, err
	}
	err = schema.Validate(value)
	if err == nil {
		return nil, false, nil
	}
	validation, ok := errors.AsType[*jsonschema.ValidationError](err)
	if !ok {
		return nil, false, err
	}
	var issues []ResultSubmissionIssue
	collectResultIssues(validation, &issues, candidate)
	slices.SortFunc(issues, func(a, b ResultSubmissionIssue) int {
		return strings.Compare(a.Pointer+"\x00"+a.Code, b.Pointer+"\x00"+b.Code)
	})
	truncated := len(issues) > maxResultIssues
	return issues[:min(len(issues), maxResultIssues)], truncated, nil
}

func collectResultIssues(e *jsonschema.ValidationError, issues *[]ResultSubmissionIssue, candidate bool) {
	// Bound traversal as well as presentation for hostile submissions.
	if len(*issues) > maxResultIssues {
		return
	}
	if len(e.Causes) > 0 {
		for _, cause := range e.Causes {
			collectResultIssues(cause, issues, candidate)
		}
		return
	}
	pointer := ""
	for _, token := range e.InstanceLocation {
		pointer += "/" + escapeJSONPointerToken(token)
	}
	appendIssue := func(code, path string, expected []string) {
		if len(*issues) <= maxResultIssues {
			*issues = append(*issues, ResultSubmissionIssue{Code: code, Pointer: path, Expected: expected})
		}
	}
	switch k := e.ErrorKind.(type) {
	case *kind.Required:
		for _, field := range slices.Sorted(slices.Values(k.Missing)) {
			appendIssue("missing_property", pointer+"/"+escapeJSONPointerToken(field), nil)
		}
	case *kind.AdditionalProperties:
		for _, field := range slices.Sorted(slices.Values(k.Properties)) {
			appendIssue("additional_property", pointer+"/"+escapeJSONPointerToken(field), nil)
		}
	case *kind.Type:
		appendIssue("invalid_type", pointer, k.Want)
	case *kind.MaxItems:
		if candidate {
			appendIssue("max_items", pointer, []string{strconv.Itoa(k.Want)})
		} else {
			appendIssue("invalid_schema", pointer, []string{fmt.Sprint(k.KeywordPath())})
		}
	case *kind.MaxLength:
		if candidate {
			appendIssue("max_length", pointer, []string{strconv.Itoa(k.Want)})
		} else {
			appendIssue("invalid_schema", pointer, []string{fmt.Sprint(k.KeywordPath())})
		}
	case *kind.OneOf:
		if candidate && len(k.Subschemas) > 1 {
			appendIssue("one_of_overlap", pointer, nil)
		} else {
			appendIssue("invalid_schema", pointer, []string{fmt.Sprint(k.KeywordPath())})
		}
	case *kind.Enum:
		var expected []string
		for _, value := range k.Want {
			if text, ok := value.(string); ok {
				expected = append(expected, text)
			} else if encoded, err := json.Marshal(value); err == nil {
				expected = append(expected, string(encoded))
			}
		}
		appendIssue("invalid_enum", pointer, expected)
	default:
		appendIssue("invalid_schema", pointer, []string{fmt.Sprint(e.ErrorKind.KeywordPath())})
	}
}

func (t *submitResultTool) candidateIssues(ctx context.Context, raw string) ([]ResultSubmissionIssue, bool, error) {
	info := t.candidateValidationInfo()
	root := submissionSchema(info)
	issues, truncated, err := submissionSchemaIssues(raw, root, true)
	if err != nil || truncated {
		return issues, truncated, err
	}
	issues, truncated = t.appendBoundMissingValueIssues(ctx, raw, root, issues)
	if truncated {
		return issues, true, nil
	}
	// A length repair pins the original report. Include a mechanically
	// determined status correction when its authored source is already present.
	document, err := decodeResultContractJSON([]byte(raw))
	if err != nil {
		return issues, truncated, nil
	}
	fields, _ := document.(map[string]any)
	status, _ := fields["status"].(string)
	if !taskResultStatusIsSuccessful(status) {
		return issues, truncated, nil
	}
	if artifacts := fields["artifacts"]; artifacts != nil {
		items, ok := artifacts.([]any)
		if !ok || len(items) > 0 {
			return issues, truncated, nil
		}
	}
	for _, assertion := range t.submissionContract().SubmissionTaskResultAssertions {
		if assertion.Op != "equals_by_items" || !repairableSubmissionRepresentation(assertion) {
			continue
		}
		projection, _ := decodeTaskResultItemsProjection(assertion.Value)
		suffix, ok := strings.CutPrefix(projection.Pointer, "/structured_payload/value/")
		if !ok {
			continue
		}
		path := "/structured_payload/" + suffix
		if candidateSchemaAt(root, path) == nil {
			continue
		}
		value, err := resolveJSONPointer(document, path)
		items, ok := value.([]any)
		if err != nil || !ok || len(items) > maxTaskResultAssertionItems {
			continue
		}
		expected := *projection.Empty
		if len(items) > 0 || slices.ContainsFunc(issues, func(i ResultSubmissionIssue) bool {
			return i.Code == "missing_item" && i.Pointer == path
		}) {
			expected = *projection.NonEmpty
		}
		if expected != status {
			if len(issues) == maxResultIssues {
				return issues, true, nil
			}
			issues = append(issues, ResultSubmissionIssue{Code: "projected_status", Pointer: "/status", Expected: []string{expected}})
		}
	}
	return issues, false, nil
}

// appendBoundMissingValueIssues surfaces omissions from the bound contract that
// portable schemas cannot express. Never authorize replacing existing entries.
func (t *submitResultTool) appendBoundMissingValueIssues(ctx context.Context, raw string, root map[string]any, issues []ResultSubmissionIssue) ([]ResultSubmissionIssue, bool) {
	if t.coordinator == nil || ctx == nil {
		return issues, false
	}
	ref, compiled, err := t.coordinator.boundResultContract(t.todoID)
	if err != nil || ref == nil || ref.Normalizer != "" || compiled == nil || compiled.schema == nil ||
		len(compiled.fixedCollections) > 0 || compiled.evidenceInputs.runtimeOwned() {
		return issues, false
	}
	if len(compiled.runtimeInputs) == 0 && !compiled.pinnedCandidateRepair {
		return issues, false
	}
	var envelope map[string]jsontext.Value
	if json.Unmarshal([]byte(raw), &envelope) != nil {
		return issues, false
	}
	rawPayload := bytes.TrimSpace(envelope["structured_payload"])
	if len(rawPayload) == 0 || rawPayload[0] != '{' {
		return issues, false
	}
	values, err := t.coordinator.resultRuntimeInputValuesWithContext(ctx, compiled, t.todoID)
	if err != nil {
		return issues, false
	}
	assembled, err := assembleResultRuntimeInputs(rawPayload, compiled.runtimeInputs, values)
	if err != nil {
		return issues, false
	}
	doc, err := decodeResultContractJSON(assembled)
	if err != nil {
		return issues, false
	}
	err = compiled.schema.Validate(doc)
	if err == nil {
		return issues, false
	}
	validation, ok := errors.AsType[*jsonschema.ValidationError](err)
	if !ok {
		return issues, false
	}
	var missing []ResultSubmissionIssue
	collectCanonicalMissingValues(validation, &missing)
	// A missing selector can make several "if" rules match. When the
	// portable shape is incomplete, only an independently verified tag
	// can extend the diagnostics for a purely model-authored contract.
	onlyTagged := len(compiled.runtimeInputs) == 0 && len(issues) != 0
	added := false
	for _, field := range missing {
		field.Pointer = "/structured_payload" + field.Pointer
		node := candidateSchemaAt(root, field.Pointer)
		if node == nil {
			continue
		}
		if field.Code == "contains" {
			if !compiled.pinnedCandidateRepair || slices.ContainsFunc(issues, func(i ResultSubmissionIssue) bool {
				return i.Code != "missing_property" || resultPointersOverlap(i.Pointer, field.Pointer)
			}) {
				continue
			}
			item, ok := missingTaggedItem(compiled.schema, root, doc, field)
			if !ok {
				continue
			}
			field = item
		} else if onlyTagged {
			continue
		}
		if field.Code == "empty_array" {
			if !compiled.pinnedCandidateRepair || node["type"] != "array" {
				continue
			}
			choice, ok := emptyArrayChoice(compiled.schema, root, doc, field.Pointer)
			if !ok {
				continue
			}
			if len(issues)+2 > maxResultIssues {
				return issues, true
			}
			issues = append(issues, choice)
		}
		if slices.ContainsFunc(issues, func(issue ResultSubmissionIssue) bool {
			return issue.Code == field.Code && issue.Pointer == field.Pointer
		}) {
			continue
		}
		if len(issues) >= maxResultIssues {
			return issues, true
		}
		issues = append(issues, field)
		added = true
	}
	if added {
		slices.SortFunc(issues, func(a, b ResultSubmissionIssue) int {
			return strings.Compare(a.Pointer+"\x00"+a.Code, b.Pointer+"\x00"+b.Code)
		})
	}
	return issues, false
}

func collectCanonicalMissingValues(e *jsonschema.ValidationError, issues *[]ResultSubmissionIssue) {
	if len(*issues) > maxResultIssues {
		return
	}
	// Failed alternatives do not establish which fields are required.
	switch e.ErrorKind.(type) {
	case *kind.Contains:
		if len(e.InstanceLocation) == 1 {
			*issues = append(*issues, ResultSubmissionIssue{Code: "contains", Pointer: "/" + escapeJSONPointerToken(e.InstanceLocation[0]), Expected: []string{e.SchemaURL}})
		}
		return
	case *kind.AnyOf, *kind.OneOf, *kind.MinContains, *kind.MaxContains, *kind.Not:
		return
	}
	if len(e.Causes) > 0 {
		for _, cause := range e.Causes {
			collectCanonicalMissingValues(cause, issues)
		}
		return
	}
	pointer := ""
	for _, token := range e.InstanceLocation {
		pointer += "/" + escapeJSONPointerToken(token)
	}
	if limit, ok := e.ErrorKind.(*kind.MinItems); ok && limit.Got == 0 {
		*issues = append(*issues, ResultSubmissionIssue{Code: "empty_array", Pointer: pointer, Expected: []string{strconv.Itoa(limit.Want)}})
		return
	}
	required, ok := e.ErrorKind.(*kind.Required)
	if !ok {
		return
	}
	for _, field := range slices.Sorted(slices.Values(required.Missing)) {
		if len(*issues) <= maxResultIssues {
			*issues = append(*issues, ResultSubmissionIssue{Code: "missing_property", Pointer: pointer + "/" + escapeJSONPointerToken(field)})
		}
	}
}

// Only a two-way collection rule identifies a conflicting choice. An ordinary
// minimum, a runtime selector or a partially populated list grants no edit.
func emptyArrayChoice(schema *jsonschema.Schema, root map[string]any, doc any, pointer string) (ResultSubmissionIssue, bool) {
	tokens := fixedCollectionPointerTokens(pointer)
	fields, ok := doc.(map[string]any)
	if !ok || len(tokens) != 2 {
		return ResultSubmissionIssue{}, false
	}
	for _, rule := range schema.AllOf {
		if rule.If == nil || len(rule.If.Properties) != 1 || rule.Then == nil || rule.Else == nil {
			continue
		}
		required, forbidden := rule.Then.Properties[tokens[1]], rule.Else.Properties[tokens[1]]
		if required == nil || required.MinItems == nil || *required.MinItems < 1 ||
			forbidden == nil || forbidden.MaxItems == nil || *forbidden.MaxItems != 0 || rule.If.Validate(doc) != nil {
			continue
		}
		for key, condition := range rule.If.Properties {
			path := "/structured_payload/" + escapeJSONPointerToken(key)
			selector := schema.Properties[key]
			current, present := fields[key].(string)
			if !present || condition.Const == nil || *condition.Const != current || selector == nil || selector.Enum == nil ||
				candidateSchemaAt(root, path)["type"] != "string" {
				continue
			}
			choice := ResultSubmissionIssue{Code: "array_choice", Pointer: path}
			for _, raw := range selector.Enum.Values {
				if value, ok := raw.(string); ok && value != current {
					choice.Expected = append(choice.Expected, value)
				}
			}
			return choice, len(choice.Expected) > 0
		}
	}
	return ResultSubmissionIssue{}, false
}

// A failed contains reports why each existing item failed to match. None
// of those items is necessarily wrong. Offer one append only for an active
// conditional rule with a single constant tag on a bounded model array.
func missingTaggedItem(schema *jsonschema.Schema, root map[string]any, doc any, failure ResultSubmissionIssue) (ResultSubmissionIssue, bool) {
	path := failure.Pointer
	tokens := fixedCollectionPointerTokens(path)
	if len(tokens) != 2 || len(failure.Expected) != 1 {
		return ResultSubmissionIssue{}, false
	}
	key := tokens[1]
	fields, _ := doc.(map[string]any)
	items, ok := fields[key].([]any)
	array := schema.Properties[key]
	if !ok || array == nil || array.MaxItems == nil || len(items) >= *array.MaxItems || candidateSchemaAt(root, path)["type"] != "array" {
		return ResultSubmissionIssue{}, false
	}
	for _, rule := range schema.AllOf {
		if rule.If == nil || rule.Then == nil || len(rule.If.Properties) != 1 || rule.If.Validate(doc) != nil {
			continue
		}
		target := rule.Then.Properties[key]
		if target == nil || target.Contains == nil || target.MinContains != nil || len(target.Contains.Properties) != 1 || target.Location != failure.Expected[0] {
			continue
		}
		// JSON Schema properties alone also matches a missing selector.
		// A pending selector edit must never authorize a speculative append.
		for selector, condition := range rule.If.Properties {
			selected, ok := fields[selector].(string)
			if !ok || condition.Const == nil || *condition.Const != selected {
				return ResultSubmissionIssue{}, false
			}
		}
		for tag, prop := range target.Contains.Properties {
			if prop.Const == nil || array.Items2020 == nil || !slices.Contains(array.Items2020.Required, tag) {
				continue
			}
			value, ok := (*prop.Const).(string)
			if ok && candidateSchemaAt(root, path+"/0/"+escapeJSONPointerToken(tag))["type"] == "string" {
				return ResultSubmissionIssue{Code: "missing_item", Pointer: path, Expected: []string{tag, value}}, true
			}
		}
	}
	return ResultSubmissionIssue{}, false
}
