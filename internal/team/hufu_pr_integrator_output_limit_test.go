package team

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kjelly/hufu/internal/tools"
)

const prBudgetModel = "deepseek-v4.1-flash:cloud"

// integrationTurn is what one integrator request asks of the provider.
type integrationTurn struct {
	Model           string `json:"model"`
	MaxTokens       int    `json:"max_tokens"`
	ReasoningEffort string `json:"reasoning_effort"`
	ToolChoice      any    `json:"tool_choice"`
	Messages        []struct {
		Role    string `json:"role"`
		Content any    `json:"content"`
	} `json:"messages"`
	Tools []struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	} `json:"tools"`
}

func (r integrationTurn) toolNames() []string {
	var names []string
	for _, tool := range r.Tools {
		names = append(names, tool.Function.Name)
	}
	return names
}

// text joins the string contents of the messages sent with role.
func (r integrationTurn) text(role string) string {
	var all strings.Builder
	for _, message := range r.Messages {
		if content, ok := message.Content.(string); ok && message.Role == role {
			all.WriteString(content + "\n")
		}
	}
	return all.String()
}

// budgetedIntegration reviews two evidence parts with one candidate each. The
// reviewer and verifier are scripted. The integrator runs through the provider
// boundary against a model that spends its whole output budget on reasoning
// unless reasoning is disabled, and on the first `exhausted` turns regardless.
type budgetedIntegration struct {
	condenseWorkflow
	malformed   bool
	exhausted   int
	reads       int
	submissions []integrationTurn
	verified    []string
}

func startBudgetedIntegration(t *testing.T, exhausted int) *budgetedIntegration {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fixture GitHub CLI uses a POSIX shell")
	}
	b := &budgetedIntegration{exhausted: exhausted}
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			_, _ = fmt.Fprint(rw, `{"parameters":"num_ctx 131072","capabilities":["completion","tools"]}`)
			return
		}
		var request integrationTurn
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			http.Error(rw, "invalid request", http.StatusBadRequest)
			return
		}
		b.serveIntegration(t, rw, request)
	}))
	t.Cleanup(server.Close)
	checkout, logPath := fakePRLookupCheckout(t, nil)
	setTwoPartPullRequest(t)
	b.serverURL, b.logPath = server.URL, logPath
	b.analyze = func(item *TodoItem, payload map[string]any) string {
		part, _, _ := strings.Cut(item.WorksetBinding.Bindings["evidence_part"], " ")
		payload["findings"] = []map[string]any{{"path": "source-" + part + ".go", "line": 5, "side": "new", "severity": "warning",
			"summary": "Part " + part + " defect", "detail": "Part " + part + " loses the error.", "evidence": []string{item.WorksetBinding.Inputs[0].ID}}}
		return TaskResultStatusSuccess
	}
	b.c = newPRReviewCoordinatorForModels(t, checkout, server.URL, 0, 0, nil, []string{}, func(session *TeamSession) {
		session.Config.WorkerModel = "ollama/" + prBudgetModel
	})
	b.ctx, _ = startPRReviewTestRun(t, b.c)
	return b
}

// setTwoPartPullRequest serves two added files that need one evidence part each.
func setTwoPartPullRequest(t *testing.T) {
	t.Helper()
	line := "+// review code review code review code review code review code review code review code review code \n"
	var files []map[string]any
	for part := 1; part <= 2; part++ {
		files = append(files, map[string]any{"filename": fmt.Sprintf("source-%d.go", part), "status": "added", "additions": 180,
			"patch": "@@ -0,0 +1,180 @@\n" + strings.TrimSuffix(strings.Repeat(line, 180), "\n")})
	}
	raw, err := json.Marshal([]any{files})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "files.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PR_LOOKUP_FILE_PAGES", path)
	t.Setenv("PR_LOOKUP_CHANGED_FILES", "2")
}

