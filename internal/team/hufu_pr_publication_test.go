package team

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// The pr.target resolver receives pr.publish-review as a context input, so a
// publication request for an action other than review fails during input
// resolution before Hufu reads the checkout or calls GitHub.
func TestHufuPRRejectsPublicationOutsideReviewBeforeGitHub(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture GitHub CLI uses a POSIX shell")
	}
	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	for _, tc := range []struct {
		name, prompt, intent, structured string
		wantModelCalls                   int
		allowed                          bool
	}{
		{name: "explicit target", prompt: "Summarize kjelly/hufu#62", structured: `{"action":"summarize","number":62,"repository":"kjelly/hufu"}`},
		{name: "prompt number", prompt: "Summarize PR #62", intent: `{"action":"summarize","number":62}`, wantModelCalls: 1},
		{name: "prompt description", prompt: "Diagnose CI for the race integration PR", intent: `{"action":"triage_ci","search_terms":["race","integration"]}`, wantModelCalls: 1},
		{name: "review publishes", prompt: "Review PR #62", intent: `{"action":"review","number":62}`, wantModelCalls: 1, allowed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkout, logPath := fakePRLookupCheckout(t, nil)
			session, err := LoadTeam(filepath.Join(filepath.Dir(source), "..", "..", ".agent-teams", "hufu-pr"), nil, nil, DefaultProviderRegistry)
			if err != nil {
				t.Fatal(err)
			}
			session.Workspace = t.TempDir()
			c := newTestCoordinator(t, withCoordinatorWorkspace(session.Workspace))
			c.session = session
			c.projectDir = session.Workspace
			c.SetRunInputInvocationDir(checkout)
			c.SetSessionData(NewSession())
			assignments := []RunInputAssignment{{Name: "pr.publish-review", RawValue: []byte(`true`), Source: RunInputSourceCLI}}
			if tc.structured != "" {
				assignments = append(assignments, RunInputAssignment{Name: "pr.target", RawValue: []byte(tc.structured), Source: RunInputSourceCLI})
			}
			c.SetRunInputAssignments(assignments)
			modelCalls := 0
			c.SetSemanticRunInputResolver(prLookupModel(func(_ context.Context, request SemanticRunInputRequest) (json.RawMessage, error) {
				if request.InputName == "pr.target-language" {
					if !tc.allowed {
						t.Error("language resolution ran after publication was rejected")
					}
					return json.RawMessage(`"en"`), nil
				}
				modelCalls++
				return json.RawMessage(tc.intent), nil
			}))
			c.initEventStore()

			// Start from the invocation's input preparation, which runs
			// before input resolution and any provider execution.
			err = c.prepareInvocationInputs(t.Context(), tc.prompt)
			calls, readErr := os.ReadFile(logPath)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if modelCalls != tc.wantModelCalls {
				t.Fatalf("semantic calls = %d, want %d", modelCalls, tc.wantModelCalls)
			}
			if tc.allowed {
				if err != nil || len(calls) == 0 || c.RunInputSnapshot() == nil {
					t.Fatalf("review with publication = %v, gh calls %q", err, calls)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "pr.publish-review requires the review action") || c.RunInputSnapshot() != nil {
				t.Fatalf("resolution = %v, want a publication rejection and no frozen input", err)
			}
			if len(calls) != 0 {
				t.Fatalf("rejected invocation called GitHub: %q", calls)
			}
		})
	}
}

func assertPRPublicationCalls(t *testing.T, logPath string, published bool, markers ...string) {
	t.Helper()
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	calls := string(raw)
	if got := strings.Count(calls, "--method POST") + strings.Count(calls, "--method PATCH"); published != (got == 1) || got > 1 {
		t.Fatalf("GitHub writes = %d, publish = %t; calls: %s", got, published, calls)
	}
	if published {
		for _, want := range append(markers, "Code review follow-up for PR #62") {
			if !strings.Contains(calls, want) {
				t.Errorf("GitHub issue body did not include %q", want)
			}
		}
	}
}

func assertPRPublicationReport(t *testing.T, workspace, runID string) {
	t.Helper()
	events, err := readValidatedEventJournal(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(events, func(event RunEvent) bool {
		return event.Type == string(EventRunFinished) && event.RunID == runID
	})
	if index < 0 {
		t.Fatal("publication run has no terminal event")
	}
	saved, err := LoadRunReport(t.Context(), workspace, events[index].ID)
	if err != nil {
		t.Fatal(err)
	}
	if sections := saved.Sections; len(sections) != 1 || sections[0].Markdown != "https://github.com/kjelly/hufu/issues/99" {
		t.Fatalf("saved report did not expose the verified publication URL: %+v", sections)
	}
}
