package team

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"
	"slices"

	"charm.land/fantasy"
)

func validateSubmissionFieldPresence(raw string, info fantasy.ToolInfo) *toolArgumentSchemaError {
	var fields map[string]jsontext.Value
	if json.Unmarshal([]byte(raw), &fields) != nil {
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		if _, allowed := info.Parameters[name]; !allowed {
			return &toolArgumentSchemaError{Path: "$." + name, Expected: "declared property", Actual: "additional property", schema: submissionSchema(info), schemaPath: "$"}
		}
	}
	return nil
}

// Submission fields are a versioned contract choice, not a heuristic based on
// the agent name or its prose. Required runtime assertions always remain visible.
func compileResultSubmissionFields(root map[string]any) ([]string, error) {
	raw, ok := root["x-hufu-submission-fields"]
	if !ok {
		return nil, nil
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var fields []string
	if err := json.Unmarshal(data, &fields); err != nil || len(fields) == 0 {
		return nil, fmt.Errorf("x-hufu-submission-fields must be a nonempty array of field names")
	}
	allowed := submitResultToolInfo(taskResultSubmissionContract{AllowArtifacts: true, AllowEvidence: true}).Parameters
	for i, field := range fields {
		if field != "structured_payload" && allowed[field] == nil || slices.Contains(fields[:i], field) {
			return nil, fmt.Errorf("x-hufu-submission-fields: unknown or duplicate field %q", field)
		}
	}
	for _, field := range []string{"status", "summary", "structured_payload"} {
		if !slices.Contains(fields, field) {
			return nil, fmt.Errorf("x-hufu-submission-fields must include %q", field)
		}
	}
	return fields, nil
}

func projectResultSubmissionFields(info fantasy.ToolInfo, fields []string) fantasy.ToolInfo {
	if len(fields) != 0 {
		for name := range info.Parameters {
			if !slices.Contains(fields, name) && !slices.Contains(info.Required, name) {
				delete(info.Parameters, name)
			}
		}
	}
	return info
}

func localResultSubmissionInfo(coordinator *Coordinator, todoID string) fantasy.ToolInfo {
	ref, compiled, _ := coordinator.boundResultContract(todoID)
	info := modelFacingSubmitResultInfo(localResultSubmissionContract(coordinator, todoID), compiled)
	if compiled == nil || ref.Normalizer != "" {
		return info
	}
	payload, _ := info.Parameters["structured_payload"].(map[string]any)
	coordinator.advertiseEvidencePlan(todoID, payload, compiled.evidenceKeys.plan())
	if len(compiled.fixedCollections) > 0 {
		if plans, err := coordinator.fixedCollectionPlans(todoID); err == nil {
			describeSubmissionBounds(payload, submissionGuidanceSchema(*ref, compiled, plans))
		}
	}
	return info
}

func modelFacingSubmitResultInfo(contract taskResultSubmissionContract, compiled *CompiledResultContract) fantasy.ToolInfo {
	info := submitResultToolInfo(contract)
	if compiled == nil {
		return info
	}
	info = projectResultSubmissionFields(info, compiled.submissionFields)
	schema, _ := info.Parameters["structured_payload"].(map[string]any)
	advertiseSubmissionReferences(schema, compiled, false)
	if contract.ResultContract != nil && contract.ResultContract.Normalizer == "" && schema != nil && len(compiled.fixedCollections) == 0 {
		describeSubmissionBounds(schema, submissionGuidanceSchema(*contract.ResultContract, compiled, nil))
	}
	info.Parameters["structured_payload"] = providerResultIntegerStrings(schema, 0)
	if hasResultDecisions(compiled) {
		// A failed bound decision cannot provide a successful payload.
		// Successful results still pass the full contract in Run/commit.
		info.Required = []string{"status", "summary"}
		info.Description += " For a bound-decision task that cannot settle its required decisions, submit status=blocked and summary, omitting structured_payload and any unavailable success-only fields. Success and completed_with_gaps still require the complete validated payload."
	}
	return info
}

// Only the local view tool issues evidence keys. Both transports can restore
// paths from an assigned workset before canonical validation.
func advertiseSubmissionReferences(schema map[string]any, compiled *CompiledResultContract, external bool) {
	if !external {
		advertiseResultEvidenceKeys(schema, compiled.evidenceKeys)
	}
	advertiseResultWorksetPaths(schema, compiled.worksetPaths)
}

// All submission views start from the same model-owned constraints. Rewrite
// references before describing or checking bounds: short issued keys are not
// subject to canonical artifact ID or restored path limits.
func submissionGuidanceSchema(ref ResultContractRef, compiled *CompiledResultContract, plans []resultFixedCollectionPlan) map[string]any {
	schema := fixedCollectionPayloadSchema(ref, compiled, plans, false, true)
	advertiseSubmissionReferences(schema, compiled, false)
	return schema
}

// Candidate validation retains all issued collection keys even when a provider's
// portable tool schema must omit them because of its schema-size limit.
func (t *submitResultTool) candidateValidationInfo() fantasy.ToolInfo {
	c := t.coordinator
	info := localResultCandidateValidationInfo(c, t.todoID)
	if c == nil {
		return info
	}
	ref, compiled, err := c.boundResultContract(t.todoID)
	if err != nil || compiled == nil || !compiled.pinnedCandidateRepair || ref.Normalizer != "" {
		return info
	}
	plans, err := c.fixedCollectionPlans(t.todoID)
	if err != nil {
		return info
	}
	guidance := submissionGuidanceSchema(*ref, compiled, plans)
	payload, _ := info.Parameters["structured_payload"].(map[string]any)
	var evidence []string
	if runtimeOwnsFilesRead(compiled) {
		evidence = compiled.evidenceKeys.Pointers
	}
	visitSubmissionFields(payload, guidance, "", func(target, source map[string]any, path string) {
		copyCandidateConstraints(target, source, evidence, path)
		// Portable tools omit tuple offsets. If bounded guidance couldn't
		// restore one, the tail cannot safely describe any candidate index.
		if target["type"] == "array" {
			array := resultReferenceSchemaAt(compiled.schema, fixedCollectionPointerTokens(path), 0)
			prefix, _ := target["prefixItems"].([]any)
			if array != nil && len(array.PrefixItems) != len(prefix) {
				delete(target, "items")
			}
		}
	})
	return info
}

// Keep the provider-portable shape, including omitted runtime-owned fields and
// keyed collections. Add local constraints that operate on that same shape:
// string bounds, single observed references and visible exclusive choices.
func copyCandidateConstraints(target, source map[string]any, evidence []string, path string) {
	if target == nil || source == nil {
		return
	}
	if prefix := source["prefixItems"]; prefix != nil {
		target["prefixItems"] = prefix
	}
	if target["type"] == "array" && slices.Contains(evidence, path+"/*") {
		minimum, _ := schemaInt(source["minItems"])
		maximum, _ := schemaInt(source["maxItems"])
		if minimum == 1 && maximum == 1 {
			target["maxItems"] = 1
		}
	}
	if target["type"] == "string" {
		copyCandidateStringBounds(target, source)
	}
	if target["type"] == "object" && target["additionalProperties"] == nil {
		values, _ := source["additionalProperties"].(map[string]any)
		if bounds := candidateMappingStringBounds(values); len(bounds) > 0 {
			target["additionalProperties"] = bounds
		}
	}
}

// candidateMappingStringBounds restores only the paths to bounded strings in
// a map value omitted by the portable schema, including nested mappings. Leave other constraints to
// canonical validation; retain the array type for candidate pointer traversal.
func candidateMappingStringBounds(source map[string]any) map[string]any {
	switch source["type"] {
	case "string":
		bounds := map[string]any{}
		copyCandidateStringBounds(bounds, source)
		return bounds
	case "object":
		properties, _ := source["properties"].(map[string]any)
		children := map[string]any{}
		for name, raw := range properties {
			child, _ := raw.(map[string]any)
			if shape := candidateMappingStringBounds(child); len(shape) > 0 {
				children[name] = shape
			}
		}
		shape := map[string]any{}
		// A nested mapping applies to keys that no named property declares.
		values, _ := source["additionalProperties"].(map[string]any)
		if nested := candidateMappingStringBounds(values); len(nested) > 0 {
			for name := range properties {
				if _, ok := children[name]; !ok {
					children[name] = map[string]any{}
				}
			}
			shape["additionalProperties"] = nested
		}
		if len(children) > 0 {
			shape["properties"] = children
		}
		if len(shape) > 0 {
			return shape
		}
	case "array":
		items, _ := source["items"].(map[string]any)
		if shape := candidateMappingStringBounds(items); len(shape) > 0 {
			return map[string]any{"type": "array", "items": shape}
		}
	}
	return nil
}

// copyCandidateStringBounds copies both bounds so a trim that empties a
// value is rejected locally instead of being prepared for canonical admission.
func copyCandidateStringBounds(target, source map[string]any) {
	for _, keyword := range []string{"minLength", "maxLength"} {
		if limit, ok := source[keyword]; ok {
			target[keyword] = limit
		}
	}
}

func localResultCandidateValidationInfo(c *Coordinator, taskID string) fantasy.ToolInfo {
	info := localResultSubmissionInfo(c, taskID)
	if c == nil {
		return info
	}
	ref, compiled, err := c.boundResultContract(taskID)
	if err != nil || compiled == nil || len(compiled.fixedCollections) == 0 {
		return info
	}
	plans, err := c.fixedCollectionPlans(taskID)
	if err != nil {
		return info
	}
	schema := resultFixedCollectionPayloadSchema(*ref, compiled, plans, false)
	advertiseSubmissionReferences(schema, compiled, false)
	info.Parameters["structured_payload"] = providerResultIntegerStrings(schema, 0)
	return info
}

func (t *submitResultTool) usesSubmissionProjection() bool {
	if t.coordinator == nil {
		return false
	}
	_, compiled, err := t.coordinator.boundResultContract(t.todoID)
	return err == nil && compiled != nil && len(compiled.submissionFields) > 0
}
