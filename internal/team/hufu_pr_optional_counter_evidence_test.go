package team

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"charm.land/fantasy"
)

// legacyOptionalEvidenceSelectorError is what a runtime older than 1d5413a9
// returned for the "omitted" payload below (issue #275). The usage guide quotes
// it so an operator can tell an outdated executable from a model mistake.
const legacyOptionalEvidenceSelectorError = "/structured_payload/counter_evidence: observed evidence selector requires an array"

// TestHufuPRIntegrationOptionalCounterEvidence submits the shipped integration
// contract with each shape of the optional counter_evidence field.
func TestHufuPRIntegrationOptionalCounterEvidence(t *testing.T) {
	t.Parallel()
	teamDir := hufuPRTeamDir(t)
	schema, err := os.ReadFile(filepath.Join(teamDir, "schemas", "integration-v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	usage, err := os.ReadFile(filepath.Join(teamDir, "docs", "usage.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{legacyOptionalEvidenceSelectorError, "hufu version", "1d5413a9"} {
		if !strings.Contains(strings.Join(strings.Fields(string(usage)), " "), want) {
			t.Errorf("usage guide does not mention %q", want)
		}
	}

	// The old walker passed the missing key's nil to the wildcard step. A null
	// value still takes that step, so the quoted message stays reproducible.
	if err := validateObservedReferencePath(nil, []string{"*", "evidence", "*"}, "/structured_payload/counter_evidence", nil); err == nil || err.Error() != legacyOptionalEvidenceSelectorError {
		t.Errorf("wildcard step on a missing value = %v, want %q", err, legacyOptionalEvidenceSelectorError)
	}

	entry := func(evidence any) []any {
		return []any{map[string]any{
			"candidate": "2/0",
			"summary":   "The guard contradicts the claim.",
			"locations": []any{map[string]any{"path": "source.go", "side": "new", "line": 1}},
			"evidence":  evidence,
		}}
	}
	for _, tc := range []struct {
		name string
		// set reports whether the payload carries counter_evidence at all.
		set    bool
		value  func(key string) any
		accept bool
	}{
		// The four-field payload that receipt-667e5b788ce1ba36 submitted.
		{name: "omitted", accept: true},
		{name: "empty array", set: true, value: func(string) any { return []any{} }, accept: true},
		{name: "entry citing a key read in this task", set: true, value: func(key string) any { return entry([]any{key}) }, accept: true},
		{name: "null", set: true, value: func(string) any { return nil }},
		{name: "string instead of an array", set: true, value: func(string) any { return "none" }},
		{name: "object instead of an array", set: true, value: func(string) any { return map[string]any{} }},
		{name: "entry evidence that is not an array", set: true, value: func(key string) any { return entry(key) }},
		{name: "entry citing evidence that was not read", set: true, value: func(string) any { return entry([]any{"ev_000000000000"}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := artifactKeysFixtureForSchema(t, string(schema))
			f.readSource(t)
			payload := map[string]any{"report": "Compared the review parts.",
				"findings": []any{}, "requests": []any{}, "limitations": []any{}}
			if tc.set {
				payload["counter_evidence"] = tc.value(f.key)
			}
			input, err := json.Marshal(map[string]any{"status": "success", "summary": "Integrated the parts.", "structured_payload": payload})
			if err != nil {
				t.Fatal(err)
			}
			tool := &submitResultTool{coordinator: f.c, todoID: f.item.ID}
			response, err := tool.Run(f.ctx, fantasy.ToolCall{Name: submitResultToolName, Input: string(input)})
			if err != nil {
				t.Fatal(err)
			}
			result := f.c.GetTaskResult(f.item.ID)
			if !tc.accept {
				if !response.IsError || result != nil || !strings.Contains(response.Content, "/structured_payload/counter_evidence") {
					t.Fatalf("submission was not rejected at counter_evidence: %s", response.Content)
				}
				return
			}
			if response.IsError || result == nil || result.StructuredPayload == nil {
				t.Fatalf("submission was rejected: %s", response.Content)
			}
			if stored := strings.Contains(string(result.StructuredPayload.Value), `"counter_evidence"`); stored != tc.set {
				t.Fatalf("stored counter_evidence presence = %t, want %t: %s", stored, tc.set, result.StructuredPayload.Value)
			}
		})
	}
}
