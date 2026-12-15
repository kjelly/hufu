package team

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"charm.land/fantasy"
)

const mappingLimitSchemaProperty = `"gap_labels":{"type":"object","maxProperties":8,"propertyNames":{"type":"string"},` +
	`"additionalProperties":{"type":"string","minLength":1,"maxLength":180}},"limitations":`

const mappingStringBounds = `{"type":"string","minLength":1,"maxLength":180}`

var mappingValueShapes = []struct {
	name, schema, value, suffix string
}{
	{"string", mappingStringBounds, `%q`, ""},
	{"object", `{"type":"object","properties":{"label":` + mappingStringBounds + `}}`, `{"label":%q}`, "/label"},
	{"array", `{"type":"array","items":` + mappingStringBounds + `}`, `[%q]`, "/0"},
}

func TestResultGuidanceRetainsMappingValueBounds(t *testing.T) {
	t.Parallel()
	for _, shape := range mappingValueShapes {
		t.Run(shape.name, func(t *testing.T) {
			root, err := decodeResultContractJSON([]byte(`{"type":"object","properties":{"gap_labels":{"type":"object",` +
				`"additionalProperties":` + shape.schema + `}}}`))
			if err != nil {
				t.Fatal(err)
			}
			schema := root.(map[string]any)
			guidance := projectResultGuidanceSchema(schema)
			field := candidateSchemaAtPath(guidance, "/gap_labels/key"+shape.suffix, true)
			if field["type"] != "string" || fmt.Sprint(field["minLength"]) != "1" || fmt.Sprint(field["maxLength"]) != "180" {
				t.Fatalf("mapping value bounds lost: %+v", guidance)
			}
			labels := candidateSchemaAt(projectProviderResultSchema(schema), "/gap_labels")
			if labels == nil || labels["additionalProperties"] != nil {
				t.Fatalf("portable schema gained a nonportable mapping schema: %+v", labels)
			}
		})
	}
}

func TestPinnedCandidateMappingValueLimit(t *testing.T) {
	t.Parallel()
	for _, shape := range mappingValueShapes {
		t.Run(shape.name, func(t *testing.T) {
			pointer := "/structured_payload/gap_labels/evidence~1redaction~0" + shape.suffix
			property := strings.Replace(mappingLimitSchemaProperty, mappingStringBounds, shape.schema, 1)
			schema := strings.Replace(candidateTestSchema, `"limitations":`, property, 1)
			testPinnedMappingValueLimit(t, schema, shape.value, pointer)
		})
	}
}

func TestPinnedCandidateMappingTupleDoesNotBlockClaimRepair(t *testing.T) {
	t.Parallel()
	const tuple = `{"type":"array","prefixItems":[{"type":"string"}],"items":{"type":"string","maxLength":3}}`
	property := strings.Replace(mappingLimitSchemaProperty, mappingStringBounds, tuple, 1)
	schema := strings.Replace(candidateTestSchema, `"limitations":`, property, 1)
	c, item, ctx, _ := resultCandidateFixtureWithSchema(t, schema)
	const pointer = "/structured_payload/findings/0/claim"
	claim := strings.Repeat("a", 1200)
	raw := fmt.Sprintf(`{"status":"success","summary":"audit","structured_payload":{"summary":"review",`+
		`"gap_labels":{"key":["Display label","tag"]},"findings":[{"claim":%q,"verdict":"supported"}]}}`, claim+" ")
	candidate := rejectCandidate(t, c, item, ctx, raw)
	if len(candidate.Issues) != 1 || candidate.Issues[0].Code != "max_length" || candidate.Issues[0].Pointer != pointer {
		t.Fatalf("expected only the claim length issue; got %+v", candidate.Issues)
	}
	if _, err := c.resultCandidateRepairPrompt(context.WithValue(ctx, todoIDKey{}, item.ID), "repair"); err != nil {
		t.Fatal(err)
	}
	repair := &submitResultTool{coordinator: c, todoID: item.ID, candidate: candidate}
	patch := fmt.Sprintf(`{"edits":[{"operation":"replace","path":%q,"value":%q}]}`, pointer, claim)
	response, err := repair.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: patch})
	if err != nil || response.IsError {
		t.Fatalf("claim trim failed: %s %v", response.Content, err)
	}
	result := c.GetTaskResult(item.ID)
	if result == nil || result.StructuredPayload == nil ||
		!strings.Contains(string(result.StructuredPayload.Value), `["Display label","tag"]`) {
		t.Fatal("repair did not admit the result with its tuple intact")
	}
}

