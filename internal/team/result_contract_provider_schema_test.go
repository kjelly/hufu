package team

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"charm.land/fantasy"
	"charm.land/fantasy/schema"
)

func TestResultGuidancePreservesVisibleConditionalConstraints(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, field string
		visible     bool
	}{
		{"model_field", "review_required", true},
		{"omitted_runtime_field", "receipt", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var schema map[string]any
			raw := `{"type":"object","properties":{"severity":{"type":"string"},"review_required":{"type":"boolean"}},"allOf":[{"if":{"properties":{"severity":{"const":"warning"}},"required":["severity"]},"then":{"properties":{"` + tc.field + `":{"const":true}},"required":["` + tc.field + `"]}}]}`
			if err := json.Unmarshal([]byte(raw), &schema); err != nil {
				t.Fatal(err)
			}
			guidance := projectResultGuidanceSchema(schema)
			_, retained := guidance["allOf"]
			if retained != tc.visible {
				t.Fatalf("conditional retained=%t, want %t: %#v", retained, tc.visible, guidance)
			}
			portable := projectProviderResultSchema(schema)
			if portable["allOf"] != nil || !dynamicSchemaEligible(portable) {
				t.Fatal("prompt constraints leaked into portable provider descriptor")
			}
			encoded, err := json.Marshal(guidance)
			if err != nil || (!tc.visible && strings.Contains(string(encoded), "receipt")) {
				t.Fatalf("omitted fields reappeared in guidance: %s, %v", encoded, err)
			}
		})
	}
}

func TestResultGuidanceOmitsCompositeConditionalConstraints(t *testing.T) {
	t.Parallel()
	for _, constraint := range []string{
		`{"then":{"properties":{"rows":{"items":{"properties":{"receipt":{"const":"runtime"}}}}}}}`,
		`{"then":{"additionalProperties":false}}`,
		`{"then":{"const":{"receipt":"runtime"}}}`,
		`{"then":{"enum":[{"receipt":"runtime"}]}}`,
	} {
		var schema map[string]any
		raw := `{"type":"object","properties":{"rows":{"type":"array","items":{"type":"string"}},"status":{"type":"string"}},"allOf":[` + constraint + `]}`
		if err := json.Unmarshal([]byte(raw), &schema); err != nil {
			t.Fatal(err)
		}
		if guidance := projectResultGuidanceSchema(schema); guidance["allOf"] != nil {
			t.Fatalf("composite canonical constraint leaked into model projection: %#v", guidance)
		}
	}
}

func TestResultGuidanceBoundsTupleOffset(t *testing.T) {
	t.Parallel()
	for _, size := range []int{2, maxDynamicSchemaNodes} {
		prefix := make([]any, size)
		for i := range prefix {
			prefix[i] = map[string]any{"const": "private"}
		}
		guidance := projectResultGuidanceSchema(map[string]any{
			"type": "array", "prefixItems": prefix, "items": map[string]any{"type": "string", "maxLength": 3},
		})
		if size == 2 {
			slots, _ := guidance["prefixItems"].([]any)
			if len(slots) != 2 || slots[0] != true || slots[1] != true || guidance["items"] == nil {
				t.Fatalf("expected two unconstrained slots before the tail: %v", guidance)
			}
		} else if guidance == nil || guidance["prefixItems"] != nil || guidance["items"] != nil {
			t.Fatal("oversized prefix must omit the tail together with its offset")
		}
	}
}

