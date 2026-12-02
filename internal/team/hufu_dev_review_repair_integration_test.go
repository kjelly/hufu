package team

import (
	"context"
	jsonv1 "encoding/json"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/tools"
)

func TestHufuDevReviewRepairUsesFrozenFeedbackAndVerifiedCheckout(t *testing.T) {
	const canary = "literal #private.txt @another-team"
	const verify = "git --no-pager -c core.fsmonitor=false diff --no-ext-diff --no-textconv --check HEAD --"
	for _, tc := range []struct {
		name          string
		dispositions  string
		afterVerifier bool
		wantError     string
	}{
		{"verified", `[{"id":"T1","status":"fixed","reason":"verified fixture adjustment"}]`, false, ""},
		{"missing assessment corrected", `[{"id":"T1","status":"fixed","reason":"verified after result correction"}]`, false, ""},
		{"addition omitted by writer", `[{"id":"T1","status":"fixed","reason":"verified the canonical addition"}]`, false, ""},
		{"invalid addition", `[{"id":"T1","status":"fixed","reason":"would fail the added-file check"}]`, false, "candidate addition"},
		{"normalized tracked bytes", `[{"id":"T1","status":"unresolved","reason":"raw carriage return breaks the shebang"}]`, false, "unresolved input disposition"},
		{"binary-classified tracked text", `[{"id":"T1","status":"fixed","reason":"compared original and candidate text"}]`, false, ""},
		{"switched branch before write", `[{"id":"T1","status":"fixed","reason":"requires original HEAD"}]`, false, "no longer matches input head"},
		{"unresolved assessment", `[{"id":"T1","status":"unresolved","reason":"cannot verify"}]`, false, "unresolved input disposition"},
		{"changed checkout", `[{"id":"T1","status":"fixed","reason":"verified fixture adjustment"}]`, true, "changed after independent"},
		{"changed before verifier", `[{"id":"T1","status":"fixed","reason":"verified fixture adjustment"}]`, false, "changed after the recorded"},
		{"changed before resumed verifier", `[{"id":"T1","status":"fixed","reason":"verified fixture adjustment"}]`, false, "changed after the recorded"},
		{"result-only recovery", `[{"id":"T1","status":"fixed","reason":"verified fixture adjustment"}]`, false, ""},
		{"result-only recovery with drift", `[{"id":"T1","status":"fixed","reason":"verified fixture adjustment"}]`, false, "changed after the recorded"},
		{"result-only recovery without evidence", `[{"id":"T1","status":"fixed","reason":"verified fixture adjustment"}]`, false, "original candidate evidence"},
		{"unchanged writer", `[{"id":"T1","status":"fixed","reason":"reported without repair"}]`, false, "requires a writer checkout change"},
		{"unchanged writer with local diff", `[{"id":"T1","status":"fixed","reason":"reported without repair"}]`, false, "requires a writer checkout change"},
		{"direct worker rejected", `[]`, false, "requires the team workflow"},
		{"single root task rejected", `[]`, false, "requires the team workflow"},
		{"no feedback", "", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var head string
			c, requests := newHufuDevIntegrationCoordinatorWithRetries(t, false, 0, func(session *TeamSession) {
				session.Config.AcceptanceSpec.Commands = []string{"exit 91"}
				session.ProviderRegistry = NewProviderRegistry()
				session.ProviderRegistry.Register("review-repair", &testRunInputResolverProvider{resolve: func(req RunInputResolverRequest) (RunInputResolverResponse, error) {
					if len(req.ExplicitValue) != 0 {
						return RunInputResolverResponse{Status: "matched", Value: req.ExplicitValue, ResolverVersion: "fixture"}, nil
					}
					if !strings.Contains(string(req.CandidateValue), `"number":17`) {
						return RunInputResolverResponse{}, errors.New("missing semantic target")
					}
					value := fmt.Sprintf(`{"operation":"repair_review","repository":"kjelly/hufu","number":17,"head":%q,"base":%q,"feedback":[{"id":"T1","kind":"thread","url":"https://github.com/review/1","comments":[{"id":"C1","body":%q,"url":"https://github.com/review/1"}]}]}`, head, head, canary)
					if tc.dispositions == "" {
						value = fmt.Sprintf(`{"operation":"repair_review","repository":"kjelly/hufu","number":17,"head":%q,"base":%q,"feedback":[]}`, head, head)
					}
					return RunInputResolverResponse{Status: "matched", Value: []byte(value), ResolverVersion: "fixture"}, nil
				}})
			})
			initGitRepo(t, c.projectDir)
			git := func(args ...string) {
				t.Helper()
				cmd := exec.CommandContext(t.Context(), "git", args...)
				cmd.Dir = c.projectDir
				if output, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v: %s", args, err, output)
				}
			}
			if tc.name == "normalized tracked bytes" {
				git("config", "core.autocrlf", "input")
				git("config", "core.safecrlf", "false")
				if err := os.WriteFile(filepath.Join(c.projectDir, "implementation.txt"), []byte("#!/bin/sh\nprintf old\n"), 0o700); err != nil {
					t.Fatal(err)
				}
				git("add", "implementation.txt")
			}
			if tc.name == "binary-classified tracked text" {
				for path, value := range map[string]string{".gitattributes": "implementation.txt -diff\n", "implementation.txt": "previous\n"} {
					if err := os.WriteFile(filepath.Join(c.projectDir, path), []byte(value), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				git("add", ".gitattributes", "implementation.txt")
			}
			git("-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", "PR")
			head = ComputeRepoCommit(c.projectDir)
			const otherBranchContent = "different branch's existing file\n"
			if tc.name == "switched branch before write" {
				git("checkout", "-qb", "different-branch")
				if err := os.WriteFile(filepath.Join(c.projectDir, "implementation.txt"), []byte(otherBranchContent), 0o600); err != nil {
					t.Fatal(err)
				}
				git("add", "implementation.txt")
				git("-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "different branch")
				git("checkout", "-q", "--detach", head)
			}
			const existingContents = "operator's untracked work\n"
			existingUntracked := filepath.Join(c.projectDir, "user-local.txt")
			nestedProject := filepath.Join(c.projectDir, "local-project")
			nestedUntracked := filepath.Join(nestedProject, "user-local.txt")
			if tc.name == "unchanged writer with local diff" || tc.name == "addition omitted by writer" {
				if err := os.WriteFile(existingUntracked, []byte(existingContents), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "addition omitted by writer" {
				if err := os.Mkdir(nestedProject, 0o700); err != nil {
					t.Fatal(err)
				}
				initGitRepo(t, nestedProject)
				if err := os.WriteFile(nestedUntracked, []byte(existingContents), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			c.initialPrompt = "修正 PR #17 的 review 意見"
			c.SetRunInputAssignments(nil)
			model := &recordingSemanticRunInputResolver{value: []byte(`{"operation":"repair_review","number":17}`)}
			c.SetSemanticRunInputResolver(model)
			if strings.HasSuffix(tc.name, "rejected") {
				c.providerBoundaryStart = func(context.Context, string) error { return nil }
				var err error
				if tc.name == "direct worker rejected" {
					_, err = c.RunDirectAgent(t.Context(), "implementation-engineer", c.initialPrompt)
				} else {
					_, err = c.RunTask(t.Context(), TaskDef{Agent: "implementation-engineer", Goal: c.initialPrompt, Constraints: "Use review evidence", Verify: verify})
				}
				if err == nil || !strings.Contains(err.Error(), tc.wantError) ||
					len(c.taskTracker.TodoList().Items()) != 0 || requests.Load() != 0 {
					t.Fatalf("direct invocation reached the writer: %v", err)
				}
				return
			}
			if err := c.resolveRunInputsForInvocation(t.Context(), c.initialPrompt); err != nil {
				t.Fatal(err)
			}
			if err := c.checkRunInputCheckout(t.Context()); err != nil {
				t.Fatal(err)
			}
			if len(model.requests) != 1 || model.requests[0].Prompt != c.initialPrompt {
				t.Fatal("natural-language PR request did not reach semantic resolution")
			}
			if c.sharedRunInputContext("runtime-engineer") != nil || strings.Contains(c.BuildOrchestratorPrompt(), canary) {
				t.Fatal("feedback leaked to a role that did not need the review text")
			}

			writer := TaskDef{Agent: "implementation-engineer", Goal: "Apply the one confirmed review fix", Constraints: "Use frozen feedback, preserve other files", Verify: verify}
			dispatch := withTestProtocolRepairInvocationContext(t.Context())
			if tc.dispositions == "" {
				if _, err := c.ExecuteTasks(dispatch, []TaskDef{writer}); err == nil || !strings.Contains(err.Error(), "no items") {
					t.Fatalf("empty review allowed writer dispatch: %v", err)
				}
				if accepted, err := c.runAcceptance(t.Context()); err != nil || !accepted.IsPassed() {
					t.Fatalf("empty review did not finish without candidate commands: %v", err)
				}
				return
			}
			if _, err := c.ExecuteTasks(dispatch, []TaskDef{writer, writer}); err == nil || !strings.Contains(err.Error(), "one writer") {
				t.Fatalf("duplicate writer batch: %v", err)
			}
			verifier := TaskDef{Agent: "verifier", Goal: "Verify the local repair", Verify: verify}
			if _, err := c.ExecuteTasks(dispatch, []TaskDef{writer, verifier}); err == nil || !strings.Contains(err.Error(), "completed writer") {
				t.Fatalf("premature verifier dispatch: %v", err)
			}
			if !c.taskRequiresOwnEvidence(dispatch, writer) || !c.taskRequiresOwnEvidence(dispatch, verifier) {
				t.Fatal("repair workers must execute and record their own evidence")
			}
			if tc.name == "verified" {
				assertHufuDevUnsafeTaskRejected(t, c, dispatch, writer)
			}
			corrected := false
			scriptedWorker := &mockAgent{streamFunc: func(ctx context.Context, call fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
				id, _ := ctx.Value(todoIDKey{}).(string)
				item := c.todoItemByID(id)
				if !strings.Contains(call.Prompt, canary) {
					return nil, errors.New("worker prompt missing literal review evidence")
				}
				var value map[string]any
				if err := json.Unmarshal(hufuDevPayload(item.Agent), &value); err != nil {
					return nil, err
				}
				if item.Agent == "implementation-engineer" && !strings.HasPrefix(tc.name, "unchanged writer") {
					writer := &policyGatedTool{inner: tools.NewWriteTool(tools.WithWorkDir(c.projectDir)), coordinator: c}
					if tc.name == "addition omitted by writer" {
						for _, path := range []string{"./user-local.txt", "local-project/user-local.txt"} {
							args := fmt.Sprintf(`{"file_path":%q,"content":"unrelated overwrite"}`, path)
							response, err := hufuDevFixtureTool(ctx, call, "overwrite-"+path, writer, args)
							if err != nil || !response.IsError || !strings.Contains(response.Content, "writes require Git-visible candidate paths") {
								return nil, fmt.Errorf("existing untracked file %s was not protected at writer admission: %v %s", path, err, response.Content)
							}
						}
					}
					content := "x\n"
					if tc.name == "invalid addition" {
						content = "x \n"
					}
					if tc.name == "normalized tracked bytes" {
						content = "#!/bin/sh\r\nprintf fixed\r\n"
					}
					write, err := json.Marshal(map[string]string{"file_path": "implementation.txt", "content": content})
					if err != nil {
						return nil, err
					}
					if tc.name == "switched branch before write" {
						git("checkout", "-q", "different-branch")
					}
					response, err := hufuDevFixtureTool(ctx, call, "write-"+id, writer, string(write))
					if tc.name == "switched branch before write" {
						if err != nil || !response.IsError || !strings.Contains(response.Content, "writes require Git-visible candidate paths") {
							return nil, fmt.Errorf("writer mutated a different HEAD: %v %s", err, response.Content)
						}
					} else if err != nil || response.IsError {
						return nil, fmt.Errorf("scoped fixture write: %v %s", err, response.Content)
					}
					value["changed_files"] = []string{"implementation.txt"}
					if tc.name == "addition omitted by writer" || tc.name == "switched branch before write" {
						value["changed_files"] = []string{}
					}
				} else if item.Agent == "verifier" {
					evidence := `"path":"implementation.txt","text":"x\n"`
					if tc.name == "normalized tracked bytes" {
						evidence = `"raw_tracked_files":[{"path":"implementation.txt","text":"#!/bin/sh\r\nprintf fixed\r\n"}]`
						if !strings.Contains(call.Prompt, `+printf fixed\n`) {
							return nil, errors.New("independent verifier did not receive the normalized Git patch")
						}
					}
					if tc.name == "binary-classified tracked text" {
						evidence = `"raw_tracked_files":[{"path":"implementation.txt","text":"x\n","head_text":"previous\n"}]`
					}
					if !strings.Contains(call.Prompt, "Candidate contents observed by Git") ||
						(!strings.HasPrefix(tc.name, "unchanged writer") && !strings.Contains(call.Prompt, evidence)) {
						return nil, errors.New("independent verifier did not receive the canonical candidate contents")
					}
					value["implementation_gap_assessments"] = map[string]any{}
					value["review_feedback"] = jsonv1.RawMessage(tc.dispositions)
				}
				if item.Agent == "verifier" && tc.name == "missing assessment corrected" {
					value["review_feedback"] = jsonv1.RawMessage(`[]`)
					response, err := submitHufuDevReviewFixtureResult(ctx, c, call, id, "incomplete-"+id, value)
					if err != nil || !response.IsError || !strings.Contains(response.Content, "every frozen input item") || c.todoItemByID(id).Status == TaskDone {
						return nil, fmt.Errorf("incomplete submission was not rejected before terminal success: %v %s", err, response.Content)
					}
					ctx, _, err = call.PrepareStep(ctx, fantasy.PrepareStepFunctionOptions{
						Model: contextWindowTestModel{modelID: "test"}, StepNumber: 1, Messages: call.Messages,
					})
					if err != nil {
						return nil, fmt.Errorf("prepare verifier correction: %w", err)
					}
					corrected = true
					value["review_feedback"] = jsonv1.RawMessage(tc.dispositions)
				}
				response, err := submitHufuDevReviewFixtureResult(ctx, c, call, id, "submit-"+id, value)
				if err != nil || response.IsError {
					return nil, fmt.Errorf("fixture submission: %v %s", err, response.Content)
				}
				return &fantasy.AgentResult{}, nil
			}}
			c.workerAgentOverride = scriptedWorker
			_, err := c.ExecuteTasks(dispatch, []TaskDef{writer})
			items := c.taskTracker.TodoList().Items()
			if tc.name == "switched branch before write" {
				content, readErr := os.ReadFile(filepath.Join(c.projectDir, "implementation.txt"))
				if readErr != nil || string(content) != otherBranchContent || len(items) != 1 || items[0].Status == TaskDone ||
					!strings.Contains(items[0].Detail, tc.wantError) {
					t.Fatalf("writer changed or accepted a different checkout: %q %v %v %v", content, readErr, items, err)
				}
				return
			}
			if tc.name == "invalid addition" {
				if len(items) != 1 || items[0].Status == TaskDone || !strings.Contains(items[0].Detail, tc.wantError) {
					t.Fatalf("untracked whitespace failure not enforced: %v, %v", items, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(items) != 1 || items[0].Status != TaskDone {
				t.Fatalf("writer did not complete: %v", items)
			}
			if tc.name == "addition omitted by writer" {
				for _, path := range []string{existingUntracked, nestedUntracked} {
					if content, err := os.ReadFile(path); err != nil || string(content) != existingContents {
						t.Fatalf("existing untracked bytes changed at %s: %q (%v)", path, content, err)
					}
				}
			}
			if _, err := c.runAcceptance(t.Context()); err == nil {
				t.Fatal("acceptance passed before the independent verifier")
			}
			resume := func(runID string) {
				t.Helper()
				session := c.session
				if err := c.Close(); err != nil {
					t.Fatal(err)
				}
				state := LoadSession(session.Workspace)
				if state == nil {
					t.Fatal("missing cold-resume checkpoint")
				}
				c = openHufuDevIntegrationCoordinator(t, session, state, runID)
				ctx := WithSessionResume(t.Context())
				if err := c.resolveRunInputsForInvocation(ctx, ""); err != nil {
					t.Fatal(err)
				}
				if err := c.admitResumeSources(ctx, false); err != nil {
					t.Fatal(err)
				}
				c.workerAgentOverride = scriptedWorker
			}
			if tc.name == "verified" {
				resume("review-after-writer")
			}
			if strings.Contains(tc.name, "changed before") {
				if strings.Contains(tc.name, "resumed") {
					resume("review-before-verifier")
				}
				if err := os.WriteFile(filepath.Join(c.projectDir, "unreviewed.txt"), []byte("drift"), 0o600); err != nil {
					t.Fatal(err)
				}
				if _, err := c.bindRunInputTaskCheckout(t.Context(), "verifier"); err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("verifier admitted a changed writer checkout: %v", err)
				}
				return
			}
			verifier.EvidenceFrom = []string{items[0].ID}
			if tc.name == "verified" {
				duplicate := verifier
				duplicate.Goal = "A separate verdict on the same repair"
				if _, err := c.ExecuteTasks(dispatch, []TaskDef{verifier, duplicate}); err == nil || !strings.Contains(err.Error(), "one verifier") {
					t.Fatalf("duplicate verifier batch: %v", err)
				}
			}
			if strings.HasPrefix(tc.name, "result-only recovery") {
				id, fingerprint := checkpointHufuDevReviewResult(t, c, verifier, tc.dispositions, tc.name != "result-only recovery without evidence")
				resume("review-result-only")
				if tc.name == "result-only recovery with drift" {
					if err := os.WriteFile(filepath.Join(c.projectDir, "unreviewed.txt"), []byte("drift"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				item := c.todoItemByID(id)
				if tc.wantError == "" {
					restored, err := c.restoreRunInputTaskCheckout(t.Context(), item)
					if err != nil {
						t.Fatal(err)
					}
					evidence := runInputCandidateEvidence(restored)
					if len(evidence) != 1 || !evidence[0].Required || !strings.Contains(evidence[0].Content, `"path":"implementation.txt","text":"x\n"`) {
						t.Fatal("recovery context omitted the original candidate contents")
					}
				}
				_, err := c.resumeProtocolIncompleteTask(dispatch, taskDefFromTodoItem(item), item)
				if tc.wantError != "" {
					if err == nil || !strings.Contains(err.Error(), tc.wantError) || c.todoItemByID(id).Status == TaskDone {
						t.Fatalf("result-only recovery used a changed checkout: %v", err)
					}
					return
				}
				recovered := c.todoItemByID(id)
				if err != nil || recovered.Status != TaskDone || recovered.ExecutionReceipt.InputCheckoutFingerprint != fingerprint ||
					recovered.ExecutionReceipt.VerifyResult == nil || recovered.ExecutionReceipt.VerifyResult.ProjectFingerprint != fingerprint {
					t.Fatalf("result-only recovery did not verify the original checkout: %v (%s)", err, recovered.Status)
				}
				acceptance, err := c.runAcceptance(t.Context())
				if err != nil || !acceptance.IsPassed() || requests.Load() != 0 {
					t.Fatalf("result-only recovery acceptance = %#v, %v", acceptance, err)
				}
				return
			}
			_, err = c.ExecuteTasks(dispatch, []TaskDef{verifier})
			if err != nil {
				t.Fatalf("verifier dispatch failed: %v: %s", err, c.taskTracker.TodoList().Items()[1].Detail)
			}
			if tc.name == "missing assessment corrected" && !corrected {
				t.Fatal("verifier did not correct the rejected result within its original task")
			}
			if tc.name == "verified" {
				resume("review-after-verifier")
			}
			if tc.afterVerifier {
				if err := os.WriteFile(filepath.Join(c.projectDir, "new-unreviewed.txt"), []byte("different"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			acceptance, err := c.runAcceptance(t.Context())
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) || acceptance.IsPassed() {
					t.Fatalf("acceptance = %#v, %v, expected %q", acceptance, err, tc.wantError)
				}
			} else if err != nil || !acceptance.IsPassed() || len(acceptance.VerificationEvidence) != 1 {
				t.Fatalf("acceptance = %#v, %v", acceptance, err)
			}
			if requests.Load() != 0 {
				t.Fatal("fixture unexpectedly requested a real model generation")
			}
		})
	}
}

func submitHufuDevReviewFixtureResult(ctx context.Context, c *Coordinator, call fantasy.AgentStreamCall, id, callID string, value map[string]any) (fantasy.ToolResponse, error) {
	input, err := json.Marshal(map[string]any{"status": "success", "summary": "Fixture repair", "structured_payload": value})
	if err != nil {
		return fantasy.ToolResponse{}, err
	}
	return hufuDevFixtureTool(ctx, call, callID, &submitResultTool{coordinator: c, todoID: id}, string(input))
}

func assertHufuDevUnsafeTaskRejected(t *testing.T, c *Coordinator, dispatch context.Context, writer TaskDef) {
	t.Helper()
	const command = "printf unsafe > unexpected-command"
	structured := writer
	structured.Execution.Steps = []ExecutionStep{{ID: "unexpected"}}
	sequence := writer
	sequence.Execution.ToolSequence = []string{"bash", "submit_result"}
	recovery := writer
	recovery.SideEffect, recovery.Recovery, recovery.ReconcileTool = SideEffectNone, RecoveryReconcile, command
	for _, task := range []TaskDef{structured, sequence, recovery} {
		if _, err := c.ExecuteTasks(dispatch, []TaskDef{task}); err == nil || len(c.taskTracker.TodoList().Items()) != 0 {
			t.Fatalf("alternate execution form was admitted: %v", err)
		}
	}
	retained := &TodoItem{Agent: writer.Agent, ReconcileTool: command, Recovery: RecoveryReconcile}
	if result := c.reconcileInterruptedTask(dispatch, retained); result.Resolution != ResolutionUnknown || result.Source != ReconcileSourceNone {
		t.Fatalf("retained task was reconciled using an unauthorized command: %#v", result)
	}
	if _, err := os.Stat(filepath.Join(c.projectDir, "unexpected-command")); !os.IsNotExist(err) {
		t.Fatalf("unexpected command was executed: %v", err)
	}
}

// Leave the durable checkpoint between storing a repaired result and running
// objective verification, with the checkout observation from the work turn.
func checkpointHufuDevReviewResult(t *testing.T, c *Coordinator, task TaskDef, dispositions string, keepEvidence bool) (string, string) {
	t.Helper()
	ctx := t.Context()
	observation, err := c.bindRunInputTaskCheckout(ctx, task.Agent)
	if err != nil {
		t.Fatal(err)
	}
	checkout, _ := observation.Value(runInputCheckoutKey{}).(runInputCheckout)
	fingerprint := checkout.fingerprint
	evidenceDigest := checkout.evidenceDigest()
	if !keepEvidence {
		evidenceDigest = ""
	}
	snapshot := c.RunInputSnapshot()
	contract := c.admittedResultContract(task, c.session.Agents[task.Agent])
	spec := TodoSpec{Agent: task.Agent, Goal: task.Goal, Desc: task.Goal, Verify: task.Verify,
		EvidenceFrom: task.EvidenceFrom, Source: TaskSourceCoordinator, RunInputSnapshotID: snapshot.ID,
		RunInputSnapshotHash: snapshot.SnapshotHash, ResultContract: contract,
		Execution: ExecutionContract{RequiresResult: true}}
	ids := c.taskTracker.TodoList().ReserveIDs(1)
	id := ids[0]
	projection, err := taskOccurrenceProjectionFromSpec(spec, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.admitTaskOccurrence(ctx, projection, id, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CommitTaskCreationResolved(ctx, []TodoSpec{spec}, ids); err != nil {
		t.Fatal(err)
	}
	if err := c.commitTaskTransitionFromCurrent(ctx, id, TaskInProgress, "verify repaired file", "", attemptStartMetadata(1)); err != nil {
		t.Fatal(err)
	}
	transcript, err := newTaskTranscriptForAttempt(c.session.Workspace, id, c.executionRunID, 1, task.Agent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = transcript.Close() })
	if err := transcript.RecordAssistantOutput("Verified the local change for T1"); err != nil {
		t.Fatal(err)
	}
	ref, err := sealVerbatimTaskTranscript(transcript)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.setAttemptReceipt(id, &ExecutionReceipt{TaskID: id, RunID: c.executionRunID, ProducerID: task.Agent,
		Attempt: 1, ExitCode: new(0), StartedAt: time.Now(), FinishedAt: time.Now(),
		InputCheckoutFingerprint: fingerprint, InputCheckoutAddedPaths: checkout.addedPaths,
		InputCheckoutEvidenceDigest: evidenceDigest, TranscriptRef: ref.ID}); err != nil {
		t.Fatal(err)
	}
	if err := c.commitTaskTransitionFromCurrent(ctx, id, TaskProtocolIncomplete, "awaiting result repair", "verified fixture adjustment", nil); err != nil {
		t.Fatal(err)
	}
	repairCtx := context.WithValue(occurrenceTestContext(c, id, 1), protocolRepairExecutionKey{}, true)
	repairCtx = context.WithValue(repairCtx, runInputCheckoutKey{}, checkout)
	tool := &submitResultTool{coordinator: c, todoID: id}
	input := `{"status":"success","summary":"Verified the original checkout","structured_payload":` +
		`{"checks":[],"failures":[],"gaps":[],"implementation_gap_assessments":{},"review_feedback":` + dispositions + `}}`
	response, err := tool.Run(repairCtx, fantasy.ToolCall{ID: "repair-" + id, Name: submitResultToolName, Input: input})
	if err != nil || response.IsError {
		t.Fatalf("checkpoint result-only submission: %v %s", err, response.Content)
	}
	return id, fingerprint
}
