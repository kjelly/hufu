package team

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/tools"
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
				if request.InputName == "pr.target-language" {
					return json.RawMessage(`"en"`), nil
				}
				modelRequests = append(modelRequests, request)
				if len(request.LookupChoices) > 0 {
					return json.RawMessage(test.choice), nil
				}
				return json.RawMessage(test.intent), nil
			}))
			c.initEventStore()

			if test.preview {
				snapshot, err := c.previewRunInputs(t.Context(), test.prompt)
				if err != nil || !slices.ContainsFunc(snapshot.Inputs, func(input ResolvedRunInput) bool {
					return input.Name == "pr.target" && input.Source == RunInputSourceCLI
				}) {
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

// prLookupSettings is the per-checkout file the fake GitHub CLI sources when a
// parent test shares one command with its parallel subtests.
const prLookupSettings = "pr-lookup.env"

var prLookupVariables = []string{"PR_LOOKUP_LOG", "PR_LOOKUP_STATE", "PR_LOOKUP_CHANGED_FILES", "PR_LOOKUP_FILE_PAGES",
	"PR_LOOKUP_SOURCE_FAILURES", "PR_LOOKUP_SOURCE_FILE", "PR_LOOKUP_LOST_PUBLICATION", "PR_LOOKUP_EXISTING_COMMENT"}

// sharePRLookupCommand puts one fake GitHub CLI on PATH for a serial parent
// test, so its subtests can run in parallel without changing the process
// environment. Each subtest's fakePRLookupCheckout then records its settings
// next to its own checkout, and the command reads them through the
// HUFU_REPOSITORY the runtime passes to every action.
func sharePRLookupCommand(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	writeFakePRLookupCommand(t, bin)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("PR_LOOKUP_SHARED", "1")
	for _, name := range prLookupVariables {
		t.Setenv(name, "")
	}
}

// prReviewScenarioSlots bounds how many scripted review lifecycles run at
// once. Each lifecycle already runs its reviewer models and action
// subprocesses concurrently, so two leave half of a four-CPU runner to them.
var prReviewScenarioSlots = make(chan struct{}, 2)

// parallelPRReviewScenario runs a subtest of a serial parent that called
// sharePRLookupCommand in parallel with its siblings, within the bound above.
func parallelPRReviewScenario(t *testing.T) {
	t.Helper()
	t.Parallel()
	prReviewScenarioSlots <- struct{}{}
	t.Cleanup(func() { <-prReviewScenarioSlots })
}

// setPRLookupEnv sets one fake GitHub CLI variable for the checkout's test:
// in its settings file under a shared command, otherwise in the environment.
func setPRLookupEnv(t *testing.T, checkout, name, value string) {
	t.Helper()
	if !slices.Contains(prLookupVariables, name) {
		t.Fatalf("unknown fake GitHub CLI variable %q", name)
	}
	if os.Getenv("PR_LOOKUP_SHARED") == "" {
		t.Setenv(name, value)
		return
	}
	settings, err := os.OpenFile(filepath.Join(filepath.Dir(checkout), prLookupSettings), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintf(settings, "%s='%s'\n", name, strings.ReplaceAll(value, "'", `'\''`))
	if closeErr := settings.Close(); err != nil || closeErr != nil {
		t.Fatal(errors.Join(err, closeErr))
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
	if os.Getenv("PR_LOOKUP_SHARED") != "" {
		if err := os.WriteFile(filepath.Join(root, prLookupSettings), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		setPRLookupEnv(t, dir, "PR_LOOKUP_LOG", logPath)
		return dir, logPath
	}
	writeFakePRLookupCommand(t, root)
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("PR_LOOKUP_LOG", logPath)
	t.Setenv("PR_LOOKUP_CHANGED_FILES", "")
	t.Setenv("PR_LOOKUP_FILE_PAGES", "")
	t.Setenv("PR_LOOKUP_SOURCE_FAILURES", "")
	t.Setenv("PR_LOOKUP_LOST_PUBLICATION", "")
	t.Setenv("PR_LOOKUP_EXISTING_COMMENT", "")
	return dir, logPath
}

func writeFakePRLookupCommand(t *testing.T, bin string) {
	t.Helper()
	const fake = `#!/bin/sh
# A shared command reads the calling test's settings from beside its checkout.
if [ -n "$PR_LOOKUP_SHARED" ]; then
  . "$HUFU_REPOSITORY/../pr-lookup.env" || exit 97
fi
printf '%s\n' "$*" >> "$PR_LOOKUP_LOG"
# PR_LOOKUP_SOURCE_FAILURES makes the first N frozen source reads answer 502.
case "$*" in
  'api --hostname github.com --method GET --include repos/kjelly/hufu/contents/source-'*)
    failed=$(cat "$PR_LOOKUP_LOG.failed" 2>/dev/null || echo 0)
    if [ "$failed" -lt "${PR_LOOKUP_SOURCE_FAILURES:-0}" ]; then
      echo $((failed + 1)) > "$PR_LOOKUP_LOG.failed"
      printf 'HTTP/2.0 502 Bad Gateway\r\n\r\n'
      echo 'gh: HTTP 502' >&2
      exit 1
    fi
    ;;
esac
# Source lookups pass --include, so the status line and headers precede the body.
case "$*" in
  'api --hostname github.com --method GET --include '*) printf 'HTTP/2.0 200 OK\nContent-Type: application/json\r\n\r\n' ;;
esac
case "$*" in
  'pr view 62 --repo github.com/'*)
    repo=${5#github.com/}
    printf '{"number":62,"url":"https://github.com/%s/pull/62","baseRefOid":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","headRefOid":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","changedFiles":%d,"state":"%s","title":"Reviewed PR"}\n' "$repo" "${PR_LOOKUP_CHANGED_FILES:-3}" "${PR_LOOKUP_STATE:-MERGED}"
    ;;
  'api --hostname github.com --method GET --paginate --slurp repos/'*'/pulls/62/files?'*)
    if [ -n "$PR_LOOKUP_FILE_PAGES" ]; then
      cat -- "$PR_LOOKUP_FILE_PAGES"
    else
      printf '%s\n' '[[{"filename":"source.go","status":"modified","additions":1,"patch":"@@ -1 +1,2 @@\n+subprocess()\n preserve()"},{"filename":"old guard.go","status":"removed","deletions":1,"patch":"@@ -1 +0,0 @@\n-if quote != \"\" { return }"},{"filename":"mismatch.go","status":"added","additions":1,"patch":"@@ -0,0 +1 @@\n+package example"}]]'
    fi
    ;;
  'api --hostname github.com --method GET --include repos/kjelly/hufu/contents/source-'*'.go?ref=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb')
    path=${7#repos/kjelly/hufu/contents/}
    path=${path%%\?*}
    line='// review code review code review code review code review code review code review code review code '
    body=$(awk -v l="$line" 'BEGIN{for(i=0;i<180;i++) printf "%s\n", l}' | base64 | tr -d '\n')
    printf '{"type":"file","path":"%s","encoding":"base64","size":18000,"content":"%s"}\n' "$path" "$body"
    ;;
  'api --hostname github.com --method GET --include repos/kjelly/hufu/contents/source.go?ref=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb')
    printf '%s\n' '{"type":"file","path":"source.go","encoding":"base64","size":24,"content":"c3VicHJvY2VzcygpCnByZXNlcnZlKCkK"}'
    ;;
  'api --hostname github.com --method GET --include repos/kjelly/hufu/contents/internal/team/token_budget.go?ref=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb')
    # PR_LOOKUP_SOURCE_FILE holds this file at the head revision.
    printf '{"type":"file","path":"internal/team/token_budget.go","encoding":"base64","size":%d,"content":"%s"}\n' "$(wc -c < "$PR_LOOKUP_SOURCE_FILE")" "$(base64 < "$PR_LOOKUP_SOURCE_FILE" | tr -d '\n')"
    ;;
  'api --hostname github.com --method GET --include repos/kjelly/hufu/contents/mismatch.go?ref=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb')
    printf '%s\n' '{"type":"file","path":"mismatch.go","encoding":"base64","size":13,"content":"c3VicHJvY2VzcygpCg=="}'
    ;;
  'api --hostname github.com --method GET --include --jq '*'/compare/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa...bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb?per_page=1')
    printf '%s\n' '{"base":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","merge_base":"cccccccccccccccccccccccccccccccccccccccc"}'
    ;;
  'api --hostname github.com --method GET --include repos/kjelly/hufu/contents/old%20guard.go?ref=cccccccccccccccccccccccccccccccccccccccc')
    printf '%s\n' '{"type":"file","path":"old guard.go","encoding":"base64","size":26,"content":"aWYgcXVvdGUgIT0gIiIgeyByZXR1cm4gfQo="}'
    ;;
  'api --hostname github.com user')
    printf '%s\n' '{"login":"fixture"}'
    ;;
  'api --hostname github.com --method GET --paginate --jq '*'/issues/62/comments?per_page=100')
    if [ "$PR_LOOKUP_EXISTING_COMMENT" = "yes" ]; then
      # Model gh's jq projection of a comment owned by fixture with the PR marker.
      case "$8" in
        *'.user.login == "fixture"'*'startswith("<!-- hufu-pr-review:62 -->")'*)
          printf '%s\n' '{"id":4321,"number":null}' ;;
      esac
    fi
    ;;
  'api --hostname github.com --method POST --input - repos/kjelly/hufu/issues/62/comments')
    printf '%s\n' "$(cat)" >> "$PR_LOOKUP_LOG"
    printf '%s\n' '{"id":1234,"html_url":"https://github.com/kjelly/hufu/pull/62#issuecomment-1234"}'
    ;;
  'api --hostname github.com --method PATCH --input - repos/kjelly/hufu/issues/comments/4321')
    printf '%s\n' "$(cat)" >> "$PR_LOOKUP_LOG"
    printf '%s\n' '{"id":4321,"html_url":"https://github.com/kjelly/hufu/pull/62#issuecomment-4321"}'
    ;;
  'api --hostname github.com --method GET --paginate --jq '*'/issues?state=all&per_page=100&creator=fixture')
    if [ -f "$PR_LOOKUP_LOG.created" ] && [ "$PR_LOOKUP_LOST_PUBLICATION" = "visible" ]; then
      printf '%s\n' '{"id":1234,"number":99}'
    fi
    ;;
  'api --hostname github.com --method GET repos/kjelly/hufu/issues/99')
    created=$(cat -- "$PR_LOOKUP_LOG.created")
    printf '%s%s\n' "${created%\}}" ',"id":1234,"number":99,"html_url":"https://github.com/kjelly/hufu/issues/99"}'
    ;;
  'api --hostname github.com --method POST --input - repos/kjelly/hufu/issues')
    # Keep the complete request body on its own log line for prPublicationWrites.
    body=$(cat)
    printf '%s\n' "$body" >> "$PR_LOOKUP_LOG"
    if [ -n "$PR_LOOKUP_LOST_PUBLICATION" ]; then
      printf '%s\n' "$body" > "$PR_LOOKUP_LOG.created"
      printf '%s\n' 'fixture: GitHub response lost after creating issue' >&2
      exit 1
    fi
    printf '%s\n' '{"id":1234,"number":99,"html_url":"https://github.com/kjelly/hufu/issues/99"}'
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
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(fake), 0o700); err != nil {
		t.Fatal(err)
	}
}

func assertPRLookupEvidence(t *testing.T, c *Coordinator, repo, logPath string) {
	t.Helper()
	snapshot := c.RunInputSnapshot()
	if err := ValidateRunInputSnapshot(snapshot); err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(snapshot.Inputs, func(input ResolvedRunInput) bool { return input.Name == "pr.target" })
	if index < 0 {
		t.Fatal("missing pr.target input")
	}
	input := snapshot.Inputs[index]
	want := fmt.Sprintf(`{"action":"review","number":62,"repository":"%s"}`, repo)
	if string(input.CanonicalValue) != want {
		t.Fatalf("frozen input = %s, want %s", input.CanonicalValue, want)
	}
	index = slices.IndexFunc(c.session.ContractTasks, func(task TaskDef) bool { return task.ID == "fetch-pr" })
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

// dualReviewCase drives both reviewers through one work turn. A scripted
// worker returns terminal after reading the evidence and continuation for its
// tool-free report continuation; Fantasy's response falls back to the latest
// nonblank text, so narration can stand in for an empty terminal step. With
// stream set, reviewers instead run through the provider fixture and the n-th
// work request of each model receives stream[n].
type dualReviewCase struct {
	name            string
	narration       string
	terminal        fantasy.StepResult
	continuation    fantasy.StepResult
	stream          []reviewerStreamTurn
	maxSteps        int
	disableThinking bool
	// resumed expects one tool-free continuation per reviewer; report is the
	// text the collector must receive.
	resumed bool
	report  string
	// collectorStatus is the status the collector claims. collectorReportStatus,
	// when set, is a report_status it supplies although the runtime owns it.
	collectorStatus       string
	collectorReportStatus string
	// incomplete marks a stopped-work collection; accepted expects a verified
	// report from both reviewers and passing blocking acceptance.
	incomplete bool
	accepted   bool
	publish    bool
}

// declaredReport appends the reviewer's delivery declaration to a report.
func declaredReport(report, status string) string {
	return report + "\n\n```" + workDeclarationFence + "\n{\"report_status\": \"" + status + "\"}\n```"
}

// reviewerStreamTurn is one provider response to a reviewer work request.
// read calls view_artifact for the assigned evidence; cut starts that call but
// ends its arguments at the output limit.
type reviewerStreamTurn struct {
	read      bool
	cut       bool
	text      string
	reasoning string
	finish    string
}

func reviewStep(text string, finish fantasy.FinishReason) fantasy.StepResult {
	step := fantasy.StepResult{Response: fantasy.Response{FinishReason: finish}}
	if text != "" {
		step.Content = fantasy.ResponseContent{fantasy.TextContent{Text: text}}
	}
	return step
}

func reviewTurn(narration string, steps ...fantasy.StepResult) *fantasy.AgentResult {
	result := &fantasy.AgentResult{Steps: steps}
	for _, step := range steps {
		if strings.TrimSpace(step.Content.Text()) != "" {
			result.Response = step.Response
		}
	}
	if strings.TrimSpace(result.Response.Content.Text()) == "" && narration != "" {
		result.Response.Content = fantasy.ResponseContent{fantasy.TextContent{Text: narration}}
	}
	return result
}

func writeReviewerStream(t *testing.T, w http.ResponseWriter, model, evidence string, turn reviewerStreamTurn) {
	t.Helper()
	delta := map[string]any{"role": "assistant"}
	if turn.text != "" {
		delta["content"] = turn.text
	}
	if turn.reasoning != "" {
		delta["reasoning"] = turn.reasoning
	}
	call := func(id, arguments string) {
		delta["tool_calls"] = []any{map[string]any{"index": 0, "id": id, "type": "function",
			"function": map[string]any{"name": "view_artifact", "arguments": arguments}}}
	}
	if turn.read {
		call("read-"+model, fmt.Sprintf(`{"artifact_ref":%q,"byte_offset":0,"byte_limit":16384}`, evidence))
	}
	if turn.cut {
		call("cut-"+model, `{"artifact_ref":"`+evidence[:8])
	}
	writeNativeRepairStream(t, w, delta, turn.finish, model)
}

func TestHufuPRLegacyRuntimeCollection(t *testing.T) {
	const (
		reviewed   = "Reviewed the patch behavior."
		zeroReview = "Reviewed the error handling and tests in the patch; no actionable defect found."
		progress   = "已讀取變更，準備開始審查"
	)
	delivered := reviewStep(declaredReport(reviewed, "delivered"), fantasy.FinishReasonStop)
	read := reviewerStreamTurn{read: true, finish: "tool_calls"}
	for _, tc := range []dualReviewCase{
		{name: "capped_report_resumes", terminal: reviewStep("", fantasy.FinishReasonLength), continuation: delivered,
			resumed: true, report: reviewed, collectorStatus: "success", accepted: true},
		{name: "empty_terminal_step_after_narration_resumes", narration: "I will read the PR artifact.", terminal: reviewStep("", fantasy.FinishReasonStop),
			continuation: delivered, resumed: true, report: reviewed, collectorStatus: "success", accepted: true},
		{name: "concise_zero_finding_report_passes", terminal: reviewStep(declaredReport(zeroReview, "delivered"), fantasy.FinishReasonStop),
			report: zeroReview, collectorStatus: "success", accepted: true, publish: true},
		{name: "progress_only_reply_rejects_claimed_delivery", terminal: reviewStep(progress, fantasy.FinishReasonStop),
			report: progress, collectorStatus: "success", collectorReportStatus: "delivered"},
		{name: "declaration_only_reply_is_rejected", terminal: reviewStep(declaredReport("", "delivered"), fantasy.FinishReasonStop),
			collectorStatus: "success", publish: true},
		{name: "duplicate_declarations_reject_legacy_result", terminal: reviewStep(declaredReport(declaredReport(reviewed, "delivered"), "delivered"), fantasy.FinishReasonStop),
			collectorStatus: "success"},
		{name: "progress_only_reply_rejects_claimed_success", terminal: reviewStep(progress, fantasy.FinishReasonStop),
			report: progress, collectorStatus: "success"},
		{name: "undeclared_status_value_is_rejected", terminal: reviewStep(declaredReport(reviewed, "done"), fantasy.FinishReasonStop),
			report: reviewed, collectorStatus: "success"},
		{name: "declared_unavailable_report_fails_acceptance", terminal: reviewStep("", fantasy.FinishReasonLength), resumed: true,
			continuation: reviewStep(declaredReport("Evidence read; no analysis yet.", "unavailable"), fantasy.FinishReasonStop), collectorStatus: "success"},
		{name: "empty_continuation_after_capped_fragment", terminal: reviewStep("Partial review of", fantasy.FinishReasonLength),
			continuation: reviewStep("", fantasy.FinishReasonStop), resumed: true, collectorStatus: "partial", incomplete: true},
		{name: "capped_continuation", terminal: reviewStep("", fantasy.FinishReasonLength),
			continuation: reviewStep(declaredReport("Partial continuation", "delivered"), fantasy.FinishReasonLength), resumed: true, collectorStatus: "partial", incomplete: true},
		{name: "incomplete_report_rejects_claimed_success", terminal: reviewStep("", fantasy.FinishReasonLength),
			continuation: reviewStep("", fantasy.FinishReasonStop), resumed: true, collectorStatus: "success", collectorReportStatus: "delivered", incomplete: true},
		{name: "streamed_cut_tool_call_resumes_without_tools", stream: []reviewerStreamTurn{read, {cut: true, finish: "length"}, {text: declaredReport(reviewed, "delivered"), finish: "stop"}},
			disableThinking: true, resumed: true, report: reviewed, collectorStatus: "success", accepted: true},
		{name: "streamed_last_allowed_step_capped", maxSteps: 2, stream: []reviewerStreamTurn{read, {text: "Partial review of", finish: "length"}},
			collectorStatus: "partial", incomplete: true},
		{name: "streamed_content_filtered_report_resumes", stream: []reviewerStreamTurn{read, {text: "Partial review of", finish: "content_filter"},
			{text: declaredReport(reviewed, "delivered"), finish: "stop"}},
			disableThinking: true, resumed: true, report: reviewed, collectorStatus: "success", accepted: true},
		{name: "streamed_content_filtered_continuation_is_incomplete", stream: []reviewerStreamTurn{read, {text: "Partial review of", finish: "content_filter"},
			{text: declaredReport("Filtered continuation", "delivered"), finish: "content_filter"}},
			disableThinking: true, resumed: true, collectorStatus: "partial", incomplete: true},
		{name: "streamed_content_filtered_report_rejects_claimed_success", stream: []reviewerStreamTurn{read,
			{text: "Partial review of", finish: "content_filter"}, {text: "", finish: "stop"}},
			disableThinking: true, resumed: true, collectorStatus: "success", collectorReportStatus: "delivered", incomplete: true},
		{name: "streamed_unrecognized_finish_reason_resumes", stream: []reviewerStreamTurn{read, {text: "Partial review of", finish: "provider_halt"},
			{text: declaredReport(reviewed, "delivered"), finish: "stop"}},
			disableThinking: true, resumed: true, report: reviewed, collectorStatus: "success", accepted: true},
		{name: "reasoning_only_at_limit_twice", stream: []reviewerStreamTurn{read,
			{reasoning: "Analysis without a report.", finish: "length"},
			{reasoning: "More analysis without a report.", finish: "length"}},
			resumed: true, collectorStatus: "partial", incomplete: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testHufuPRDualReview(t, tc)
		})
	}
}

func testHufuPRDualReview(t *testing.T, tc dualReviewCase) {
	t.Helper()
	accepted := tc.accepted
	if runtime.GOOS == "windows" {
		t.Skip("fixture GitHub CLI uses a POSIX shell")
	}
	checkout, logPath := fakePRLookupCheckout(t, nil)
	var vars map[string]string
	wantReasoningEffort := "low"
	if tc.disableThinking {
		vars = map[string]string{"PR_REVIEW_DISABLE_THINKING": "true"}
		wantReasoningEffort = "none"
	}
	var coordinator atomic.Pointer[Coordinator]
	// evidence is the artifact every reviewer of the one workset reads.
	evidence := func() string {
		for _, item := range coordinator.Load().taskTracker.TodoList().Items() {
			if item.WorksetBinding != nil && len(item.WorksetBinding.Inputs) > 0 {
				return item.WorksetBinding.Inputs[0].ID
			}
		}
		return ""
	}
	var workMu sync.Mutex
	workRequests := map[string][]string{}
	collected := make(chan string, 8)
	var providerRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			_, _ = fmt.Fprint(w, `{"parameters":"num_ctx 131072","capabilities":["completion","tools"]}`)
			return
		}
		var request struct {
			Model           string          `json:"model"`
			Messages        json.RawMessage `json:"messages"`
			Tools           json.RawMessage `json:"tools"`
			ReasoningEffort string          `json:"reasoning_effort"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		providerRequests.Add(1)
		if request.ReasoningEffort != wantReasoningEffort {
			t.Errorf("%s reasoning effort = %q, want %q", request.Model, request.ReasoningEffort, wantReasoningEffort)
		}
		messages := string(request.Messages)
		if !strings.Contains(messages, jsonStringContent(resultCollectorTextSystem)) {
			workMu.Lock()
			turn := len(workRequests[request.Model])
			workRequests[request.Model] = append(workRequests[request.Model], messages+"\ntools="+string(request.Tools))
			workMu.Unlock()
			if turn >= len(tc.stream) {
				t.Errorf("unexpected work request %d for %s", turn+1, request.Model)
				http.Error(w, "unexpected request", http.StatusBadRequest)
				return
			}
			writeReviewerStream(t, w, request.Model, evidence(), tc.stream[turn])
			return
		}
		collected <- request.Model
		if tc.report != "" && !strings.Contains(messages, tc.report) {
			t.Errorf("collector did not receive the worker report %q", tc.report)
		}
		if got := strings.Contains(messages, "## Work report incomplete"); got != tc.incomplete {
			t.Errorf("collector incomplete-report notice = %t, want %t", got, tc.incomplete)
		}
		limitations := `[]`
		if tc.collectorStatus != "success" {
			limitations = `["No complete review was delivered"]`
		}
		reportStatus := ""
		if tc.collectorReportStatus != "" {
			reportStatus = fmt.Sprintf(`"report_status":%q,`, tc.collectorReportStatus)
		}
		report := fmt.Sprintf(`{"status":%q,"summary":%q,"structured_payload":{%s"report":%q,"findings":[],"limitations":%s}}`,
			tc.collectorStatus, request.Model+" reviewed", reportStatus, request.Model+" report", limitations)
		writeNativeRepairStream(t, w, map[string]any{"content": report}, "stop", request.Model)
	}))
	t.Cleanup(server.Close)

	c := newPRReviewCoordinator(t, checkout, server.URL, tc.maxSteps, 0, vars, func(session *TeamSession) {
		session.Agents["reviewer"].ResultTransport = agent.ResultTransportRuntime
		session.Config.CollectorResponseChannel = agent.CollectorResponseTextJSON
		for i := range session.ContractTasks {
			task := &session.ContractTasks[i]
			if task.ID == "analyze-pr" {
				// Exercise the legacy collector with the current runtime-owned inputs.
				task.ResultContractSpec.Schema = "schemas/pr-report-v1.json"
				task.Execution.SubmitAfterRequiredReads = false
				task.VerifySpec.TaskResultAssertions = append(task.VerifySpec.TaskResultAssertions, TaskResultAssertion{
					Pointer: "/structured_payload/value/report_status", Op: "equals", Value: "delivered",
				})
			}
		}
		if err := compileTeamResultContracts(session); err != nil {
			t.Fatal(err)
		}
	})
	if tc.publish {
		assignments := append(slices.Clone(c.runInputAssignments), RunInputAssignment{Name: "pr.publish-review", RawValue: []byte(`true`), Source: RunInputSourceCLI})
		c.SetRunInputAssignments(assignments)
	}
	ctx, _ := startPRReviewTestRun(t, c)
	coordinator.Store(c)
	dispatch := func(ctx context.Context, id string, sources ...string) (string, error) {
		return c.ExecuteTasks(ctx, []TaskDef{{Agent: "reviewer", ContractID: id, Goal: id, EvidenceFrom: sources}})
	}
	if output, err := dispatch(ctx, "fetch-pr"); err != nil {
		t.Fatalf("fetch-pr: %v (%s)", err, output)
	}
	workers := make(chan *TodoItem, 2)
	release := make(chan struct{})
	var continuations atomic.Int32
	if tc.stream == nil {
		c.workerAgentOverride = scriptWorker(scriptedTurn{stream: func(ctx context.Context, call fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
			if call.ToolChoice != nil && *call.ToolChoice == fantasy.ToolChoiceNone {
				continuations.Add(1)
				return reviewTurn("", tc.continuation), nil
			}
			id, _ := ctx.Value(todoIDKey{}).(string)
			item := c.todoItemByID(id)
			workers <- item
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			ref := item.WorksetBinding.Inputs[0]
			view := c.gatePolicyTools([]fantasy.AgentTool{tools.NewArtifactViewTool(tools.WithArtifactOpener(c.openArtifactRef))})[0]
			read, err := view.Run(ctx, fantasy.ToolCall{ID: "read-pr", Name: "view_artifact", Input: fmt.Sprintf(`{"artifact_ref":%q,"byte_offset":0,"byte_limit":16384}`, ref.ID)})
			if err != nil || read.IsError {
				return nil, fmt.Errorf("read PR artifact: %s (%v)", read.Content, err)
			}
			return reviewTurn(tc.narration, tc.terminal), nil
		}})
	}

	reviewCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	type dispatchResult struct {
		output string
		err    error
	}
	done := make(chan dispatchResult, 1)
	go func() {
		output, err := dispatch(reviewCtx, "analyze-pr")
		done <- dispatchResult{output, err}
	}()
	var items []*TodoItem
	var result dispatchResult
	if tc.stream == nil {
		for range 2 {
			select {
			case item := <-workers:
				items = append(items, item)
			case result := <-done:
				t.Fatalf("analyze-pr ended before both models started: %v (%s)", result.err, result.output)
			case <-reviewCtx.Done():
				result := <-done
				t.Fatalf("expected both models to overlap, saw %d: %v (%s)", len(items), result.err, result.output)
			}
		}
		close(release)
		result = <-done
		if want := map[bool]int32{true: 2}[tc.resumed]; continuations.Load() != want {
			t.Fatalf("tool-free continuations = %d, want %d", continuations.Load(), want)
		}
	} else {
		result = <-done
		for _, item := range c.taskTracker.TodoList().Items() {
			if item.ContractID == "analyze-pr" {
				items = append(items, item)
			}
		}
		if len(items) != 2 {
			t.Fatalf("expected two reviewer tasks, got %d: %v (%s)", len(items), result.err, result.output)
		}
		workMu.Lock()
		for model, requests := range workRequests {
			if len(requests) != len(tc.stream) {
				t.Errorf("%s work requests = %d, want %d", model, len(requests), len(tc.stream))
			}
			for turn, request := range requests {
				// A call cut off at the output limit is never executed, so no
				// later request carries a result for it.
				if strings.Contains(request, "cut-"+model) {
					t.Errorf("%s request %d carries the truncated tool call", model, turn+1)
				}
				toolFree := strings.HasSuffix(request, "tools=")
				if want := tc.resumed && turn == len(requests)-1; toolFree != want {
					t.Errorf("%s request %d tool-free = %t, want %t", model, turn+1, toolFree, want)
				}
			}
		}
		workMu.Unlock()
		// Every provider request made so far settles exactly once: work the
		// provider cut short and the continuation it triggered are neither
		// settled twice nor skipped.
		events, err := c.EventJournal().ReadEvents(ctx)
		if err != nil {
			t.Fatal(err)
		}
		settled := 0
		for _, event := range events {
			if event.Type == string(EventProviderInvocationSettled) {
				settled++
			}
		}
		if want := int(providerRequests.Load()); settled != want {
			t.Errorf("provider settlements = %d, want one per provider request (%d)", settled, want)
		}
		for _, item := range items {
			if tc.maxSteps > 0 {
				budget := c.todoItemByID(item.ID).ExecutionReceipt.StepBudget
				if budget == nil || budget.Used > tc.maxSteps {
					t.Errorf("%s step budget = %+v, limit %d", item.ExecutionTarget, budget, tc.maxSteps)
				}
			}
		}
	}
	if !accepted {
		for _, item := range items {
			verified := c.todoItemByID(item.ID)
			var stopReason, sealedStopReason string
			if receipt := verified.ExecutionReceipt; receipt != nil {
				stopReason = receipt.WorkStopReason
			}
			if cp := currentResultCollection(verified); cp != nil {
				if work, err := c.loadCollectionWork(ctx, verified, cp); err == nil {
					sealedStopReason = work.StopReason
				}
			}
			if tc.incomplete != (stopReason == workStopReportIncomplete) || tc.incomplete != (sealedStopReason == workStopReportIncomplete) {
				t.Errorf("%s stop reason = %q, sealed = %q, incomplete = %t", item.ExecutionTarget, stopReason, sealedStopReason, tc.incomplete)
			}
			if tc.collectorStatus == "success" && verified.TypedResult != nil && verified.TypedResult.Status == TaskResultStatusSuccess &&
				strings.Contains(string(verified.TypedResult.StructuredPayload.Value), `"report_status":"delivered"`) {
				t.Errorf("%s accepted a delivered success without the reviewer's delivery declaration", item.ExecutionTarget)
			}
		}
		acceptance, err := c.runTeamAcceptance(ctx)
		if err == nil || acceptance == nil || acceptance.Passed {
			t.Fatalf("undelivered reports should fail blocking acceptance: %+v (%v)", acceptance, err)
		}
		assertPRPublicationCalls(t, logPath, false)
		return
	}
	if result.err != nil {
		t.Fatalf("analyze-pr: %v (%s)", result.err, result.output)
	}
	models := []string{items[0].ExecutionTarget.String(), items[1].ExecutionTarget.String()}
	slices.Sort(models)
	if !slices.Equal(models, []string{"ollama/primary", "ollama/secondary"}) ||
		items[0].Agent != "reviewer" || items[1].Agent != "reviewer" ||
		items[0].WorksetBinding.WorksetID != items[1].WorksetBinding.WorksetID ||
		items[0].WorksetBinding.Inputs[0].ID != items[1].WorksetBinding.Inputs[0].ID {
		t.Fatalf("expected one review workset with one evidence artifact and two distinct targets, got %v", models)
	}
	close(collected)
	var collectorModels []string
	for model := range collected {
		collectorModels = append(collectorModels, model)
	}
	slices.Sort(collectorModels)
	if !slices.Equal(collectorModels, []string{"primary", "secondary"}) {
		t.Fatalf("collector targets = %v", collectorModels)
	}
	for _, item := range items {
		verified := c.todoItemByID(item.ID)
		if verified.Status != TaskDone || !isVerifySuccess(verified.VerifyResult) || verified.TypedResult == nil || verified.TypedResult.StructuredPayload == nil {
			t.Fatalf("%s did not produce a verified structured report: %s (%s)", item.ExecutionTarget, verified.Status, verified.Detail)
		}
	}
	if acceptance, err := c.runTeamAcceptance(ctx); err == nil || acceptance == nil || acceptance.Passed {
		t.Fatalf("delivered discovery reports alone satisfied blocking acceptance: %+v (%v)", acceptance, err)
	}
	if output, err := dispatch(ctx, "prepare-discovery"); err != nil {
		t.Fatalf("prepare discovery: %v %s", err, output)
	}
	if output, err := dispatch(ctx, "prepare-followup"); err != nil {
		t.Fatalf("prepare followup: %v %s", err, output)
	}
	if output, err := dispatch(ctx, "collect-finding-context"); err != nil {
		t.Fatalf("collect-finding-context: %v (%s)", err, output)
	}
	for _, stage := range []string{"collect-more-1", "collect-more-2", "finish-finding-review", "publish-pr-review", "verify-pr-publication"} {
		if output, err := dispatch(ctx, stage); err != nil {
			t.Fatalf("%s: %v (%s)", stage, err, output)
		}
	}
	assertPRPublicationCalls(t, logPath, tc.publish, "primary report", "secondary report")
	acceptance, err := c.runTeamAcceptance(ctx)
	if err != nil || acceptance == nil || !acceptance.Passed {
		t.Fatalf("dual review did not satisfy blocking acceptance: %+v (%v)", acceptance, err)
	}
	report, configured, err := c.renderedContractFinalReport(ctx)
	if err != nil || !configured {
		t.Fatalf("the workset report was not rendered: %v", err)
	}
	for _, label := range []string{"(ollama/primary)", "(ollama/secondary)", "primary report", "secondary report"} {
		if !strings.Contains(report, label) {
			t.Fatalf("the terminal workset report omitted %q: %s", label, report)
		}
	}
	// Replay on another branch, as after a fork or in a recovery child,
	// revalidates the stored value against the immutable sealed declaration
	// and rejects a value that differs from it.
	c.recoveryBranch = "forked-review"
	for _, item := range items {
		payload := c.todoItemByID(item.ID).TypedResult.StructuredPayload
		if err := c.validateAcceptedEvidenceInputs(ctx, item.ID, payload); err != nil {
			t.Fatalf("%s accepted result failed replay validation: %v", item.ExecutionTarget, err)
		}
		tampered := *payload
		tampered.Value = json.RawMessage(strings.Replace(string(payload.Value), `"report_status":"delivered"`, `"report_status":"unavailable"`, 1))
		if string(tampered.Value) == string(payload.Value) {
			t.Fatalf("%s stored payload does not carry the declared report_status: %s", item.ExecutionTarget, payload.Value)
		}
		if err := c.validateAcceptedEvidenceInputs(ctx, item.ID, &tampered); err == nil {
			t.Fatalf("%s replay accepted a report_status that differs from the declaration", item.ExecutionTarget)
		}
	}
	calls, err := os.ReadFile(logPath)
	if err != nil || strings.Count(string(calls), "/pulls/62/files") != 1 {
		t.Fatalf("expected one GitHub patch collection: %s (%v)", calls, err)
	}
}

// jsonStringContent is text as it appears inside an encoded JSON string.
func jsonStringContent(text string) string {
	encoded, _ := json.Marshal(text)
	return string(encoded[1 : len(encoded)-1])
}

func newPRReviewTestCoordinator(t *testing.T, checkout, providerURL string, maxSteps, coordinatorWindow int, vars map[string]string, configure ...func(*TeamSession)) (*Coordinator, context.Context, func()) {
	t.Helper()
	c := newPRReviewCoordinator(t, checkout, providerURL, maxSteps, coordinatorWindow, vars, configure...)
	ctx, endRun := startPRReviewTestRun(t, c)
	return c, ctx, endRun
}

func startPRReviewTestRun(t *testing.T, c *Coordinator) (context.Context, func()) {
	t.Helper()
	ctx, endRun := c.beginInvocationExecutionRun(t.Context())
	endRun = sync.OnceFunc(endRun)
	t.Cleanup(endRun)
	if err := c.AdmitExecutionPolicy(); err != nil {
		t.Fatal(err)
	}
	if err := c.resolveRunInputsForInvocation(ctx, "Review kjelly/hufu#62"); err != nil {
		t.Fatal(err)
	}
	if err := c.phaseWorkflow.Start(); err != nil {
		t.Fatal(err)
	}
	return ctx, endRun
}

func newPRReviewCoordinator(t *testing.T, checkout, providerURL string, maxSteps, coordinatorWindow int, vars map[string]string, configure ...func(*TeamSession)) *Coordinator {
	t.Helper()
	return newPRReviewCoordinatorForModels(t, checkout, providerURL, maxSteps, coordinatorWindow, vars, []string{"ollama/primary", "ollama/secondary"}, configure...)
}

func newPRReviewCoordinatorForModels(t *testing.T, checkout, providerURL string, maxSteps, coordinatorWindow int, vars map[string]string, models []string, configure ...func(*TeamSession)) *Coordinator {
	t.Helper()
	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	session, err := LoadTeam(filepath.Join(filepath.Dir(source), "..", "..", ".agent-teams", "hufu-pr"), vars, nil, DefaultProviderRegistry)
	if err != nil {
		t.Fatal(err)
	}
	session.Workspace = t.TempDir()
	if err := session.SetCompatibilityWorkspaceScope(checkout); err != nil {
		t.Fatal(err)
	}
	session.Config.WorkerModel = "ollama/primary"
	session.Config.CoordinatorModel = "ollama/primary"
	session.Config.Generation.ContextWindow = 131072
	session.Agents["coordinator"].Generation.ContextWindow = coordinatorWindow
	if maxSteps > 0 {
		session.Agents["reviewer"].MaxSteps = maxSteps
	}
	for _, apply := range configure {
		apply(session)
	}
	reviewModels, err := json.Marshal(models)
	if err != nil {
		t.Fatal(err)
	}
	assignments := []RunInputAssignment{
		{Name: "pr.target", RawValue: []byte(`{"action":"review","repository":"kjelly/hufu","number":62}`), Source: RunInputSourceCLI},
		{Name: "pr.review-models", RawValue: reviewModels, Source: RunInputSourceCLI},
	}
	// The explicit input admits the review models without model-list entries.
	c := newPRProviderCoordinator(t, session, providerURL, assignments...)
	c.SetRunInputInvocationDir(checkout)
	c.SetRunInputAssignments(assignments)
	c.SetSessionData(NewSession())
	return c
}

func newPRProviderCoordinator(t *testing.T, session *TeamSession, providerURL string, assignments ...RunInputAssignment) *Coordinator {
	t.Helper()
	if len(assignments) == 0 {
		assignments = []RunInputAssignment{
			{Name: "pr.review-models", RawValue: []byte(`["ollama/primary","ollama/secondary"]`), Source: RunInputSourceCLI},
		}
	}
	c, err := NewCoordinator(session, providerURL+"/v1", "", nil, nil, RoleModels{}, session.Config.MaxConcurrent, false, false, false, nil, nil, nil, false, "", true, false, nil, false, false, WithRunInputModelAssignments(assignments))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	c.providerBoundaryStart = func(context.Context, string) error { return nil }
	c.SetSemanticRunInputResolver(prLookupModel(func(_ context.Context, request SemanticRunInputRequest) (json.RawMessage, error) {
		if request.InputName == "pr.target-language" {
			return json.RawMessage(`"en"`), nil
		}
		return nil, fmt.Errorf("unexpected semantic request for %s", request.InputName)
	}))
	return c
}
