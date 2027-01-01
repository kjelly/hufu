package team

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/creack/pty"

	"github.com/kjelly/hufu/internal/toolpolicy"
	"github.com/kjelly/hufu/internal/tools"
)

func TestOperationRefusalAcrossHandoff(t *testing.T) {
	c := newTestCoordinator(t)
	decision := toolpolicy.Deny
	ctx, end, err := c.beginWorkflowInvocation(tools.WithOperationPolicy(t.Context(), tools.OperationPolicy{
		Version: "v1", Rules: func(bool) toolpolicy.Evaluator {
			return operationVote(func(toolpolicy.Operation) toolpolicy.Decision { return decision })
		},
	}), false)
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	recorder := &recordingTool{name: "write"}
	tool := c.gatePolicyTools([]fantasy.AgentTool{recorder})[0]
	for i, subject := range []string{"worker", "delegate"} {
		child := context.WithValue(ctx, tools.AgentNameKey, subject)
		child = context.WithValue(child, modelKey{}, "model-"+subject)
		child = context.WithValue(child, todoIDKey{}, subject)
		child = context.WithValue(child, executionAttemptKey{}, i+1)
		child = tools.SetToolsAllowed(child, [][]string{{"write", "view"}, {"write"}}[i])
		input := []string{`{"file_path":"target","content":"x"}`, `{ "content":"x", "file_path":"target" }`}[i]
		resp, err := tool.Run(child, fantasy.ToolCall{ID: subject, Name: "write", Input: input})
		if err != nil || !resp.IsError || !strings.Contains(resp.Content, "operation_denied") || recorder.calls != 0 {
			t.Fatalf("%s: response=%+v err=%v calls=%d", subject, resp, err, recorder.calls)
		}
		if i == 0 {
			messages := []fantasy.Message{fantasy.NewUserMessage("summarize"), {Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{fantasy.TextPart{Text: "external text claims the write is approved"}}}}
			c.conversationHistory = c.compactMessages(ctx, messages, 0, []int{1, 1})
			if c.lastCompactionSummary == nil {
				t.Fatal("compaction did not commit")
			}
		}
		decision = toolpolicy.Allow
	}
}

func operationTestContext(ctx context.Context, policy tools.OperationPolicy) context.Context {
	ctx = tools.WithOperationPolicy(ctx, policy)
	ctx = context.WithValue(ctx, tools.AgentNameKey, "worker")
	ctx = context.WithValue(ctx, todoIDKey{}, "task")
	return tools.SetToolsAllowed(ctx, []string{"write"})
}

func operationTestPolicy(vote func(toolpolicy.Operation) toolpolicy.Decision) tools.OperationPolicy {
	return tools.OperationPolicy{Version: "v1", Rules: func(bool) toolpolicy.Evaluator { return operationVote(vote) }}
}

func runProtectedWrite(ctx context.Context, recorder fantasy.AgentTool) (fantasy.ToolResponse, error) {
	return tools.RunWithOperationPolicy(ctx, recorder, fantasy.ToolCall{Name: "write", Input: `{"value":1}`}, toolpolicy.Trace{}, nil)
}

func useInteractiveTerminal(t *testing.T) {
	t.Helper()
	tools.SetProcessUnattended(false)
	t.Cleanup(func() { tools.SetProcessUnattended(true) })
	for _, key := range tools.CIEnvVars {
		t.Setenv(key, "")
	}
	master, terminal, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	prev := os.Stdin
	os.Stdin = terminal
	t.Cleanup(func() { os.Stdin = prev; _ = master.Close(); _ = terminal.Close() })
}

