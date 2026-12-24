package team

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"charm.land/fantasy"
)

// assertPRIntegratorCounterEvidenceGuidance checks the system message sent to
// the integrator's provider. Whitespace is folded so Markdown can be rewrapped.
func assertPRIntegratorCounterEvidenceGuidance(t *testing.T, messages []byte) {
	t.Helper()
	var sent []struct {
		Role    string `json:"role"`
		Content any    `json:"content"`
	}
	if err := json.Unmarshal(messages, &sent); err != nil {
		t.Errorf("decode integrator messages: %v", err)
		return
	}
	var system strings.Builder
	for _, message := range sent {
		if text, ok := message.Content.(string); ok && message.Role == "system" {
			system.WriteString(text + "\n")
		}
	}
	guidance := strings.Join(strings.Fields(system.String()), " ")
	for _, want := range []string{
		"Aim for at most 300 characters in each `counter_evidence[].summary`.",
		"The hard limit is 400 characters per entry",
		"Keep the reason the candidate is wrong and the conditions under which that holds.",
		"Put positions in `locations` and the artifact key in `evidence`",
	} {
		if !strings.Contains(guidance, want) {
			t.Errorf("integrator request omitted %q", want)
		}
	}
}

// TestHufuPRIntegratorCounterEvidenceSummaryLimit submits two otherwise valid
// entries. Only the hard limit rejects, and the issue names the long entry.
func TestHufuPRIntegratorCounterEvidenceSummaryLimit(t *testing.T) {
	t.Parallel()
	schema, err := os.ReadFile(filepath.Join(hufuPRTeamDir(t), "schemas", "integration-v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name        string
		lengths     []int
		wantPointer string
	}{
		{"above the target", []int{300, 352}, ""},
		{"at the hard limit", []int{400, 352}, ""},
		{"first entry over the hard limit", []int{401, 352}, "/structured_payload/counter_evidence/0/summary"},
		{"second entry over the hard limit", []int{352, 401}, "/structured_payload/counter_evidence/1/summary"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := artifactKeysFixtureForSchema(t, string(schema))
			f.readSource(t)
			var entries []map[string]any
			for i, length := range tc.lengths {
				entries = append(entries, map[string]any{
					"candidate": []string{"2/0", "3/1"}[i],
					"summary":   strings.Repeat("字", length),
					"locations": []map[string]any{{"path": "source.go", "side": "new", "line": i + 1}},
					"evidence":  []string{f.key},
				})
			}
			input, err := json.Marshal(map[string]any{"status": "success", "summary": "Compared the claims.",
				"structured_payload": map[string]any{"report": "The guard contradicts both claims.",
					"findings": []any{}, "requests": []any{}, "limitations": []any{}, "counter_evidence": entries}})
			if err != nil {
				t.Fatal(err)
			}
			tool := &submitResultTool{coordinator: f.c, todoID: f.item.ID}
			response, err := tool.Run(f.ctx, fantasy.ToolCall{Name: submitResultToolName, Input: string(input)})
			if err != nil {
				t.Fatal(err)
			}
			result := f.c.GetTaskResult(f.item.ID)
			if tc.wantPointer == "" {
				if response.IsError || result == nil || result.StructuredPayload == nil {
					t.Fatalf("submission was rejected: %s", response.Content)
				}
				var stored struct {
					CounterEvidence []struct {
						Summary string `json:"summary"`
					} `json:"counter_evidence"`
				}
				if err := json.Unmarshal(result.StructuredPayload.Value, &stored); err != nil {
					t.Fatal(err)
				}
				var lengths []int
				for _, entry := range stored.CounterEvidence {
					lengths = append(lengths, len([]rune(entry.Summary)))
				}
				if !slices.Equal(lengths, tc.lengths) {
					t.Fatalf("stored summary lengths = %v, want %v", lengths, tc.lengths)
				}
				return
			}
			if !response.IsError || result != nil {
				t.Fatalf("submission was accepted: %s", response.Content)
			}
			candidate := f.c.todoItemByID(f.item.ID).ResultCandidate
			if candidate == nil || len(candidate.Issues) != 1 ||
				candidate.Issues[0].Code != "max_length" || candidate.Issues[0].Pointer != tc.wantPointer {
				t.Fatalf("rejection candidate = %+v, want one max_length issue at %s (%s)", candidate, tc.wantPointer, response.Content)
			}
		})
	}
}