func TestResultGuidancePreservesVisibleArrayCounts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, item string
		retained   bool
	}{
		{"string", `{"type":"string"}`, true},
		{"object", `{"type":"object","properties":{"receipt":{"type":"string"}}}`, true},
		{"unknown", `{}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := `{"type":"object","properties":{"status":{"type":"string"},"rows":{"type":"array","items":` + tc.item + `}},"allOf":[{"if":{"properties":{"status":{"const":"preserved"}}},"then":{"properties":{"rows":{"maxItems":0}}}}]}`
			value, err := decodeResultContractJSON([]byte(raw))
			if err != nil {
				t.Fatal(err)
			}
			schema := value.(map[string]any)
			guidance := projectResultGuidanceSchema(schema)
			if (guidance["allOf"] != nil) != tc.retained {
				t.Fatalf("conditional retained incorrectly: %#v", guidance)
			}
			if portable := projectProviderResultSchema(schema); portable["allOf"] != nil {
				t.Fatal("conditional leaked into portable descriptor")
			}
		})
	}
}

func TestProviderResultSchemaPreservesNestedRequiredFields(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const schema = `{
		"$schema":"https://json-schema.org/draft/2020-12/schema",
		"type":"object","additionalProperties":false,"required":["question","findings","limitations"],
		"properties":{
			"question":{"type":"string","minLength":1},
			"limitations":{"type":"string"},
			"findings":{"type":"array","minItems":1,"items":{"$ref":"#/$defs/finding"}}
		},
		"$defs":{
			"finding":{"type":"object","additionalProperties":false,"required":["claim","assessment","sources","open_questions"],
				"properties":{
					"claim":{"type":"string"},"assessment":{"type":"string","enum":["supported","unverified"]},
					"open_questions":{"type":"string"},"sources":{"type":"array","items":{"$ref":"#/$defs/source"}}
				},
				"allOf":[{"if":{"properties":{"assessment":{"const":"supported"}},"required":["assessment"]},
					"then":{"properties":{"sources":{"minItems":1}}}}]
			},
			"source":{"type":"object","additionalProperties":false,"required":["title","url","publisher","quote"],
				"properties":{"title":{"type":"string"},"url":{"type":"string","pattern":"^https://"},
					"publisher":{"type":"string"},"quote":{"type":"string"}}}
		}
	}`
	writeResultContractSchema(t, dir, "nested.json", schema)
	compiled, err := compileResultContractSchema(dir, "nested.json")
	if err != nil {
		t.Fatal(err)
	}
	canonical := string(compiled.CanonicalSchema)
	ref := compiled.ref(true)
	projected := providerVisibleResultPayloadSchema(ref, compiled)
	if !dynamicSchemaEligible(projected) {
		t.Fatalf("projection is not provider-portable: %#v", projected)
	}
	const valid = `{"question":"Question","limitations":"None","findings":[{"claim":"Claim","assessment":"supported","open_questions":"None","sources":[{"title":"Title","url":"https://example.com","publisher":"Publisher","quote":"Exact words"}]}]}`
	for _, tc := range []struct {
		name          string
		mutate        func(map[string]any)
		providerValid bool
		runtimeValid  bool
	}{
		{"valid", func(map[string]any) {}, true, true},
		{"missing_root_field", func(v map[string]any) { delete(v, "limitations") }, false, false},
		{"missing_finding_field", func(v map[string]any) {
			delete(v["findings"].([]any)[0].(map[string]any), "open_questions")
		}, false, false},
		{"missing_source_field", func(v map[string]any) {
			finding := v["findings"].([]any)[0].(map[string]any)
			delete(finding["sources"].([]any)[0].(map[string]any), "publisher")
		}, false, false},
		{"invalid_enum", func(v map[string]any) {
			v["findings"].([]any)[0].(map[string]any)["assessment"] = "unsupported"
		}, false, false},
		{"runtime_conditional", func(v map[string]any) {
			v["findings"].([]any)[0].(map[string]any)["sources"] = []any{}
		}, true, false},
		{"runtime_length", func(v map[string]any) { v["question"] = "" }, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value, err := decodeResultContractJSON([]byte(valid))
			if err != nil {
				t.Fatal(err)
			}
			tc.mutate(value.(map[string]any))
			raw, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			_, providerErr := validateDynamicArguments(projected, raw)
			_, runtimeErr := validateStructuredResultPayload(compiled, ref, raw)
			if (providerErr == nil) != tc.providerValid || (runtimeErr == nil) != tc.runtimeValid {
				t.Fatalf("provider/runtime errors = %v / %v, want valid=%t/%t", providerErr, runtimeErr, tc.providerValid, tc.runtimeValid)
			}
		})
	}
	if string(compiled.CanonicalSchema) != canonical {
		t.Fatal("provider projection mutated the pinned schema")
	}
}

func TestProviderResultSchemaFallsBackForUnsafeReferenceShapes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		schema string
	}{
		{"cyclic", `{"type":"object","properties":{"child":{"$ref":"#/$defs/node"}},"$defs":{"node":{"type":"object","properties":{"child":{"$ref":"#/$defs/node"}}}}}`},
		{"unresolved", `{"type":"object","properties":{"child":{"$ref":"#/$defs/absent"}}}`},
		{"external", `{"type":"object","properties":{"child":{"$ref":"other.json"}}}`},
		{"constrained_ref_sibling", `{"type":"object","properties":{"child":{"$ref":"#/$defs/node","type":"integer"}},"$defs":{"node":{"type":"string"}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			compiled := &CompiledResultContract{ID: "complex.json", CanonicalSchema: []byte(tc.schema)}
			projected := providerVisibleResultPayloadSchema(compiled.ref(true), compiled)
			if projected["type"] != "object" || projected["properties"] != nil {
				t.Fatalf("unsafe shape did not keep the open fallback: %#v", projected)
			}
		})
	}
}

