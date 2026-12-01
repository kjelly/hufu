package team

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestHufuPRResolvesCheckoutTargets(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture GitHub CLI uses a POSIX shell")
	}
	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	const numberPrompt = "審查 PR #62"
	const titlePrompt = "審查標題提到 race integration 的 PR"
	const descriptionPrompt = "審查把全規模案例移到獨立 CI 工作的那個 PR"
	const number = `{"action":"review","number":62}`
	const title = `{"action":"review","search_terms":["race","integration"]}`
	const description = `{"action":"review","search_terms":["full-scale","dedicated"]}`
	const explicit = `{"action":"review","number":62,"repository":"other/project"}`
	for _, test := range []struct {
		name, prompt, intent, choice, structured, wantRepo, diagnostic string
		remotes                                                        []string
		wantLookups, wantModelCalls                                    int
		preview                                                        bool
	}{
		{name: "number", prompt: numberPrompt, intent: number, wantRepo: "kjelly/hufu", wantLookups: 1, wantModelCalls: 1},
		{name: "title", prompt: titlePrompt, intent: title, choice: "1", wantRepo: "kjelly/hufu", wantLookups: 1, wantModelCalls: 2},
		{name: "description in body", prompt: descriptionPrompt, intent: description, choice: "1", wantRepo: "kjelly/hufu", wantLookups: 3, wantModelCalls: 2},
		{name: "qualified across repositories", prompt: "Review other/project#62", intent: explicit, remotes: []string{"git@github.com:fork/hufu.git"}, wantRepo: "other/project", wantLookups: 1, wantModelCalls: 1},
		{name: "cross-repository URL", prompt: "Review https://github.com/other/project/pull/62", intent: explicit, wantRepo: "other/project", wantLookups: 1, wantModelCalls: 1},
		{name: "structured target", prompt: numberPrompt, structured: explicit, wantRepo: "other/project", wantLookups: 1},
		{name: "structured preview", prompt: numberPrompt, structured: explicit, wantRepo: "other/project", preview: true},
		{name: "same GitHub repository via two remotes", prompt: numberPrompt, intent: number, remotes: []string{"ssh://git@github.com/kjelly/hufu.git"}, wantRepo: "kjelly/hufu", wantLookups: 1, wantModelCalls: 1},
		{name: "missing GitHub remote", prompt: numberPrompt, intent: number, remotes: []string{}, diagnostic: "no usable GitHub checkout", wantModelCalls: 1},
		{name: "ambiguous GitHub remotes", prompt: numberPrompt, intent: number, remotes: []string{"https://github.com/fork/hufu", "git@github.com:kjelly/hufu.git"}, diagnostic: "multiple GitHub repositories", wantModelCalls: 1},
		{name: "unknown number", prompt: "審查 PR #99", intent: `{"action":"review","number":99}`, diagnostic: "could not verify PR #99", wantLookups: 1, wantModelCalls: 1},
		{name: "no results", prompt: titlePrompt, intent: `{"action":"review","search_terms":["unindexed"]}`, diagnostic: "no matching PR", wantLookups: 1, wantModelCalls: 1},
		{name: "multiple plausible matches", prompt: titlePrompt, intent: title, choice: "null", diagnostic: "#63 Race integration follow-up (https://github.com/kjelly/hufu/pull/63)", wantLookups: 1, wantModelCalls: 2},
		{name: "selection outside returned set", prompt: titlePrompt, intent: title, choice: "64", diagnostic: "input_invalid: pr.target", wantLookups: 1, wantModelCalls: 2},
		{name: "adapter result outside repo", prompt: titlePrompt, intent: `{"action":"review","search_terms":["wrongscope"]}`, diagnostic: "outside the requested scope", wantLookups: 1, wantModelCalls: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			checkout, logPath := fakePRLookupCheckout(t, test.remotes)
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
			if test.structured != "" {
				c.SetRunInputAssignments([]RunInputAssignment{{Name: "pr.target", RawValue: []byte(test.structured), Source: RunInputSourceCLI}})
			}
			var modelRequests []SemanticRunInputRequest
			c.SetSemanticRunInputResolver(prLookupModel(func(_ context.Context, request SemanticRunInputRequest) (json.RawMessage, error) {
				modelRequests = append(modelRequests, request)
				if len(request.LookupChoices) > 0 {
					return json.RawMessage(test.choice), nil
				}
				return json.RawMessage(test.intent), nil
			}))
			c.initEventStore()

			if test.preview {
				snapshot, err := c.previewRunInputs(t.Context(), test.prompt)
				if err != nil || snapshot.Inputs[0].Source != RunInputSourceCLI {
					t.Fatalf("preview = %#v, %v", snapshot, err)
				}
			} else {
				err = c.resolveRunInputsForInvocation(t.Context(), test.prompt)
			}
			calls, readErr := os.ReadFile(logPath)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if n := strings.Count(string(calls), "\n"); n != test.wantLookups || strings.Contains(string(calls), "/files") {
				t.Fatalf("lookup calls = %s, want %d calls and no evidence collection (resolution: %v)", calls, test.wantLookups, err)
			}
			if len(modelRequests) != test.wantModelCalls {
				t.Fatalf("semantic calls = %d, want %d", len(modelRequests), test.wantModelCalls)
			}
			if test.wantModelCalls == 2 {
				choices := modelRequests[1].LookupChoices
				if len(choices) == 0 || !strings.Contains(choices[0].Label, "https://github.com/kjelly/hufu/pull/62") {
					t.Fatalf("choice data did not come from the adapter: %#v", choices)
				}
				if test.intent == description && !strings.Contains(choices[0].Description, "dedicated CI job") {
					t.Fatalf("body-only match missing from selection record: %#v", choices[0])
				}
			}
			if test.diagnostic != "" {
				if err == nil || !strings.Contains(err.Error(), test.diagnostic) || c.RunInputSnapshot() != nil {
					t.Fatalf("resolution = %v, want %q and no frozen target", err, test.diagnostic)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !test.preview {
				assertPRLookupEvidence(t, c, test.wantRepo, logPath)
			}
		})
	}
}