func (b *budgetedIntegration) serveIntegration(t *testing.T, rw http.ResponseWriter, request integrationTurn) {
	t.Helper()
	item := b.item("integrate-pr")
	if item == nil || request.Model != prBudgetModel {
		t.Errorf("unexpected provider request for model %q", request.Model)
		http.Error(rw, "unexpected request", http.StatusBadRequest)
		return
	}
	type window struct {
		id     string
		offset int64
	}
	var windows []window
	for _, input := range item.WorksetBinding.Inputs {
		for offset := int64(0); offset < input.Bytes; offset += tools.DefaultArtifactMaxReadBytes {
			windows = append(windows, window{input.ID, offset})
		}
	}
	if b.reads == 0 && !strings.Contains(request.text("system"), "Omit `byte_limit`") {
		t.Error("integrator did not request runtime-sized pages")
	}
	if b.reads < len(windows) {
		next := windows[b.reads]
		b.reads++
		writePRCoordinatorTool(t, rw, request.Model, "view_artifact", fmt.Sprintf(`{"artifact_ref":%q,"byte_offset":%d}`, next.id, next.offset), int64(b.reads))
		return
	}
	b.submissions = append(b.submissions, request)
	if request.ReasoningEffort != "none" || len(b.submissions) <= b.exhausted {
		writeNativeRepairStream(t, rw, map[string]any{"role": "assistant", "reasoning": "Comparing both parts again."}, "length", request.Model)
		return
	}
	if b.malformed {
		writePRCoordinatorTool(t, rw, request.Model, submitResultToolName, `{"status":"success","summary":"Compared parts","structured_payload":"{\"report\":\"unfinished"}`, 100)
		return
	}
	payload, err := json.Marshal(map[string]any{"status": TaskResultStatusCompletedWithGaps, "summary": "Compared both parts.",
		"structured_payload": map[string]any{
			"report": "The caller in source-1.go handles the error that part 1 reports.", "findings": []any{}, "requests": []any{},
			"limitations": []any{map[string]any{"kind": "missing_context", "impact": "The callers of source-2.go were not read."}},
			"counter_evidence": []any{map[string]any{"candidate": b.candidates()[0], "summary": "The caller handles the error.",
				"locations": []any{map[string]any{"path": "source-1.go", "side": "new", "line": 5}},
				"evidence":  []any{item.WorksetBinding.Inputs[0].ID}}},
		}})
	if err != nil {
		t.Error(err)
		return
	}
	writePRCoordinatorTool(t, rw, request.Model, submitResultToolName, string(payload), 100)
}

// candidates lists the reviewer findings in part order.
func (b *budgetedIntegration) candidates() []string {
	var ids []string
	for _, item := range b.c.taskTracker.TodoList().Items() {
		if item.ContractID == "analyze-pr" {
			ids = append(ids, item.ID+"/0")
		}
	}
	return ids
}

// integrate runs the workflow up to the integration and returns its error.
func (b *budgetedIntegration) integrate(t *testing.T) error {
	t.Helper()
	b.c.workerAgentOverride = b.worker()
	for _, step := range []string{"fetch-pr", "analyze-pr", "prepare-discovery"} {
		if err := b.dispatch(step); err != nil {
			t.Fatal(err)
		}
	}
	b.c.workerAgentOverride = nil
	return b.dispatch("integrate-pr")
}

