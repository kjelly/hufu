package team

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"charm.land/fantasy"
)

func TestHufuPRIntegratorSourceLocationReferencesPersistAndReplay(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture GitHub CLI uses a POSIX shell")
	}
	const (
		primaryModel    = "deepseek-v4.1-flash:cloud"
		secondaryModel  = "glm-5.3-flash:cloud"
		pathCitations   = "internal/auth/login.go:45 calls internal/auth/token_store.go:108 without a check.\ninternal/auth/login.go:45 and internal/auth/token.go:12 disagree.\ninternal/auth/user_test.go:45 covers internal/auth/token.go:12 only.\nLogin: internal/auth/token.go:12 never checks expiry\ndocs/adr/0004-contextual-credential-discovery.md:20 requires consistent discovery.\nconfig/secrets.yaml:12 infra/secrets.tf:20 api/token.proto:33 scripts/token_test.sh:12"
		goExcerpt       = "src/user.go:45;\ntoken_budget.go:108\nusername := config.User\ntoken_budget.go:108-129, next\n```go\nusername = config.User\ntoken_budget.go:108-129, next\n```"
		preservedReport = "See token_budget.go:108-129, next and (internal/team/token_budget.go:108) next for the budget check. 見（internal/team/token_budget.go:109-130）說明。\n" + pathCitations + "\n" + goExcerpt + "\nEnd of excerpt."
		preservedImpact = "Caller around (internal/team/token_budget.go:108) next and `token_budget.go:108-129` is outside the diff. username := config.User // token_budget.go:108-129, next. Login: internal/auth/token.go:12"
		syntheticSecret = "integratorLeakSecret99"
		mixedReport     = "See token_budget.go:108-129, next; api_token=" + syntheticSecret
		mixedImpact     = "Caller at token_budget.go:108-129, next with api_token=" + syntheticSecret
		// Issue #327: a comparison and a sentence after an identifier and a colon.
		expressionReport = "The u.TotalTokens == 0 comparison guards the budget.\n\tif s.finish == \"\" || s.tokens == 0 {\nThe run uses tokenStepAdmission: the next stage checks usage."
		expressionImpact = "The u.TotalTokens == 0 comparison could not be traced. The run uses tokenStepAdmission: the next stage checks usage."
		operandSecret    = "integratorOperandSecret77"
		operandReport    = "The u.TotalTokens == 0 comparison precedes token == \"" + operandSecret + "\"."
		operandImpact    = "The run uses tokenStepAdmission: the next stage reads api_token=" + operandSecret
		validAnalyzeJSON = `{"status":"completed_with_gaps","summary":"Reviewed evidence","structured_payload":{"context_status":"unlocatable","requests":[],"report":"No issues found.","findings":[],"limitations":[{"kind":"missing_context","impact":"Caller outside diff."}]}}`
	)

	type integratePayload struct {
		Report      string `json:"report"`
		Findings    []any  `json:"findings"`
		Limitations []struct {
			Kind   string `json:"kind"`
			Impact string `json:"impact"`
		} `json:"limitations"`
	}
	decodeIntegrate := func(t *testing.T, raw []byte) integratePayload {
		t.Helper()
		var p integratePayload
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatalf("decode integrate-pr payload: %v (%s)", err, raw)
		}
		return p
	}

	cases := []struct {
		name         string
		report       string
		impact       string
		wantRejected bool
		secret       string
	}{
		{
			name:   "valid source location references persist and replay",
			report: preservedReport,
			impact: preservedImpact,
		},
		{
			name:         "mixed source location and synthetic credential rejected without leaking",
			report:       mixedReport,
			impact:       mixedImpact,
			wantRejected: true,
			secret:       syntheticSecret,
		},
		{
			name:   "valid comparison and identifier prose persist and replay",
			report: expressionReport,
			impact: expressionImpact,
		},
		{
			name:         "mixed comparison and synthetic credential rejected without leaking",
			report:       operandReport,
			impact:       operandImpact,
			wantRejected: true,
			secret:       operandSecret,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			preservedReport, preservedImpact := tc.report, tc.impact
			checkout, logPath := fakePRLookupCheckout(t, nil)
			pagesPath := filepath.Join(t.TempDir(), "files.json")
			if err := os.WriteFile(pagesPath, []byte(`[[{"filename":"source.go","status":"modified","additions":1,"patch":"@@ -1,1 +1,1 @@\n-old\n+new"}]]`), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PR_LOOKUP_STATE", "OPEN")
			t.Setenv("PR_LOOKUP_CHANGED_FILES", "1")
			t.Setenv("PR_LOOKUP_FILE_PAGES", pagesPath)

			submission, err := json.Marshal(map[string]any{
				"status":  "completed_with_gaps",
				"summary": "Integrated review",
				"structured_payload": map[string]any{
					"requests":    []any{},
					"report":      tc.report,
					"findings":    []any{},
					"limitations": []map[string]string{{"kind": "missing_context", "impact": tc.impact}},
				},
			})
			if err != nil {
				t.Fatal(err)
			}

			var coordinator atomic.Pointer[Coordinator]
			var turnsMu sync.Mutex
			analyzeTurns := map[string]int{}
			var integrateTurns atomic.Int32
			var rejectionSeen atomic.Value
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/chat/completions" {
					_, _ = fmt.Fprint(w, `{"parameters":"num_ctx 131072","capabilities":["completion","tools"]}`)
					return
				}
				var request struct {
					Model    string          `json:"model"`
					Messages json.RawMessage `json:"messages"`
				}
				body, readErr := io.ReadAll(r.Body)
				if readErr != nil {
					t.Error(readErr)
					return
				}
				if err := json.Unmarshal(body, &request); err != nil {
					t.Error(err)
					http.Error(w, "invalid request", http.StatusBadRequest)
					return
				}
				msgs := string(request.Messages)
				for _, item := range coordinator.Load().taskTracker.TodoList().Items() {
					if item.ContractID == "integrate-pr" && item.Status == TaskInProgress && item.WorksetBinding != nil && len(item.WorksetBinding.RequiredReads) > 0 &&
						strings.Contains(msgs, item.WorksetBinding.RequiredReads[0].ArtifactID) {
						turn := int(integrateTurns.Add(1))
						if turn <= len(item.WorksetBinding.RequiredReads) {
							req := item.WorksetBinding.RequiredReads[turn-1]
							args := fmt.Sprintf(`{"artifact_ref":%q,"byte_offset":0,"byte_limit":16384}`, req.ArtifactID)
							writePRCoordinatorTool(t, w, request.Model, "view_artifact", args, int64(turn))
							return
						}
						if turn == len(item.WorksetBinding.RequiredReads)+1 {
							writePRCoordinatorTool(t, w, request.Model, submitResultToolName, string(submission), int64(turn))
							return
						}
						rejectionSeen.Store(msgs)
						writeNativeRepairStream(t, w, map[string]any{"role": "assistant", "content": "submission rejected"}, "stop", request.Model)
						return
					}
				}
				turnsMu.Lock()
				analyzeTurns[request.Model]++
				turn := analyzeTurns[request.Model]
				turnsMu.Unlock()
				if turn == 1 {
					targetSelector := "ollama/" + request.Model
					for _, item := range coordinator.Load().taskTracker.TodoList().Items() {
						if item.ContractID == "analyze-pr" && item.WorksetBinding != nil && len(item.WorksetBinding.Inputs) > 0 &&
							item.WorksetBinding.Bindings["review_model"] == targetSelector {
							args := fmt.Sprintf(`{"artifact_ref":%q,"byte_offset":0,"byte_limit":16384}`, item.WorksetBinding.Inputs[0].ID)
							writePRCoordinatorTool(t, w, request.Model, "view_artifact", args, int64(turn))
							return
						}
					}
					t.Errorf("missing analyze-pr workset item for %s", request.Model)
					return
				}
				writePRCoordinatorTool(t, w, request.Model, submitResultToolName, validAnalyzeJSON, int64(turn))
			}))
			t.Cleanup(server.Close)

			selectors := []string{"ollama/" + primaryModel, "ollama/" + secondaryModel}
			c := newPRReviewCoordinatorForModels(t, checkout, server.URL, 0, 0, nil, selectors)
			c.SetRunInputAssignments([]RunInputAssignment{
				{Name: "pr.target", RawValue: []byte(`{"action":"review","repository":"kjelly/hufu","number":62}`), Source: RunInputSourceCLI},
				{Name: "pr.review-models", RawValue: []byte(fmt.Sprintf(`[%q,%q]`, selectors[0], selectors[1])), Source: RunInputSourceCLI},
				{Name: "pr.publish-review", RawValue: []byte("false"), Source: RunInputSourceCLI},
			})
			c.SetSemanticRunInputResolver(prLookupModel(func(_ context.Context, request SemanticRunInputRequest) (json.RawMessage, error) {
				if request.InputName == "pr.target-language" {
					return json.RawMessage(`"en"`), nil
				}
				return json.RawMessage(`{"action":"review","repository":"kjelly/hufu","number":62}`), nil
			}))
			coordinator.Store(c)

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

			for _, step := range []struct {
				agent    string
				contract string
			}{
				{"reviewer", "fetch-pr"},
				{"reviewer", "analyze-pr"},
				{"reviewer", "prepare-discovery"},
			} {
				if output, err := c.ExecuteTasks(ctx, []TaskDef{{Agent: step.agent, ContractID: step.contract, Goal: step.contract}}); err != nil {
					t.Fatalf("%s: %v (%s)", step.contract, err, output)
				}
			}

			integrateOut, integrateErr := c.ExecuteTasks(ctx, []TaskDef{{Agent: "integrator", ContractID: "integrate-pr", Goal: "integrate-pr"}})
			var liveItem *TodoItem
			for _, item := range c.taskTracker.TodoList().Items() {
				if item.ContractID == "integrate-pr" {
					liveItem = item
				}
			}
			if liveItem == nil {
				t.Fatalf("missing integrate-pr task: err=%v out=%s", integrateErr, integrateOut)
			}

			if tc.wantRejected {
				if integrateErr == nil || liveItem.Status == TaskDone || (liveItem.TypedResult != nil && liveItem.TypedResult.StructuredPayload != nil) {
					t.Fatalf("expected integrate-pr rejection, got err=%v status=%s out=%s", integrateErr, liveItem.Status, integrateOut)
				}
				combinedDiag := strings.Join([]string{
					fmt.Sprint(integrateErr),
					integrateOut,
					liveItem.Detail,
					fmt.Sprint(rejectionSeen.Load()),
				}, "\n")
				for _, want := range []string{structuredPayloadInvalidCode, "/limitations/0/impact", "/report"} {
					if !strings.Contains(combinedDiag, want) {
						t.Errorf("rejection diagnostic missing %q:\n%s", want, combinedDiag)
					}
				}
				if strings.Contains(combinedDiag, tc.secret) {
					t.Fatalf("rejection diagnostic leaked synthetic credential %q:\n%s", tc.secret, combinedDiag)
				}
				return
			}

			if integrateErr != nil {
				t.Fatalf("integrate-pr failed: %v (%s)", integrateErr, integrateOut)
			}
			if liveItem.Status != TaskDone || liveItem.TypedResult == nil || liveItem.TypedResult.StructuredPayload == nil || liveItem.ExecutionReceipt == nil {
				t.Fatalf("integrate-pr did not complete with typed result and receipt: status=%s", liveItem.Status)
			}
			livePayload := decodeIntegrate(t, liveItem.TypedResult.StructuredPayload.Value)
			if livePayload.Report != preservedReport {
				t.Errorf("live report = %q, want %q", livePayload.Report, preservedReport)
			}
			if len(livePayload.Limitations) != 1 || livePayload.Limitations[0].Impact != preservedImpact {
				t.Errorf("live limitations = %+v, want impact %q", livePayload.Limitations, preservedImpact)
			}
			liveHash := sha256HexBytes(liveItem.TypedResult.StructuredPayload.Value)
			if liveItem.TypedResult.StructuredPayload.SHA256 != liveHash || liveItem.ExecutionReceipt.ResultPayloadSHA256 != liveHash {
				t.Fatalf("hash mismatch: computed=%s payload=%s receipt=%s", liveHash, liveItem.TypedResult.StructuredPayload.SHA256, liveItem.ExecutionReceipt.ResultPayloadSHA256)
			}

			events, err := c.EventJournal().ReadEvents(ctx)
			if err != nil {
				t.Fatal(err)
			}
			replayedItems, err := ReplayTodoList(events)
			if err != nil {
				t.Fatal(err)
			}
			var replayed *TodoItem
			for _, item := range replayedItems {
				if item.ID == liveItem.ID {
					replayed = item
				}
			}
			if replayed == nil || replayed.Status != TaskDone || replayed.TypedResult == nil || replayed.TypedResult.StructuredPayload == nil || replayed.ExecutionReceipt == nil {
				t.Fatalf("replayed integrate-pr missing accepted result/receipt: %+v", replayed)
			}
			replayedPayload := decodeIntegrate(t, replayed.TypedResult.StructuredPayload.Value)
			if replayedPayload.Report != preservedReport {
				t.Errorf("replayed report = %q, want %q", replayedPayload.Report, preservedReport)
			}
			if len(replayedPayload.Limitations) != 1 || replayedPayload.Limitations[0].Impact != preservedImpact {
				t.Errorf("replayed limitations = %+v, want impact %q", replayedPayload.Limitations, preservedImpact)
			}
			if sha256HexBytes(replayed.TypedResult.StructuredPayload.Value) != liveHash || replayed.TypedResult.StructuredPayload.SHA256 != liveHash || replayed.ExecutionReceipt.ResultPayloadSHA256 != liveHash {
				t.Fatalf("replayed hash mismatch: live=%s payload=%s receipt=%s", liveHash, replayed.TypedResult.StructuredPayload.SHA256, replayed.ExecutionReceipt.ResultPayloadSHA256)
			}

			for _, step := range []struct {
				agent    string
				contract string
			}{
				{"reviewer", "prepare-followup"},
				{"reviewer", "collect-finding-context"},
				{"reviewer", "collect-more-1"},
				{"reviewer", "collect-more-2"},
				{"reviewer", "finish-finding-review"},
				{"reviewer", "publish-pr-review"},
				{"reviewer", "verify-pr-publication"},
			} {
				if output, err := c.ExecuteTasks(ctx, []TaskDef{{Agent: step.agent, ContractID: step.contract, Goal: step.contract}}); err != nil {
					t.Fatalf("%s: %v (%s)", step.contract, err, output)
				}
			}
			finish, err := (&finishTool{coordinator: c}).Run(ctx, fantasy.ToolCall{Input: `{"response":"Review complete."}`})
			if err != nil || finish.IsError {
				t.Fatalf("finish: %v (%s)", err, finish.Content)
			}
			runResult := c.LastRunResult()
			if runResult == nil || runResult.Outcome != RunOutcomeCompleted || !runResult.GoalSatisfied {
				t.Fatalf("final run result not accepted: %+v", runResult)
			}
			indentedReport := "    " + strings.ReplaceAll(preservedReport, "\n", "\n    ")
			escapedImpact := strings.NewReplacer(`_`, `\_`, "`", "\\`").Replace(preservedImpact)
			for _, want := range []string{indentedReport, escapedImpact} {
				if !strings.Contains(runResult.Response, want) {
					t.Errorf("final report missing %q:\n%s", want, runResult.Response)
				}
			}
			if writes := prPublicationWrites(t, logPath); len(writes) != 0 {
				t.Fatalf("publication disabled, but GitHub writes occurred: %v", writes)
			}
		})
	}
}