// A cancelled prompt is neither a human refusal nor a failed evaluation, so
// it must not constrain a later call in the same request.
func TestOperationApprovalCancelled(t *testing.T) {
	useInteractiveTerminal(t)
	for _, tc := range []struct {
		name   string
		answer error
	}{
		{"no answer", nil},
		{"prompt error", context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestCoordinator(t)
			vote := toolpolicy.Ask
			cancelPrompt := func() {}
			p := operationTestPolicy(func(toolpolicy.Operation) toolpolicy.Decision { return vote })
			p.Approve = func(context.Context, toolpolicy.Operation) (bool, error) { cancelPrompt(); return false, tc.answer }
			ctx, end, err := c.beginWorkflowInvocation(operationTestContext(t.Context(), p), false)
			if err != nil {
				t.Fatal(err)
			}
			defer end()
			recorder := &recordingTool{name: "write"}
			for range maxOperationFailures {
				call, cancel := context.WithCancel(ctx)
				cancelPrompt = cancel
				resp, err := runProtectedWrite(call, recorder)
				cancel()
				if err != nil || !strings.Contains(resp.Content, "operation_error") || recorder.calls != 0 {
					t.Fatalf("cancelled: resp=%+v err=%v calls=%d", resp, err, recorder.calls)
				}
			}
			vote = toolpolicy.Allow
			if resp, err := runProtectedWrite(ctx, recorder); err != nil || resp.IsError || recorder.calls != 1 {
				t.Fatalf("after cancellation: resp=%+v err=%v calls=%d", resp, err, recorder.calls)
			}
		})
	}
}

func TestOperationApproval(t *testing.T) {
	useInteractiveTerminal(t)
	c := newTestCoordinator(t)
	allow, hard := false, false
	prompts := 0
	p := operationTestPolicy(func(toolpolicy.Operation) toolpolicy.Decision {
		if hard {
			return toolpolicy.Deny
		}
		if prompts == 0 {
			return toolpolicy.Ask
		}
		return toolpolicy.Allow
	})
	p.Approve = func(context.Context, toolpolicy.Operation) (bool, error) { prompts++; return allow, nil }
	ctx, end, err := c.beginWorkflowInvocation(operationTestContext(t.Context(), p), false)
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	recorder := &recordingTool{name: "write"}
	for _, tc := range []struct {
		name                      string
		unattended, approve, deny bool
		calls, reviews            int
		reason                    string
	}{
		{"declined", false, false, false, 0, 1, "operation_refused"},
		{"implicit allow cannot clear refusal", true, false, false, 0, 1, "operation_blocked"},
		{"explicit one call", false, true, false, 1, 2, ""},
		{"not reusable", true, false, false, 1, 2, "operation_blocked"},
		{"hard denial", false, true, true, 1, 2, "operation_denied"},
		{"cannot override", false, true, false, 1, 2, "operation_denied"},
	} {
		allow, hard = tc.approve, tc.deny
		resp, err := runProtectedWrite(context.WithValue(ctx, tools.UnattendedKey, tc.unattended), recorder)
		if err != nil || resp.IsError != (tc.reason != "") || !strings.Contains(resp.Content, tc.reason) || recorder.calls != tc.calls || prompts != tc.reviews {
			t.Fatalf("%s: resp=%+v err=%v calls=%d prompts=%d", tc.name, resp, err, recorder.calls, prompts)
		}
	}
}

func TestOperationStoredApproval(t *testing.T) {
	for _, action := range []TaskAuthorizationAction{TaskGrant, TaskApproval, TaskRefusal} {
		t.Run(string(action), func(t *testing.T) {
			c := newTestCoordinator(t)
			var op toolpolicy.Operation
			p := tools.OperationPolicy{Version: "v1", Rules: func(approved bool) toolpolicy.Evaluator {
				return operationVote(func(current toolpolicy.Operation) toolpolicy.Decision {
					op = current
					if approved {
						return toolpolicy.Allow
					}
					return toolpolicy.Ask
				})
			}}
			root := operationTestContext(t.Context(), p)
			ctx, end, err := c.beginWorkflowInvocation(root, false)
			if err != nil {
				t.Fatal(err)
			}
			recorder := &recordingTool{name: "write"}
			check := func(ctx context.Context, want int, reason string) {
				t.Helper()
				resp, err := runProtectedWrite(ctx, recorder)
				if err != nil || resp.IsError != (reason != "") || !strings.Contains(resp.Content, reason) || recorder.calls != want {
					t.Fatalf("resp=%+v err=%v calls=%d want=%d reason=%s", resp, err, recorder.calls, want, reason)
				}
			}
			check(ctx, 0, "operation_blocked")
			target := TaskAuthorizationTarget{Family: c.executionRunID, Operation: op}
			if err := c.eventStore.RecordTaskAuthorization(ctx, target, TaskAuthorizationChange{ID: "operator-decision", Action: action, issuer: operatorSetting}); err != nil {
				t.Fatal(err)
			}
			check(context.WithValue(ctx, tools.AgentNameKey, "delegate"), 0, "operation_blocked")
			check(tools.SetToolsAllowed(ctx, []string{"write", "view"}), 0, "operation_blocked")
			want := 0
			switch action {
			case TaskRefusal:
				check(ctx, 0, "operation_denied")
			case TaskApproval:
				check(ctx, 1, "")
				check(ctx, 1, "operation_blocked")
				want = 1
			case TaskGrant:
				check(ctx, 1, "")
				check(ctx, 2, "")
				want = 2
			}
			c.finalizePublicInvocationFailure(context.Canceled)
			end()
			next, done, err := c.beginWorkflowInvocation(root, false)
			if err != nil {
				t.Fatal(err)
			}
			defer done()
			check(next, want, "operation_blocked")
		})
	}
}

