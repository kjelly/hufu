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

func TestResultGuidanceRetainsMappingValueBounds(t *testing.T) {
	t.Parallel()
	root, err := decodeResultContractJSON([]byte(`{"type":"object","properties":{"gap_labels":{"type":"object","maxProperties":8,` +
		`"additionalProperties":{"type":"string","minLength":1,"maxLength":180}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	schema := root.(map[string]any)
	tests := []struct {
		name     string
		project  func(map[string]any) map[string]any
		wantBoth bool
	}{
		{name: "guidance keeps value bounds", project: projectResultGuidanceSchema, wantBoth: true},
		{name: "portable provider schema stays open", project: projectProviderResultSchema},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			projected := tt.project(schema)
			labels, _ := projected["properties"].(map[string]any)["gap_labels"].(map[string]any)
			values, _ := labels["additionalProperties"].(map[string]any)
			if tt.wantBoth {
				if values["type"] != "string" || fmt.Sprint(values["maxLength"]) != "180" {
					t.Fatalf("mapping value bounds lost: %+v", labels)
				}
				return
			}
			if labels["additionalProperties"] != nil {
				t.Fatalf("portable schema gained a nonportable mapping schema: %+v", labels)
			}
		})
	}
}

func TestPinnedCandidateMappingValueLimit(t *testing.T) {
	t.Parallel()
	const pointer = "/structured_payload/gap_labels/evidence_redaction"
	exact := strings.Repeat("界", 180)
	const trimPatch = `{"edits":[{"operation":"replace","path":"` + pointer + `","value":"%s"}]}`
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
	schema := strings.Replace(candidateTestSchema, `"limitations":`, mappingLimitSchemaProperty, 1)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c, item, ctx, _ := resultCandidateFixtureWithSchema(t, schema)
			tool := &submitResultTool{coordinator: c, todoID: item.ID}
			raw := `{"status":"success","summary":"audit","structured_payload":{"summary":"review",` +
				`"gap_labels":{"evidence_redaction":"` + strings.ReplaceAll(tt.value, "\n", `\n`) + `"},` +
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
			response, err := repair.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: strings.Replace(trimPatch, "%s", tt.fixed, 1)})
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