func TestPinnedCandidateDeclaredTupleTailRepair(t *testing.T) {
	t.Parallel()
	const tuple = `"tags":{"type":"array","prefixItems":[{"type":"string"}],"items":{"type":"string","maxLength":3}},`
	schema := strings.Replace(candidateTestSchema, `"limitations":`, tuple+`"limitations":`, 1)
	c, item, ctx, _ := resultCandidateFixtureWithSchema(t, schema)
	const pointer = "/structured_payload/tags/1"
	const raw = `{"status":"success","summary":"audit","structured_payload":{"summary":"review",` +
		`"tags":["id","tag "],"findings":[{"claim":"keep this finding","verdict":"supported"}]}}`
	candidate := rejectCandidate(t, c, item, ctx, raw)
	if len(candidate.Issues) != 1 || candidate.Issues[0].Code != "max_length" || candidate.Issues[0].Pointer != pointer {
		t.Fatalf("expected only the tuple tail length issue; got %+v", candidate.Issues)
	}
	if _, err := c.resultCandidateRepairPrompt(context.WithValue(ctx, todoIDKey{}, item.ID), "repair"); err != nil {
		t.Fatal(err)
	}
	repair := &submitResultTool{coordinator: c, todoID: item.ID, candidate: candidate}
	const patch = `{"edits":[{"operation":"replace","path":"` + pointer + `","value":"tag"}]}`
	response, err := repair.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: patch})
	if err != nil || response.IsError {
		t.Fatalf("tuple tail trim failed: %s %v", response.Content, err)
	}
	result := c.GetTaskResult(item.ID)
	if result == nil || result.StructuredPayload == nil ||
		!strings.Contains(string(result.StructuredPayload.Value), `["id","tag"]`) {
		t.Fatal("repair did not admit the tuple with its tail trimmed")
	}
}

func testPinnedMappingValueLimit(t *testing.T, schema, valueFormat, pointer string) {
	t.Helper()
	exact := strings.Repeat("界", 180)
	tests := []struct {
		name, value string
		code        string // expected issue code; empty means no issue
		review      string // expected review text when no safe edit exists
		fixed       string // expected value after a permitted trim
	}{
		{name: "boundary value is accepted", value: exact},
		{name: "one over the limit requires review", value: exact + "界", code: "max_length", review: "cannot be shortened"},
		{name: "padding trims to the boundary", value: "  " + exact + "\n", code: "max_length", fixed: exact},
		{name: "still too long after trimming", value: " " + exact + "界 ", code: "max_length", review: "cannot be shortened"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The parent already runs in parallel. Queueing each small case
			// again makes every shape wait for unrelated package tests.
			c, item, ctx, _ := resultCandidateFixtureWithSchema(t, schema)
			tool := &submitResultTool{coordinator: c, todoID: item.ID}
			raw := `{"status":"success","summary":"audit","structured_payload":{"summary":"review",` +
				`"gap_labels":{"evidence/redaction~":` + fmt.Sprintf(valueFormat, tt.value) + `},` +
				`"findings":[{"claim":"keep this finding","verdict":"supported"}]}}`
			issues, truncated, err := tool.candidateIssues(raw)
			if err != nil || truncated {
				t.Fatalf("candidate issues: %v %t", err, truncated)
			}
			found := slices.ContainsFunc(issues, func(issue ResultSubmissionIssue) bool {
				return issue.Code == "max_length" && issue.Pointer == pointer && slices.Equal(issue.Expected, []string{"180"})
			})
			if found != (tt.code != "") {
				t.Fatalf("max_length issue at %s = %t, issues %+v", pointer, found, issues)
			}
			if tt.code == "" {
				response, err := tool.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: raw})
				if err != nil || response.IsError || c.GetTaskResult(item.ID) == nil {
					t.Fatalf("boundary value rejected: %s %v", response.Content, err)
				}
				return
			}
			candidate := rejectCandidate(t, c, item, ctx, raw)
			_, err = c.resultCandidateRepairPrompt(context.WithValue(ctx, todoIDKey{}, item.ID), "repair")
			if tt.review != "" {
				if err == nil || !strings.Contains(err.Error(), "candidate_requires_review: "+pointer) || !strings.Contains(err.Error(), tt.review) {
					t.Fatalf("review diagnostic = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			repair := &submitResultTool{coordinator: c, todoID: item.ID, candidate: candidate}
			patch := fmt.Sprintf(`{"edits":[{"operation":"replace","path":%q,"value":%q}]}`, pointer, tt.fixed)
			response, err := repair.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: patch})
			if err != nil || response.IsError {
				t.Fatalf("trim edit failed: %s %v", response.Content, err)
			}
			result := c.GetTaskResult(item.ID)
			if result == nil || result.StructuredPayload == nil || !strings.Contains(string(result.StructuredPayload.Value), `"`+tt.fixed+`"`) ||
				!strings.Contains(string(result.StructuredPayload.Value), "keep this finding") {
				t.Fatal("trim edit did not admit the preserved result")
			}
		})
	}
}