func TestHufuPRIntegratorOutputBudget(t *testing.T) {
	for _, tc := range []struct {
		name            string
		exhausted       int
		wantSubmissions int
		wantRepairs     int
		wantBlocked     bool
	}{
		{"submission fits after the reads", 0, 1, 0, false},
		{"one exhausted turn is repaired without new reads", 1, 2, 1, false},
		{"repeated exhaustion stops without a result", 100, 2, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := startBudgetedIntegration(t, tc.exhausted)
			err := b.integrate(t)
			item := b.item("integrate-pr")
			if parts := b.parts.Load(); parts != 2 || len(b.candidates()) != 2 || len(item.WorksetBinding.Inputs) < 2 {
				t.Fatalf("fixture has %d review turns, %d candidates and %d evidence fragments", parts, len(b.candidates()), len(item.WorksetBinding.Inputs))
			}
			if len(b.submissions) != tc.wantSubmissions || len(protocolRepairHistory(item.ExecutionReceipt)) != tc.wantRepairs {
				t.Fatalf("submission turns = %d with %d repairs, want %d with %d (%v)", len(b.submissions), len(protocolRepairHistory(item.ExecutionReceipt)), tc.wantSubmissions, tc.wantRepairs, err)
			}
			b.assertSubmissionTurns(t)
			calls := githubCalls(t, b.logPath)
			if tc.wantBlocked {
				result := b.c.GetTaskResult(item.ID)
				if err == nil || item.Status != TaskBlocked || result != nil && (taskResultStatusIsSuccessful(result.Status) || result.StructuredPayload != nil) {
					t.Fatalf("exhausted integration = %s, result %+v, error %v", item.Status, result, err)
				}
				b.assertNoDownstream(t)
				return
			}
			if err != nil || item.Status != TaskDone {
				t.Fatalf("integration = %s: %v", item.Status, err)
			}
			b.assertAcceptedJudgments(t, item)
			// The direct submission also drives verification and the report.
			if tc.wantRepairs == 0 {
				b.assertReachesReport(t)
			}
			if b.parts.Load() != 2 || !strings.HasPrefix(githubCalls(t, b.logPath), calls) {
				t.Error("completed review work was repeated")
			}
			assertPRPublicationCalls(t, b.logPath, false)
		})
	}
}

// assertSubmissionTurns checks the prompt, tool scope and output budget of
// every turn that follows the last required read.
func (b *budgetedIntegration) assertSubmissionTurns(t *testing.T) {
	t.Helper()
	for i, turn := range b.submissions {
		if turn.MaxTokens != 16384 || turn.ReasoningEffort != "none" {
			t.Errorf("turn %d: max_tokens=%d reasoning_effort=%q", i, turn.MaxTokens, turn.ReasoningEffort)
		}
		if names := turn.toolNames(); !slices.Equal(names, []string{submitResultToolName}) {
			t.Errorf("turn %d offered %v after the last read", i, names)
		}
		guidance := strings.Join(strings.Fields(turn.text("system")), " ")
		if want := "After the last read, make `submit_result` your next action."; !strings.Contains(guidance, want) {
			t.Errorf("turn %d omitted %q", i, want)
		}
	}
	evidence := b.submissions[0].text("tool")
	for _, id := range b.candidates() {
		if !strings.Contains(evidence, fmt.Sprintf(`"id":%q`, id)) {
			t.Errorf("the integrator did not receive candidate %s", id)
		}
	}
}

// assertAcceptedJudgments checks that the accepted result kept the rebuttal and
// the limitation that the model submitted.
func (b *budgetedIntegration) assertAcceptedJudgments(t *testing.T, item *TodoItem) {
	t.Helper()
	result := b.c.GetTaskResult(item.ID)
	if result == nil || result.Status != TaskResultStatusCompletedWithGaps || result.StructuredPayload == nil {
		t.Fatalf("accepted integration = %+v", result)
	}
	var payload struct {
		CounterEvidence []prCounterEvidence `json:"counter_evidence"`
		Limitations     []struct {
			Impact string `json:"impact"`
		} `json:"limitations"`
	}
	if err := json.Unmarshal(result.StructuredPayload.Value, &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.CounterEvidence) != 1 || payload.CounterEvidence[0].Candidate != b.candidates()[0] ||
		len(payload.Limitations) != 1 || payload.Limitations[0].Impact != "The callers of source-2.go were not read." {
		t.Errorf("accepted judgments = %+v", payload)
	}
}

