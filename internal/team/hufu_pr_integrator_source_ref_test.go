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
		primaryModel     = "deepseek-v4.1-flash:cloud"
		secondaryModel   = "glm-5.3-flash:cloud"
		goExcerpt        = "src/user.go:45;\ntoken_budget.go:108\nusername := config.User\ntoken_budget.go:108-129, next\n```go\nusername = config.User\ntoken_budget.go:108-129, next\n```"
		preservedReport  = "See token_budget.go:108-129, next and (internal/team/token_budget.go:108) next for the budget check. 見（internal/team/token_budget.go:109-130）說明。\n" + goExcerpt + "\nEnd of excerpt."
		preservedImpact  = "Caller around (internal/team/token_budget.go:108) next and `token_budget.go:108-129` is outside the diff. username := config.User // token_budget.go:108-129, next"
		syntheticSecret  = "integratorLeakSecret99"
		mixedReport      = "See token_budget.go:108-129, next; api_token=" + syntheticSecret
		mixedImpact      = "Caller at token_budget.go:108-129, next with api_token=" + syntheticSecret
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
			name:   "path-qualified account file citations persist and replay",
			report: "internal/auth/login.go:45 calls internal/auth/token_store.go:108 without a check.\ninternal/auth/login.go:45 and internal/auth/token.go:12 disagree.",
			impact: "internal/auth/user_test.go:45 covers internal/auth/token.go:12 only. Login: internal/auth/token.go:12 never checks expiry",
		},
		{
			name:         "mixed source location and synthetic credential rejected without leaking",
			report:       mixedReport,
			impact:       mixedImpact,
			wantRejected: true,
			secret:       syntheticSecret,
		},
		{
			name:         "paired properties named like source files rejected without leaking",
			report:       preservedReport + "\nusername.go:app\npassword.go:75395128!",
			impact:       preservedImpact + "\nusername.php:app\npassword.php:2026;SummerDemo!",
			wantRejected: true,
			secret:       "SummerDemo",
		},
		{
			name:         "environment-qualified paired properties rejected without leaking",
			report:       preservedReport + "\nusername.prod.go:app\npassword.prod.go:75395128!",
			impact:       preservedImpact + "\nusername.prod.php:app\npassword.prod.php:2026;SummerDemo!",
			wantRejected: true,
			secret:       "SummerDemo",
		},
		{
			name:         "fenced compound properties rejected without leaking",
			report:       preservedReport + "\n```properties\nusername_prod.php:app\npassword_prod.php:2026;SummerDemo!\n```",
			impact:       preservedImpact + "\nusername_prod.php:app\npassword_prod.php:2026;SummerDemo!",
			wantRejected: true,
			secret:       "SummerDemo",
		},
		{
			name:         "fullwidth separator in paired credentials rejected without leaking",
			report:       "```properties\nusername_prod.php:app\npassword_prod.php:2026；SummerDemo!\n```",
			impact:       preservedImpact + "\nusername_prod.php:app\npassword_prod.php:2026；SummerDemo!",
			wantRejected: true,
			secret:       "SummerDemo",
		},
		{
			name:         "mixed scripts beside citations rejected without leaking",
			report:       preservedReport + " token_loader.go:2026。夏日Demo!",
			impact:       preservedImpact + " token_loader.go:2026;夏日Demo!",
			wantRejected: true,
			secret:       "夏日Demo",
		},
		{
			name:         "paired numeric ranges override source syntax",
			report:       preservedReport + "\nusername_prod.php:app\npassword_prod.php:4839-7251",
			impact:       "username.go:app\ntoken_loader.go:4839-7251",
			wantRejected: true,
			secret:       "4839-7251",
		},
		{
			name:         "numeric account prefix followed by text keeps settings context",
			report:       "username.go:45 demo\ntoken_loader.go:5831-7264",
			impact:       "token_loader.go:5831-7264\nusername.go:45)demo",
			wantRejected: true,
			secret:       "5831-7264",
		},
		{
			name:         "unframed numeric account pairs fail closed",
			report:       "username.go:45 token_loader.go:6451-7582",
			impact:       "token_loader.go:6451-7582\nusername.go:45",
			wantRejected: true,
			secret:       "6451-7582",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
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
			if livePayload.Report != tc.report {
				t.Errorf("live report = %q, want %q", livePayload.Report, tc.report)
			}
			if len(livePayload.Limitations) != 1 || livePayload.Limitations[0].Impact != tc.impact {
				t.Errorf("live limitations = %+v, want impact %q", livePayload.Limitations, tc.impact)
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
			if replayedPayload.Report != tc.report {
				t.Errorf("replayed report = %q, want %q", replayedPayload.Report, tc.report)
			}
			if len(replayedPayload.Limitations) != 1 || replayedPayload.Limitations[0].Impact != tc.impact {
				t.Errorf("replayed limitations = %+v, want impact %q", replayedPayload.Limitations, tc.impact)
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
			indentedReport := "    " + strings.ReplaceAll(tc.report, "\n", "\n    ")
			escapedImpact := strings.NewReplacer(`_`, `\_`, "`", "\\`").Replace(tc.impact)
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