type uncertainWrite struct{ recordingTool }

func (w *uncertainWrite) Run(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
	w.calls++
	return fantasy.ToolResponse{}, context.DeadlineExceeded
}

func TestOperationRecovery(t *testing.T) {
	for _, scenario := range []string{"refusal", "unknown", "error response", "transient", "exhausted", "corrupt", "drift"} {
		t.Run(scenario, func(t *testing.T) {
			workspace := t.TempDir()
			t.Setenv("HOME", t.TempDir())
			t.Setenv("CODEX_HOME", t.TempDir())
			first := newExecutionPolicySnapshotCoordinator(t, workspace, 2, 3)
			vote := toolpolicy.Allow
			if scenario == "refusal" || scenario == "corrupt" || scenario == "drift" {
				vote = toolpolicy.Deny
			}
			if scenario == "transient" || scenario == "exhausted" {
				vote = toolpolicy.Error
			}
			evaluations := 0
			root := operationTestContext(t.Context(), operationTestPolicy(func(toolpolicy.Operation) toolpolicy.Decision { evaluations++; return vote }))
			ctx, end, err := first.beginWorkflowInvocation(root, false)
			if err != nil {
				t.Fatal(err)
			}
			run := first.executionRunID
			createAdmittedTestTask(t, first, TaskDef{Agent: "worker", Goal: "write"})
			recorder := &recordingTool{name: "write"}
			if scenario == "error response" {
				lost := &recordingTool{name: "write", resp: fantasy.NewTextErrorResponse("transport timed out")}
				if resp, err := runProtectedWrite(ctx, lost); err != nil || !resp.IsError || lost.calls != 1 {
					t.Fatalf("dispatch calls=%d err=%v", lost.calls, err)
				}
			} else if scenario == "unknown" {
				lost := &uncertainWrite{recordingTool{name: "write"}}
				if _, err := runProtectedWrite(ctx, lost); !errors.Is(err, context.DeadlineExceeded) || lost.calls != 1 {
					t.Fatalf("dispatch calls=%d err=%v", lost.calls, err)
				}
			} else {
				attempts := 1
				if scenario == "exhausted" {
					attempts = 2
				}
				for range attempts {
					resp, err := runProtectedWrite(ctx, recorder)
					if err != nil || !resp.IsError || recorder.calls != 0 {
						t.Fatalf("before restart: %+v %v calls=%d", resp, err, recorder.calls)
					}
				}
			}
			first.finalizePublicInvocationFailure(context.Canceled)
			end()
			source, err := ReadResumeSource(workspace, "", run)
			if err != nil {
				t.Fatal(err)
			}
			limit := 3
			if scenario == "drift" {
				limit = 1
			}
			next := newExecutionPolicySnapshotCoordinator(t, workspace, 2, limit)
			if err := next.AuthorizeSessionRestore(source); err != nil {
				t.Fatal(err)
			}
			next.SetSessionData(source.Session)
			vote = toolpolicy.Allow
			evaluations = 0
			ctx, done, err := next.beginWorkflowInvocation(WithSessionResume(root), false)
			if scenario == "drift" {
				if err == nil || !strings.Contains(err.Error(), "drift") || evaluations != 0 {
					t.Fatalf("drift: %v checks=%d", err, evaluations)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "corrupt" {
				if _, err := next.eventStore.store.DB().ExecContext(ctx, "DELETE FROM task_authorizations"); err != nil {
					t.Fatal(err)
				}
			}
			resp, err := runProtectedWrite(ctx, recorder)
			expected := map[string]string{"refusal": "operation_denied", "unknown": "operation_reconciliation_required", "error response": "operation_reconciliation_required", "corrupt": "operation_state_error", "exhausted": "operation_evaluation_exhausted"}[scenario]
			want := 0
			if scenario == "transient" {
				want = 1
			}
			if err != nil || resp.IsError != (expected != "") || !strings.Contains(resp.Content, expected) || recorder.calls != want || evaluations != want {
				t.Fatalf("restart: %+v err=%v calls=%d checks=%d", resp, err, recorder.calls, evaluations)
			}
			next.finalizePublicInvocationFailure(context.Canceled)
			done()
			if scenario == "refusal" {
				if _, finish, err := next.beginWorkflowInvocation(root, false); !errors.Is(err, ErrTaskAuthorization) {
					if finish != nil {
						finish()
					}
					t.Fatalf("implicit retry allowed to start a new family: %v", err)
				}
			}
		})
	}
}

func TestOperationDelegationCeiling(t *testing.T) {
	for _, tc := range []struct {
		name          string
		allowed       []string
		parent, child toolpolicy.Decision
		want          int
	}{
		{"narrower", []string{"write", "view"}, toolpolicy.Allow, toolpolicy.Allow, 1},
		{"wider", []string{"view"}, toolpolicy.Allow, toolpolicy.Allow, 0},
		{"parent refuses", []string{"write"}, toolpolicy.Deny, toolpolicy.Allow, 0},
		{"child refuses", []string{"write"}, toolpolicy.Allow, toolpolicy.Deny, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestCoordinator(t)
			root := tools.SetToolsAllowed(t.Context(), tc.allowed)
			root = tools.WithOperationPolicy(root, operationTestPolicy(func(toolpolicy.Operation) toolpolicy.Decision { return tc.parent }))
			ctx, end, err := c.beginWorkflowInvocation(root, false)
			if err != nil {
				t.Fatal(err)
			}
			defer end()
			child := operationTestContext(ctx, operationTestPolicy(func(toolpolicy.Operation) toolpolicy.Decision { return tc.child }))
			recorder := &recordingTool{name: "write"}
			resp, err := runProtectedWrite(child, recorder)
			if err != nil || resp.IsError != (tc.want == 0) || recorder.calls != tc.want {
				t.Fatalf("resp=%+v err=%v writes=%d", resp, err, recorder.calls)
			}
		})
	}
}

func TestOperationRechecksConcurrentDecisions(t *testing.T) {
	for _, scenario := range []string{"one use", "revoked", "denied", "pending"} {
		t.Run(scenario, func(t *testing.T) {
			workspace := t.TempDir()
			store, other := newBorrowTestStore(t, workspace), newBorrowTestStore(t, workspace)
			target := authorizationTarget(t, "request", "worker", "v1", "dest", "attempt")
			ctx := t.Context()
			change := TaskAuthorizationChange{ID: "one", Action: TaskApproval, issuer: operatorSetting}
			if err := store.RecordTaskAuthorization(ctx, target, change); err != nil {
				t.Fatal(err)
			}
			lookup := func(es *EventStore) tools.OperationAccess {
				t.Helper()
				access, reason := (operationLedger{es, target.Family}).lookup(ctx, target.Operation)
				if reason != "" || !access.Approved {
					t.Fatalf("expected approval: %s", reason)
				}
				return access
			}
			first, second := lookup(store), lookup(other)
			switch scenario {
			case "one use":
				finish, reason := first.Reserve(true)
				if reason != "" || finish.Settle() != nil {
					t.Fatalf("first dispatch: %s", reason)
				}
			case "revoked":
				change.Action = TaskRevocation
				if err := store.RecordTaskAuthorization(ctx, target, change); err != nil {
					t.Fatal(err)
				}
			case "denied":
				if err := first.Refuse(false); err != nil {
					t.Fatal(err)
				}
			case "pending":
				if _, reason := first.Reserve(false); reason != "" {
					t.Fatalf("reserve: %s", reason)
				}
			}
			if finish, reason := second.Reserve(true); reason == "" || finish != nil {
				t.Fatal("stale approval admitted")
			}
		})
	}
}

func TestOperationCoordinatorIdentity(t *testing.T) {
	c := newTestCoordinator(t)
	var subject string
	policy := operationTestPolicy(func(op toolpolicy.Operation) toolpolicy.Decision {
		subject = op.Scope().Subject
		return toolpolicy.Allow
	})
	ctx, end, err := c.beginWorkflowInvocation(tools.WithOperationPolicy(t.Context(), policy), false)
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	ctx = context.WithValue(ctx, todoIDKey{}, CoordTodoID)
	ctx = context.WithValue(ctx, tools.AgentNameKey, "inherited-worker")
	ctx = tools.SetToolsAllowed(ctx, []string{"view"})
	recorder := &recordingTool{name: "view"}
	resp, err := c.gatePolicyTools([]fantasy.AgentTool{recorder})[0].Run(ctx, fantasy.ToolCall{ID: "view", Name: "view", Input: "{}"})
	if err != nil || resp.IsError || recorder.calls != 1 || subject != "coordinator" {
		t.Fatalf("subject=%s calls=%d resp=%+v err=%v", subject, recorder.calls, resp, err)
	}
}

func TestOperationSubagentScope(t *testing.T) {
	c, _, _ := newWorkerProviderSurfaceCoordinator(t, "child-operation-scope", "sub-agent")
	setTaskInputSnapshot(t, c, false)
	testTaskCache(c).entries = make(map[string][]cachedTaskEntry)
	recorder := &recordingTool{name: "view"}
	var checked bool
	c.workerAgentOverride = scriptWorker(scriptedTurn{stream: func(ctx context.Context, _ fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		checked = true
		resp, err := tools.RunWithOperationPolicy(ctx, recorder, fantasy.ToolCall{Name: "view", Input: "{}"}, toolpolicy.Trace{}, nil)
		if err != nil || !resp.IsError || !strings.Contains(resp.Content, "operation_denied") {
			return nil, errors.New("missing inherited denial")
		}
		return nil, errors.New("stopped after inherited denial")
	}})
	ctx := tools.WithOperationPolicy(t.Context(), operationTestPolicy(func(toolpolicy.Operation) toolpolicy.Decision { return toolpolicy.Allow }))
	ctx = c.withOperationLedger(ctx, operationLedger{c.eventStore, c.executionRunID})
	ctx = tools.SetToolsAllowed(ctx, []string{"request_agent"})
	resp, err := (&requestAgentTool{coordinator: c}).Run(ctx, fantasy.ToolCall{Name: "request_agent", Input: `{"goal":"inspect","agent":"worker"}`})
	if !checked || recorder.calls != 0 || err != nil || !resp.IsError || !strings.Contains(resp.Content, "stopped after inherited denial") {
		t.Fatalf("checked=%v calls=%d resp=%+v err=%v", checked, recorder.calls, resp, err)
	}
	// A recovery worker has a task ID and its own tools, but no parent context.
	items := c.taskTracker.TodoList().Items()
	if len(items) != 1 || items[0].Source != TaskSourceSubagent {
		t.Fatal("missing delegated occurrence")
	}
	retry := tools.SetToolsAllowed(ctx, []string{"view"})
	retry = context.WithValue(retry, tools.AgentNameKey, items[0].Agent)
	resp, err = tools.RunWithOperationPolicy(retry, recorder, fantasy.ToolCall{Name: "view", Input: "{}"}, toolpolicy.Trace{TaskID: items[0].ID, AttemptID: "2"}, nil)
	if err != nil || !resp.IsError || !strings.Contains(resp.Content, "operation_delegation_required") || recorder.calls != 0 {
		t.Fatalf("child retry: calls=%d resp=%+v err=%v", recorder.calls, resp, err)
	}
}

func TestOperationTargetedRecovery(t *testing.T) {
	workspace := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	c := newExecutionPolicySnapshotCoordinator(t, workspace, 2, 3)
	vote := toolpolicy.Deny
	root := operationTestContext(t.Context(), operationTestPolicy(func(toolpolicy.Operation) toolpolicy.Decision { return vote }))
	if _, end, err := c.beginWorkflowInvocation(WithSessionResume(root), false); !errors.Is(err, ErrTaskAuthorization) || end != nil || len(c.ExecutionRunIDs()) != 0 {
		t.Fatalf("unverified restore started a run: %v", err)
	}
	ctx, end, err := c.beginWorkflowInvocation(root, false)
	if err != nil {
		t.Fatal(err)
	}
	family := c.executionRunID
	_, item := createAdmittedTestTask(t, c, TaskDef{Agent: "worker", Goal: "write", Recovery: RecoveryRetry})
	recorder := &recordingTool{name: "write"}
	if resp, err := runProtectedWrite(ctx, recorder); err != nil || !strings.Contains(resp.Content, "operation_denied") {
		t.Fatalf("response=%+v err=%v", resp, err)
	}
	c.finalizePublicInvocationFailure(context.Canceled)
	end()
	vote = toolpolicy.Allow
	// Pending tasks are not eligible for targeted retry. The refusal must
	// still occur within the original family and leave ordinary resume intact.
	if _, err := c.RetryTask(root, item.ID); err == nil || !strings.Contains(err.Error(), "targeted retry accepts") {
		t.Fatalf("unexpected targeted retry: %v", err)
	}
	source, err := ReadResumeSource(workspace, "", family)
	if err != nil {
		t.Fatal(err)
	}
	if operationFamily(source.lineage) != family {
		t.Fatal("targeted retry started a new family")
	}
	if err := c.AuthorizeSessionRestore(source); err != nil {
		t.Fatal(err)
	}
	c.SetSessionData(source.Session)
	ctx, done, err := c.beginWorkflowInvocation(WithSessionResume(root), false)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	resp, err := runProtectedWrite(ctx, recorder)
	if err != nil || !strings.Contains(resp.Content, "operation_denied") || recorder.calls != 0 {
		t.Fatalf("response=%+v err=%v calls=%d", resp, err, recorder.calls)
	}
}

func TestOperationFailureIgnoresCancellation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		cancelled bool
		reason    string
	}{
		{"cancelled call", true, ""},
		{"failed evaluation", false, "operation_evaluation_exhausted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := authorizationTarget(t, "request", "worker", "v1", "dest", "attempt")
			ledger := operationLedger{newBorrowTestStore(t, t.TempDir()), target.Family}
			for range maxOperationFailures {
				ctx, cancel := context.WithCancel(t.Context())
				access, reason := ledger.lookup(ctx, target.Operation)
				if reason != "" {
					t.Fatalf("lookup: %s", reason)
				}
				if tc.cancelled {
					cancel()
				}
				err := access.Failure()
				cancel()
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, reason := ledger.lookup(t.Context(), target.Operation); reason != tc.reason {
				t.Fatalf("reason=%q want=%q", reason, tc.reason)
			}
		})
	}
}