func fakePRLookupCheckout(t *testing.T, remotes []string) (string, string) {
	t.Helper()
	root := t.TempDir()
	if remotes == nil {
		remotes = []string{"git@github.com:kjelly/hufu.git"}
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = root
		if raw, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, raw)
		}
	}
	runGit("init", "-q")
	for i, remote := range remotes {
		runGit("remote", "add", fmt.Sprintf("remote%d", i), remote)
	}
	dir := filepath.Join(root, "original-invocation")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(root, "gh.log")
	if err := os.WriteFile(logPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	const fake = `#!/bin/sh
printf '%s\n' "$*" >> "$PR_LOOKUP_LOG"
case "$*" in
  'pr view 62 --repo github.com/'*)
    repo=${5#github.com/}
    printf '{"number":62,"url":"https://github.com/%s/pull/62","baseRefOid":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","headRefOid":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","changedFiles":1,"state":"MERGED","title":"Reviewed PR"}\n' "$repo"
    ;;
  'api --hostname github.com --method GET --paginate --slurp repos/'*'/pulls/62/files?'*)
    printf '%s\n' '[[{"filename":"source.go","status":"added","additions":1,"patch":"@@ -0,0 +1 @@\n+package example"}]]'
    ;;
  'api --hostname github.com --method GET search/issues?'*'per_page=8&q=repo%3Akjelly%2Fhufu+is%3Apr+in%3Atitle%2Cbody'*)
    case "$*" in
      *%22race%22+%22integration%22)
        printf '%s\n' '{"items":[{"number":62,"title":"Race integration inventory","body":"Main change","html_url":"https://github.com/kjelly/hufu/pull/62"},{"number":63,"title":"Race integration follow-up","html_url":"https://github.com/kjelly/hufu/pull/63"}]}'
        ;;
      *%22dedicated%22)
        case "$*" in *%22full-scale%22*) printf '%s\n' '{"items":[]}'; exit 0 ;; esac
        printf '%s' '{"items":[{"number":62,"title":"Batch reviews","html_url":"https://github.com/kjelly/hufu/pull/62","body":"'
        i=0
        while [ "$i" -lt 80 ]; do printf 'Unrelated preamble. '; i=$((i + 1)); done
        printf '%s\n' 'Move the full scale case to a dedicated CI job."}]}'
        ;;
      *%22wrongscope%22)
        printf '%s\n' '{"items":[{"number":62,"title":"from elsewhere","html_url":"https://github.com/fork/hufu/pull/62"}]}'
        ;;
      *) printf '%s\n' '{"items":[]}' ;;
    esac
    ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(root, "gh"), []byte(fake), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("PR_LOOKUP_LOG", logPath)
	return dir, logPath
}

func assertPRLookupEvidence(t *testing.T, c *Coordinator, repo, logPath string) {
	t.Helper()
	snapshot := c.RunInputSnapshot()
	if err := ValidateRunInputSnapshot(snapshot); err != nil {
		t.Fatal(err)
	}
	input := snapshot.Inputs[0]
	want := fmt.Sprintf(`{"action":"review","number":62,"repository":"%s"}`, repo)
	if string(input.CanonicalValue) != want {
		t.Fatalf("frozen input = %s, want %s", input.CanonicalValue, want)
	}
	index := slices.IndexFunc(c.session.ContractTasks, func(task TaskDef) bool { return task.ID == "fetch-pr" })
	if index < 0 {
		t.Fatal("missing fetch-pr contract")
	}
	fetch := c.session.ContractTasks[index]
	bound, _, err := MaterializeAction(*fetch.Action, fetch.Action.InputBindings, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	provider, ok := c.session.ProviderRegistry.Get(bound.Capability)
	if !ok {
		t.Fatal("missing read-only PR provider")
	}
	out, err := provider.Execute(WithActionEnvironment(t.Context(), ActionEnvironment{Workspace: c.session.Workspace}), bound)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), input.ValueHash) || !strings.Contains(string(raw), "GitHub PR workset") ||
		!strings.Contains(string(raw), "https://github.com/"+repo+"/pull/62") {
		t.Fatalf("bound action did not publish verified scope and review workset: %s", raw)
	}
	calls, err := os.ReadFile(logPath)
	if err != nil || !strings.Contains(string(calls), "repos/"+repo+"/pulls/62/files") {
		t.Fatalf("selected target did not reach review evidence: %s (%v)", calls, err)
	}
}

type prLookupModel func(context.Context, SemanticRunInputRequest) (json.RawMessage, error)

func (m prLookupModel) Resolve(ctx context.Context, request SemanticRunInputRequest) (json.RawMessage, error) {
	return m(ctx, request)
}
