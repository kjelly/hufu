package team

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"charm.land/fantasy"
)

const hufuPRVerificationSchema = "schemas/finding-verification-v1.json"

func hufuPRTeamDir(t *testing.T) string {
	t.Helper()
	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Join(filepath.Dir(source), "..", "..", ".agent-teams", "hufu-pr")
}

// TestHufuPRVerifierContractHasNoFieldLengthLimit checks that the verifier
// prompt and the submit_result field schemas no longer cap decision prose.
func TestHufuPRVerifierContractHasNoFieldLengthLimit(t *testing.T) {
	t.Parallel()
	session, err := LoadTeam(hufuPRTeamDir(t), nil, nil, DefaultProviderRegistry)
	if err != nil {
		t.Fatal(err)
	}
	verifier := session.Agents["finding-verifier"]
	if verifier == nil {
		t.Fatal("finding-verifier agent is missing")
	}
	for _, want := range []string{"key evidence or gap", `"disposition": "inconclusive"`} {
		if !strings.Contains(verifier.System, want) {
			t.Errorf("verifier prompt lacks %q", want)
		}
	}
	for _, stale := range []string{"700 Unicode", "at most 200 characters", "at most 500"} {
		if strings.Contains(verifier.System, stale) {
			t.Errorf("verifier prompt still states the limit %q", stale)
		}
	}

	f := artifactKeysFixtureForSchema(t, string(session.ResultContracts[hufuPRVerificationSchema].CanonicalSchema))
	payload, _ := (&submitResultTool{coordinator: f.c, todoID: f.item.ID}).Info().Parameters["structured_payload"].(map[string]any)
	decisions, _ := payload["properties"].(map[string]any)["decisions"].(map[string]any)
	items, _ := decisions["items"].(map[string]any)
	properties, _ := items["properties"].(map[string]any)
	for _, name := range []string{"reason", "title", "trigger", "impact"} {
		field, _ := properties[name].(map[string]any)
		if _, limited := field["maxLength"]; limited {
			t.Errorf("submit_result %s still has maxLength %v", name, field["maxLength"])
		}
		if description, _ := field["description"].(string); strings.Contains(description, "At most") {
			t.Errorf("submit_result %s description still states a limit: %q", name, description)
		}
	}
}

// TestHufuPRVerifierSubmissions submits verifier decisions through
// submit_result with an observed evidence key. The 704-character inconclusive
// reason is the shape that blocked the review in issue #168.
func TestHufuPRVerifierSubmissions(t *testing.T) {
	t.Parallel()
	schema, err := os.ReadFile(filepath.Join(hufuPRTeamDir(t), hufuPRVerificationSchema))
	if err != nil {
		t.Fatal(err)
	}
	long := func(n int) string { return strings.Repeat("字", n) }
	for _, tc := range []struct {
		name     string
		decision map[string]any
		accept   bool
	}{
		{"704-character inconclusive reason", map[string]any{"disposition": "inconclusive", "reason": long(704)}, true},
		{"very long inconclusive reason", map[string]any{"disposition": "inconclusive", "reason": long(5000)}, true},
		{"long actionable title trigger and impact", map[string]any{"disposition": "actionable", "reason": long(900),
			"title": long(300), "trigger": long(800), "impact": long(800)}, true},
		{"empty reason", map[string]any{"disposition": "inconclusive", "reason": ""}, false},
		{"actionable without title", map[string]any{"disposition": "actionable", "reason": "r", "trigger": "t", "impact": "i"}, false},
		{"actionable without trigger", map[string]any{"disposition": "actionable", "reason": "r", "title": "t", "impact": "i"}, false},
		{"actionable without impact", map[string]any{"disposition": "actionable", "reason": "r", "title": "t", "trigger": "g"}, false},
		{"mismatched evidence", map[string]any{"disposition": "inconclusive", "reason": "r", "evidence": []string{"sha256-unread"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := artifactKeysFixtureForSchema(t, string(schema))
			f.readSource(t)
			decision := map[string]any{"id": "candidate-1", "evidence": []string{f.key}}
			maps.Copy(decision, tc.decision)
			input, err := json.Marshal(map[string]any{"status": "success", "summary": "reviewed",
				"structured_payload": map[string]any{"decisions": []any{decision}}})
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
				if !response.IsError || result != nil {
					t.Fatalf("submission was accepted: %s", response.Content)
				}
				return
			}
			if response.IsError || result == nil || result.StructuredPayload == nil {
				t.Fatalf("submission was rejected: %s", response.Content)
			}
			var stored struct {
				Decisions []map[string]any `json:"decisions"`
			}
			if err := json.Unmarshal(result.StructuredPayload.Value, &stored); err != nil || len(stored.Decisions) != 1 {
				t.Fatalf("stored payload %s: %v", result.StructuredPayload.Value, err)
			}
			for _, field := range []string{"reason", "title", "trigger", "impact"} {
				if want, ok := tc.decision[field]; ok && stored.Decisions[0][field] != want {
					t.Errorf("stored %s was altered", field)
				}
			}
		})
	}
}
