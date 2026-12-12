package team

import (
	"fmt"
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

// TestHufuPRVerifierGuidanceStatesReasonLimit checks that the verifier sees
// the reason limit in its prompt and in the submit_result field description,
// which survives the provider schema projection that drops maxLength.
func TestHufuPRVerifierGuidanceStatesReasonLimit(t *testing.T) {
	t.Parallel()
	session, err := LoadTeam(hufuPRTeamDir(t), nil, nil, DefaultProviderRegistry)
	if err != nil {
		t.Fatal(err)
	}
	verifier := session.Agents["finding-verifier"]
	if verifier == nil {
		t.Fatal("finding-verifier agent is missing")
	}
	for _, want := range []string{
		"`reason` has at most 700 Unicode characters",
		"decisive evidence or gap",
		"`title` has at most 200 characters",
		"`trigger` and `impact` at most 500",
		`"disposition": "inconclusive"`,
	} {
		if !strings.Contains(verifier.System, want) {
			t.Errorf("verifier prompt lacks %q", want)
		}
	}

	f := artifactKeysFixtureForSchema(t, string(session.ResultContracts[hufuPRVerificationSchema].CanonicalSchema))
	payload, _ := (&submitResultTool{coordinator: f.c, todoID: f.item.ID}).Info().Parameters["structured_payload"].(map[string]any)
	decisions, _ := payload["properties"].(map[string]any)["decisions"].(map[string]any)
	items, _ := decisions["items"].(map[string]any)
	properties, _ := items["properties"].(map[string]any)
	for _, tc := range []struct{ field, want string }{
		{"reason", "At most 700 Unicode characters"},
		{"title", "At most 200 Unicode characters"},
		{"trigger", "At most 500 Unicode characters"},
		{"impact", "At most 500 Unicode characters"},
	} {
		field, _ := properties[tc.field].(map[string]any)
		if description, _ := field["description"].(string); !strings.Contains(description, tc.want) {
			t.Errorf("submit_result %s description = %q, want %q", tc.field, description, tc.want)
		}
	}
}

// TestHufuPRVerifierReasonLengthBoundary submits the same inconclusive
// decision with an observed evidence key at 700 and 701 characters.
func TestHufuPRVerifierReasonLengthBoundary(t *testing.T) {
	t.Parallel()
	schema, err := os.ReadFile(filepath.Join(hufuPRTeamDir(t), hufuPRVerificationSchema))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		length int
		accept bool
	}{
		{"at the limit", 700, true},
		{"one character over", 701, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := artifactKeysFixtureForSchema(t, string(schema))
			f.readSource(t)
			reason := strings.Repeat("字", tc.length)
			input := fmt.Sprintf(`{"status":"success","summary":"reviewed","structured_payload":{"decisions":[{"id":"candidate-1","disposition":"inconclusive","reason":%q,"evidence":[%q]}]}}`, reason, f.key)
			tool := &submitResultTool{coordinator: f.c, todoID: f.item.ID}
			response, err := tool.Run(f.ctx, fantasy.ToolCall{Name: submitResultToolName, Input: input})
			if err != nil {
				t.Fatal(err)
			}
			if tc.accept {
				result := f.c.GetTaskResult(f.item.ID)
				if response.IsError || result == nil || result.StructuredPayload == nil || !strings.Contains(string(result.StructuredPayload.Value), reason) {
					t.Fatalf("700-character reason was not accepted: %s", response.Content)
				}
				return
			}
			if !response.IsError || f.c.GetTaskResult(f.item.ID) != nil {
				t.Fatalf("701-character reason was accepted: %s", response.Content)
			}
			candidate := cloneResultCandidate(f.c.todoItemByID(f.item.ID).ResultCandidate)
			const pointer = "/structured_payload/decisions/0/reason"
			if candidate == nil || len(candidate.Issues) != 1 || candidate.Issues[0].Pointer != pointer || candidate.Issues[0].Code != "max_length" {
				t.Fatalf("rejection did not pin a max_length candidate: %+v (%s)", candidate, response.Content)
			}
			// Length repair may only trim surrounding whitespace, so shortening
			// the reason is refused and the original candidate stays pending.
			repair := &submitResultTool{coordinator: f.c, todoID: f.item.ID, candidate: candidate}
			shortened := fmt.Sprintf(`{"edits":[{"operation":"replace","path":%q,"value":%q}]}`, pointer, strings.Repeat("字", 700))
			response, err = repair.Run(f.ctx, fantasy.ToolCall{Name: submitResultToolName, Input: shortened})
			if err != nil {
				t.Fatal(err)
			}
			if !response.IsError || f.c.GetTaskResult(f.item.ID) != nil {
				t.Fatalf("repair rewrote the reason: %s", response.Content)
			}
			if pending := f.c.todoItemByID(f.item.ID).ResultCandidate; pending == nil || pending.SHA256 != candidate.SHA256 {
				t.Fatal("rejected repair changed the pending candidate")
			}
		})
	}
}