func TestProviderResultSchemaProjectionBounds(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"depth", "nodes"} {
		t.Run(name, func(t *testing.T) {
			root := map[string]any{"type": "object"}
			if name == "depth" {
				node := root
				for range maxDynamicSchemaDepth + 1 {
					child := map[string]any{"type": "object"}
					node["properties"] = map[string]any{"child": child}
					node = child
				}
			} else {
				properties := make(map[string]any)
				for i := range maxDynamicSchemaNodes + 1 {
					properties[string(rune(0x1000+i))] = map[string]any{"type": "string"}
				}
				root["properties"] = properties
			}
			if projected := projectProviderResultSchema(root); projected != nil {
				t.Fatal("oversized shape bypassed provider schema bounds")
			}
		})
	}
}

func TestProviderResultSchemaDoesNotClosePatternProperties(t *testing.T) {
	t.Parallel()
	root := map[string]any{
		"type": "object", "additionalProperties": false,
		"patternProperties": map[string]any{"^item": map[string]any{"type": "string"}},
	}
	projected := projectProviderResultSchema(root)
	if _, err := validateDynamicArguments(projected, []byte(`{"item1":"valid"}`)); err != nil {
		t.Fatalf("projection narrowed a valid pattern-property input: %v", err)
	}
}

func TestResultGuidanceKeepsDependenciesBetweenVisibleProperties(t *testing.T) {
	t.Parallel()
	const raw = `{
		"type":"object",
		"properties":{"position":{"type":"integer"},"version":{"type":"string"},"name":{"type":"string"}},
		"dependentRequired":{"position":["version"],"version":["position","receipt"],"receipt":["name"]}
	}`
	schema, err := decodeResultContractJSON([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	root := schema.(map[string]any)
	guidance := projectResultGuidanceSchema(root)
	dependencies, err := json.Marshal(guidance["dependentRequired"])
	if err != nil || string(dependencies) != `{"position":["version"]}` {
		t.Fatalf("guidance dependencies = %s, err=%v", dependencies, err)
	}
	if projectProviderResultSchema(root)["dependentRequired"] != nil {
		t.Fatal("field dependencies leaked into the portable schema")
	}
}

func TestProviderResultSchemaPortableExclusivityGuidance(t *testing.T) {
	t.Parallel()
	const raw = `{
		"type":"object",
		"additionalProperties":false,
		"required":["receipt","locations","spans"],
		"properties":{
			"receipt":{"type":"string"},
			"locations":{
				"type":"array",
				"items":{
					"type":"object",
					"additionalProperties":false,
					"required":["path"],
					"oneOf":[{"required":["line"]},{"required":["match"]}],
					"properties":{
						"path":{"type":"string"},
						"line":{"type":"number"},
						"match":{"type":"string"}
					}
				}
			},
			"spans":{
				"type":"array",
				"items":{
					"type":"object",
					"additionalProperties":false,
					"oneOf":[{"required":["line","side"]},{"required":["match"]}],
					"properties":{
						"line":{"type":"number"},
						"side":{"type":"string"},
						"match":{"type":"string"}
					}
				}
			},
			"hidden_choice":{
				"type":"object",
				"oneOf":[{"required":["receipt"]},{"required":["label"]}],
				"properties":{
					"receipt":{"type":"string"},
					"label":{"type":"string"}
				}
			}
		},
		"x-hufu-runtime-inputs":[{"target":"/receipt","source_task":"prep","output":"receipt"}]
	}`
	compiled, err := compileResultContractDocument("portable-oneof.json", []byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	projected := providerVisibleResultPayloadSchema(compiled.ref(true), compiled)
	if !dynamicSchemaEligible(projected) {
		t.Fatalf("portable projection is not dynamic-schema eligible: %#v", projected)
	}
	props, _ := projected["properties"].(map[string]any)
	locItems, _ := props["locations"].(map[string]any)["items"].(map[string]any)
	if locItems["oneOf"] != nil {
		t.Fatalf("portable schema retained raw oneOf: %#v", locItems)
	}
	locDesc, _ := locItems["description"].(string)
	if !strings.Contains(locDesc, "Mutually exclusive: provide exactly one of line or match; do not provide more than one.") {
		t.Fatalf("portable location description missing exclusivity guidance: %q", locDesc)
	}
	spanItems, _ := props["spans"].(map[string]any)["items"].(map[string]any)
	spanDesc, _ := spanItems["description"].(string)
	if !strings.Contains(spanDesc, "(line, side) or match") {
		t.Fatalf("portable span description missing multi-field exclusivity guidance: %q", spanDesc)
	}
	// Hidden runtime-owned property exists only at /receipt; on hidden_choice
	// its property "receipt" is visible, so verify an omitted property instead.
	var omitted map[string]any
	if err := json.Unmarshal([]byte(`{
		"type":"object",
		"oneOf":[{"required":["secret"]},{"required":["label"]}],
		"properties":{"label":{"type":"string"}}
	}`), &omitted); err != nil {
		t.Fatal(err)
	}
	portableOmitted := projectProviderResultSchema(omitted)
	if desc, _ := portableOmitted["description"].(string); strings.Contains(desc, "Mutually exclusive") {
		t.Fatalf("portable projection leaked guidance for invisible property: %q", desc)
	}
}

func TestSubmitResultDescriptorPreservesExclusiveRequiredChoices(t *testing.T) {
	t.Parallel()
	const contractSchema = `{
		"type":"object",
		"additionalProperties":false,
		"x-hufu-pinned-candidate-repair":true,
		"x-hufu-submission-fields":["status","summary","structured_payload"],
		"required":["findings"],
		"properties":{
			"findings":{
				"type":"array",
				"items":{
					"type":"object",
					"additionalProperties":false,
					"required":["claim","context"],
					"properties":{
						"claim":{"type":"string","minLength":1},
						"context":{
							"type":"array",
							"minItems":1,
							"items":{
								"type":"object",
								"additionalProperties":false,
								"required":["path"],
								"oneOf":[{"required":["line"]},{"required":["match"]}],
								"properties":{
									"path":{"type":"string","minLength":1},
									"line":{"type":"number","minimum":1},
									"match":{"type":"string","minLength":1}
								}
							}
						}
					}
				}
			},
			"hidden_branch":{
				"type":"object",
				"additionalProperties":false,
				"oneOf":[{"required":["visible"]},{"required":["hidden"]}],
				"properties":{
					"visible":{"type":"string"}
				}
			}
		}
	}`
	compiled, err := compileResultContractDocument("exclusive.json", []byte(contractSchema))
	if err != nil {
		t.Fatal(err)
	}
	c := newTestCoordinator(t)
	c.session.ResultContracts = map[string]*CompiledResultContract{compiled.ID: compiled}
	ref := compiled.ref(true)
	item := c.taskTracker.TodoList().AddBatch([]TodoSpec{{Agent: "worker", Desc: "audit", Goal: "audit", ResultContract: &ref}})[0]
	c.SetEventJournal(&uniqueRecordingJournal{})
	if err := c.CommitTaskTransition(t.Context(), item.ID, TaskPending, TaskInProgress, "working", "", nil); err != nil {
		t.Fatal(err)
	}

	tool := &submitResultTool{coordinator: c, todoID: item.ID}
	info := tool.Info()
	normalized := map[string]any{"type": "object", "properties": info.Parameters, "required": info.Required}
	schema.Normalize(normalized)

	payload, _ := normalized["properties"].(map[string]any)["structured_payload"].(map[string]any)
	props, _ := payload["properties"].(map[string]any)
	contextItems := props["findings"].(map[string]any)["items"].(map[string]any)["properties"].(map[string]any)["context"].(map[string]any)["items"].(map[string]any)
	choices, ok := contextItems["oneOf"].([]any)
	if !ok || len(choices) != 2 {
		t.Fatalf("submit_result descriptor lost context.items.oneOf after Normalize: %#v", contextItems)
	}
	hiddenBranch, _ := props["hidden_branch"].(map[string]any)
	if hiddenBranch["oneOf"] != nil {
		t.Fatalf("submit_result descriptor exposed oneOf referencing invisible field: %#v", hiddenBranch)
	}

	for _, tc := range []struct {
		name, locator string
		wantOK        bool
	}{
		{"line_only", `{"path":"a.go","line":78}`, true},
		{"match_only", `{"path":"a.go","match":"return err"}`, true},
		{"neither", `{"path":"a.go"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tcCoord, tcItem, tcCtx, _ := resultCandidateFixtureWithSchema(t, contractSchema)
			tcTool := &submitResultTool{coordinator: tcCoord, todoID: tcItem.ID}
			input := `{"status":"success","summary":"checked","structured_payload":{"findings":[{"claim":"preserve finding","context":[` + tc.locator + `]}]}}`
			resp, err := tcTool.Run(tcCtx, fantasy.ToolCall{Name: submitResultToolName, Input: input})
			if err != nil {
				t.Fatal(err)
			}
			if (resp.IsError == false && tcCoord.GetTaskResult(tcItem.ID) != nil) != tc.wantOK {
				t.Fatalf("locator %s: isError=%v content=%s", tc.name, resp.IsError, resp.Content)
			}
		})
	}

	t.Run("overlap_rejected_and_preserved_without_auto_discard", func(t *testing.T) {
		ovCoord, ovItem, ovCtx, _ := resultCandidateFixtureWithSchema(t, contractSchema)
		ovTool := &submitResultTool{coordinator: ovCoord, todoID: ovItem.ID}
		input := `{"status":"success","summary":"checked","structured_payload":{"findings":[{"claim":"preserve original claim","context":[{"path":"a.go","line":78,"match":"return err"}]}]}}`
		resp, err := ovTool.Run(ovCtx, fantasy.ToolCall{Name: submitResultToolName, Input: input})
		if err != nil || !resp.IsError || ovCoord.GetTaskResult(ovItem.ID) != nil {
			t.Fatalf("overlapping locator was not rejected: %+v %v", resp, err)
		}
		candidate := ovCoord.todoItemByID(ovItem.ID).ResultCandidate
		if candidate == nil {
			t.Fatalf("overlapping locator did not preserve candidate: %s", resp.Content)
		}
		if len(candidate.Issues) != 1 || candidate.Issues[0].Code != "one_of_overlap" || candidate.Issues[0].Pointer != "/structured_payload/findings/0/context/0" {
			t.Fatalf("unexpected candidate issues: %+v", candidate.Issues)
		}
		doc, err := ovCoord.loadResultCandidate(ovCtx, ovItem, candidate)
		if err != nil {
			t.Fatal(err)
		}
		claim, err := resolveJSONPointer(doc, "/structured_payload/findings/0/claim")
		if err != nil || claim != "preserve original claim" {
			t.Fatalf("candidate lost original finding: %v (%v)", claim, err)
		}
		_, repairErr := ovCoord.resultCandidateRepairPrompt(context.WithValue(ovCtx, todoIDKey{}, ovItem.ID), "repair")
		if repairErr == nil || !strings.Contains(repairErr.Error(), "candidate_requires_review") {
			t.Fatalf("repair prompt did not stop for unresolvable overlap: %v", repairErr)
		}
	})
}