// Each unsafe shape only has to fail the contract check, which needs no
// workflow run. The end-to-end test above covers how a rejection is handled.
func TestHufuPRIntegrationContractRejectsCredentialsBesideSourceReferences(t *testing.T) {
	t.Parallel()
	path := filepath.Join("..", "..", ".agent-teams", "hufu-pr", "schemas", "integration-v1.json")
	document, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	compiled, err := compileResultContractDocument("schemas/integration-v1.json", document)
	if err != nil {
		t.Fatal(err)
	}
	ref := compiled.ref(true)

	const citation = "See token_budget.go:108-129, next."
	cases := []struct {
		name, unsafe, secret string
	}{
		{"paired go properties", "username.go:app\npassword.go:75395128!", "75395128"},
		{"paired php properties", "username.php:app\npassword.php:2026;SummerDemo!", "SummerDemo"},
		{"environment-qualified properties", "username.prod.go:app\npassword.prod.go:75395128!", "75395128"},
		{"fenced compound properties", "```properties\nusername_prod.php:app\npassword_prod.php:2026;SummerDemo!\n```", "SummerDemo"},
		{"fullwidth separator", "username_prod.php:app\npassword_prod.php:2026；SummerDemo!", "SummerDemo"},
		{"mixed scripts", "token_loader.go:2026。夏日Demo!", "夏日Demo"},
		{"password line range", "password_prod.php:4839-7251", "4839-7251"},
		{"dotted key range", "auth.token:4839-7251", "4839-7251"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload, err := json.Marshal(map[string]any{
				"requests":    []any{},
				"report":      citation + "\n" + tc.unsafe,
				"findings":    []any{},
				"limitations": []map[string]string{{"kind": "missing_context", "impact": tc.unsafe}},
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = validateStructuredResultPayload(compiled, ref, payload)
			if err == nil {
				t.Fatalf("accepted %q", tc.unsafe)
			}
			message := err.Error()
			for _, want := range []string{structuredPayloadInvalidCode, "/report", "/limitations/0/impact"} {
				if !strings.Contains(message, want) {
					t.Errorf("error %q lacks %q", message, want)
				}
			}
			if strings.Contains(message, tc.secret) {
				t.Fatalf("error leaks %q: %q", tc.secret, message)
			}
		})
	}
}