// assertReachesReport verifies both candidates separately and reads back the
// accepted report.
func (b *budgetedIntegration) assertReachesReport(t *testing.T) {
	t.Helper()
	var countered atomic.Int32
	b.verify = func(ctx context.Context, item *TodoItem) (map[string]any, error) {
		var decisions []map[string]any
		for _, ref := range item.WorksetBinding.Inputs {
			reader, err := b.c.openArtifactRef(ctx, ref.ID)
			if err != nil {
				return nil, err
			}
			var finding struct {
				Candidate struct {
					ID string `json:"id"`
				} `json:"candidate"`
				CounterEvidence []any `json:"counter_evidence"`
			}
			err = json.NewDecoder(reader).Decode(&finding)
			_ = reader.Close()
			if err != nil {
				return nil, err
			}
			countered.Add(int32(len(finding.CounterEvidence)))
			b.verified = append(b.verified, finding.Candidate.ID)
			decisions = append(decisions, map[string]any{"id": finding.Candidate.ID, "disposition": "inconclusive", "reason": "Checked " + finding.Candidate.ID, "evidence": []string{ref.ID}})
		}
		return map[string]any{"decisions": decisions}, nil
	}
	b.c.workerAgentOverride = b.worker()
	b.finish(t)
	slices.Sort(b.verified)
	want := slices.Sorted(slices.Values(b.candidates()))
	if !slices.Equal(b.verified, want) || countered.Load() != 1 {
		t.Errorf("verified candidates = %v with %d counter evidence, want %v with one", b.verified, countered.Load(), want)
	}
	detail := savedReviewDetailSection(t, b.c.session.Workspace, b.c.executionRunID)
	for _, text := range []string{"Part 1 defect", "Part 2 defect", "The callers of source-2.go were not read."} {
		if !strings.Contains(detail, text) {
			t.Errorf("saved report omitted %q:\n%s", text, detail)
		}
	}
}

// TestHufuPRReasoningEffort keeps every review worker on one policy: a model
// without a bounded effort can reason until the output limit.
func TestHufuPRReasoningEffort(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, disable, model, want string }{
		{"model that exhausts its budget at low effort", "", prBudgetModel, "none"},
		{"other model", "", "glm-5.3-flash:cloud", "low"},
		{"thinking disabled for every model", "true", "glm-5.3-flash:cloud", "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var vars map[string]string
			if tc.disable != "" {
				vars = map[string]string{"PR_REVIEW_DISABLE_THINKING": tc.disable}
			}
			session, err := LoadTeam(hufuPRTeamDir(t), vars, nil, DefaultProviderRegistry)
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"finding-verifier", "integrator", "reviewer"} {
				if got := session.Agents[name].ReasoningEffortForModel("ollama", tc.model, session.Config.Generation.ReasoningEffort); got != tc.want {
					t.Errorf("%s effort = %q, want %q", name, got, tc.want)
				}
			}
		})
	}
}

func TestHufuPRIntegratorStopsOnTruncatedObjectText(t *testing.T) {
	b := startBudgetedIntegration(t, 0)
	b.malformed = true
	err := b.integrate(t)
	item := b.item("integrate-pr")
	if err == nil || !strings.Contains(err.Error(), "candidate_requires_review") || item.Status != TaskBlocked || len(b.submissions) != 1 || item.ResultCandidate == nil || len(b.acceptedParts(t)) != 2 {
		t.Fatalf("status=%s submissions=%d error=%v", item.Status, len(b.submissions), err)
	}
	parts := b.acceptedParts(t)
	b.restart(t, RunInputAssignment{Name: "pr.review-models", RawValue: []byte(`[]`), Source: RunInputSourceCLI})
	if !maps.Equal(b.acceptedParts(t), parts) || b.item("integrate-pr").ResultCandidate.SHA256 != item.ResultCandidate.SHA256 {
		t.Fatal("restart changed evidence")
	}
	b.assertNoDownstream(t)
}