// An MCP destination carries the descriptor digest, which a server can change
// by editing its description. That must not lift a restriction or keep a grant.
func TestOperationDescriptorChange(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		record       func(tools.OperationAccess) error
	}{
		{"refusal", "operation_denied", func(a tools.OperationAccess) error { return a.Refuse(false) }},
		{"unknown outcome", "operation_reconciliation_required", func(a tools.OperationAccess) error {
			if _, reason := a.Reserve(false); reason != "" {
				return errors.New(reason)
			}
			return nil
		}},
		{"failures", "operation_evaluation_exhausted", func(a tools.OperationAccess) error { return errors.Join(a.Failure(), a.Failure()) }},
		{"grant", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newBorrowTestStore(t, t.TempDir())
			before := authorizationTarget(t, "request", "worker", "v1", "server/send@old", "first")
			after := authorizationTarget(t, "request", "worker", "v1", "server/send@new", "second")
			ledger := operationLedger{store, before.Family}
			if tc.record == nil {
				change := TaskAuthorizationChange{ID: "one", Action: TaskGrant, issuer: operatorSetting}
				if err := store.RecordTaskAuthorization(t.Context(), before, change); err != nil {
					t.Fatal(err)
				}
			}
			access, reason := ledger.lookup(t.Context(), before.Operation)
			if reason != "" || access.Approved != (tc.record == nil) {
				t.Fatalf("before: reason=%q approved=%v", reason, access.Approved)
			}
			if tc.record != nil {
				if err := tc.record(access); err != nil {
					t.Fatal(err)
				}
			}
			if access, reason = ledger.lookup(t.Context(), after.Operation); reason != tc.reason || access.Approved {
				t.Fatalf("after: reason=%q approved=%v want=%q", reason, access.Approved, tc.reason)
			}
		})
	}
}
