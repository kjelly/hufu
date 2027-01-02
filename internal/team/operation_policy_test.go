package team

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"

	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/cost"
	"github.com/kjelly/hufu/internal/decisionrt/control"
	"github.com/kjelly/hufu/internal/toolpolicy"
	"github.com/kjelly/hufu/internal/tools"
)

func TestOperationPolicyManifest(t *testing.T) {
	for _, tc := range []struct {
		mode, want string
		invalid    bool
	}{
		{"", "", false}, {"off", "", false}, {"log_only", "log_only", false}, {"enforce", "enforce", false}, {"unknown", "", true},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			dir := t.TempDir()
			data := "name: example\n"
			if tc.mode != "" {
				data += "operation-policy: " + tc.mode + "\n"
			}
			if err := os.WriteFile(filepath.Join(dir, "team.yaml"), []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := parseTeamYML(dir, nil)
			if (err != nil) != tc.invalid || cfg.OperationPolicy != tc.want {
				t.Fatalf("mode=%q err=%v", cfg.OperationPolicy, err)
			}
		})
	}
}

func operationCoordinator(t *testing.T, workspace, mode string) *Coordinator {
	t.Helper()
	return newExecutionPolicySnapshotCoordinatorWithOptions(t, workspace, 2, 3, executionPolicySnapshotCoordinatorOptions{operationPolicy: mode, codexConfig: defaultExecutionPolicyCodexConfig()})
}

func TestOperationPolicyModes(t *testing.T) {
	const canary = "operation-canary"
	for _, mode := range []string{"off", "log_only", "enforce"} {
		t.Run(mode, func(t *testing.T) {
			c := operationCoordinator(t, t.TempDir(), mode)
			var observations []StatusEvent
			c.SetStatusReporter(func(e StatusEvent) {
				if e.Type == "operation_policy" {
					observations = append(observations, e)
				}
			})
			root := tools.SetToolsAllowed(t.Context(), []string{"view"})
			ctx, end, err := c.beginWorkflowInvocation(root, false)
			if err != nil {
				t.Fatal(err)
			}
			defer end()
			ctx = context.WithValue(ctx, tools.AgentNameKey, "worker")
			ctx = tools.SetToolsAllowed(ctx, []string{"write", "view"})
			// The child cannot expand its parent's ceiling under enforcement.
			for _, name := range []string{"write", "view"} {
				recorder := &recordingTool{name: name}
				gated := c.gatePolicyTools([]fantasy.AgentTool{recorder})[0]
				resp, err := gated.Run(ctx, fantasy.ToolCall{ID: canary, Name: name, Input: `{"path":"operation-canary"}`})
				deny := mode == "enforce" && name == "write"
				wantCalls := 1
				if deny {
					wantCalls = 0
				}
				if err != nil || resp.IsError != deny || recorder.calls != wantCalls {
					t.Fatalf("%s: %+v %v calls=%d", name, resp, err, recorder.calls)
				}
				if strings.Contains(resp.Content, canary) {
					t.Fatal("argument in tool response")
				}
			}
			events, err := c.eventStore.ReadEvents()
			if err != nil {
				t.Fatal(err)
			}
			var journal int
			for _, e := range events {
				if e.Type == string(EventTaskAuthorization) {
					journal++
				}
			}
			if mode == "enforce" && journal != 2 || mode != "enforce" && journal != 0 {
				t.Fatalf("authorization writes=%d", journal)
			}
			raw, err := json.Marshal([]any{observations, events})
			if err != nil || strings.Contains(string(raw), canary) {
				t.Fatal("canary in status or durable events", err)
			}
			if mode == "off" {
				if len(observations) != 0 {
					t.Fatal("off emitted observations")
				}
				return
			}
			if len(observations) != 4 {
				t.Fatalf("observations=%+v", observations)
			}
			for i, e := range observations {
				data := e.Data
				if data["layer"] != []string{"rules", "environment", "rules", "environment"}[i] || data["reason"] != []string{"allow", "operation_denied", "allow", "allow"}[i] || data["count"] != 1 || data["model_calls"] != 0 || data["mode"] != mode || data["version"] != "v2" || data["elapsed_ns"].(int64) < 0 || *data["cost_micros"].(*int64) != 0 {
					t.Fatalf("observation %d: %+v", i, data)
				}
			}
		})
	}
}

func TestOperationPolicyDrift(t *testing.T) {
	workspace := t.TempDir()
	first := operationCoordinator(t, workspace, "enforce")
	_, end, err := first.beginWorkflowInvocation(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	run := first.executionRunID
	createAdmittedTestTask(t, first, TaskDef{Agent: "worker", Goal: "read"})
	frozen, err := first.canonicalExecutionPolicySnapshot()
	if err != nil || frozen == nil || frozen.OperationPolicy != "enforce" || !validFullContentHash(frozen.OperationPolicyHash) {
		t.Fatal("missing frozen mode", err)
	}
	first.finalizePublicInvocationFailure(context.Canceled)
	end()
	source, err := ReadResumeSource(workspace, "", run)
	if err != nil {
		t.Fatal(err)
	}
	next := operationCoordinator(t, workspace, "log_only")
	if err := next.AuthorizeSessionRestore(source); err != nil {
		t.Fatal(err)
	}
	next.SetSessionData(source.Session)
	_, err = next.runRequest(WithSessionResume(t.Context()), "continue")
	if err == nil || !strings.Contains(err.Error(), "drift") {
		t.Fatalf("resume: %v", err)
	}
	fresh := operationCoordinator(t, t.TempDir(), "off")
	if fresh.ExecutionPolicySnapshot().OperationPolicy != "" {
		t.Fatal("off should keep the historical encoding")
	}
	_, finish, err := fresh.beginWorkflowInvocation(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	finish()
	if matches, err := first.executionPolicySnapshotMatchesCurrent(frozen); err != nil || !matches {
		t.Fatalf("original policy changed: %v", err)
	}
	first.session.Agents["worker"].Guard = []string{"changed"}
	if matches, err := first.executionPolicySnapshotMatchesCurrent(frozen); err != nil || matches {
		t.Fatalf("guard drift: %v", err)
	}
}

// Observation must not change how a refused resume is explained or classified.
func TestOperationPolicyShadowResumeRefusal(t *testing.T) {
	refuse := func(mode string) (string, bool) {
		workspace := t.TempDir()
		first := operationCoordinator(t, workspace, mode)
		_, end, err := first.beginWorkflowInvocation(t.Context(), false)
		if err != nil {
			t.Fatal(err)
		}
		if err := first.checkRunAdmission(); err != nil {
			t.Fatal(err)
		}
		run := first.executionRunID
		createAdmittedTestTask(t, first, TaskDef{Agent: "worker", Goal: "read"})
		first.finalizePublicInvocationFailure(context.Canceled)
		end()
		source, err := ReadResumeSource(workspace, "", run)
		if err != nil {
			t.Fatal(err)
		}
		next := newExecutionPolicySnapshotCoordinatorWithOptions(t, workspace, 1, 3, executionPolicySnapshotCoordinatorOptions{operationPolicy: mode, codexConfig: defaultExecutionPolicyCodexConfig()})
		if err := next.AuthorizeSessionRestore(source); err != nil {
			t.Fatal(err)
		}
		next.SetSessionData(source.Session)
		_, err = next.runRequest(WithSessionResume(t.Context()), "continue")
		if err == nil {
			t.Fatal("drifted resume was admitted")
		}
		var outcome *RunOutcomeError
		// The snapshot digests differ because the mode is part of the policy.
		message := regexp.MustCompile(`[0-9a-f]{64}`).ReplaceAllString(err.Error(), "digest")
		return message, errors.As(err, &outcome)
	}
	baseline, classified := refuse("off")
	if !strings.Contains(baseline, "resume refused") {
		t.Fatalf("baseline refusal=%q", baseline)
	}
	if got, same := refuse("log_only"); got != baseline || same != classified {
		t.Fatalf("log_only refusal=%q classified=%t, want %q %t", got, same, baseline, classified)
	}
}

func TestOperationPolicyReviewAccounting(t *testing.T) {
	for _, mode := range []string{"off", "log_only", "enforce"} {
		t.Run(mode, func(t *testing.T) {
			const canary = "guard-canary"
			c := operationCoordinator(t, t.TempDir(), mode)
			var trace []StatusEvent
			c.SetStatusReporter(func(e StatusEvent) {
				if e.Type == "operation_policy" {
					trace = append(trace, e)
				}
			})
			ctx, end, err := c.beginWorkflowInvocation(t.Context(), false)
			if err != nil {
				t.Fatal(err)
			}
			defer end()
			c.costManager = newProviderAdmissionCostManager(t, "ollama/gpt", cost.UnknownPriceDeny)
			inner := &costAdmissionLanguageModel{usage: fantasy.Usage{InputTokens: 17, OutputTokens: 3, TotalTokens: 20}, finish: fantasy.FinishReasonStop}
			provider := agent.NewAdmittedLanguageModelWithContext("ollama/gpt", inner, c.providerAdmission(), providerAdmissionTestContext(t, "ollama/gpt"))
			tool := tools.NewViewTool()
			tools.SetGuardReviewer([]fantasy.AgentTool{tool}, func(review context.Context, _, _ string, _ []string) (bool, string, error) {
				call := fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("review")}, MaxOutputTokens: new(int64(32))}
				if _, err := provider.Generate(review, call); err != nil {
					t.Fatal(err)
				}
				if mode == "enforce" {
					if _, err := provider.Generate(review, call); err == nil {
						t.Fatal("unbounded reviewer")
					}
				}
				return false, canary, errors.New(canary)
			})
			ctx = context.WithValue(ctx, tools.AgentNameKey, "worker")
			ctx = tools.SetToolsAllowed(ctx, []string{"view"})
			for i, rule := range []string{"deny_tool_input_regex: guard-canary", "review input"} {
				call := fantasy.ToolCall{Name: "view", Input: `{"file_path":"guard-canary"}`}
				if i == 1 {
					call.Input = `{"file_path":"another-guard-canary"}`
				}
				resp, err := tool.Run(context.WithValue(ctx, tools.GuardRulesKey, []string{rule}), call)
				if err != nil || !resp.IsError || inner.calls != i || mode == "enforce" && strings.Contains(resp.Content, canary) {
					t.Fatalf("review %d: %+v err=%v calls=%d", i, resp, err, inner.calls)
				}
			}
			c.finalizePublicInvocationFailure(context.Canceled)
			events, err := c.eventStore.ReadEvents()
			if err != nil {
				t.Fatal(err)
			}
			var report *RunReport
			for _, event := range events {
				if event.Type == "run_finished" {
					report, err = LoadRunReport(t.Context(), c.session.Workspace, event.ID)
					if err != nil {
						t.Fatal(err)
					}
				}
				if mode != "enforce" && event.Type == string(EventTaskAuthorization) {
					t.Fatal("baseline guard altered the operation ledger")
				}
			}
			if report == nil {
				t.Fatal("missing terminal report")
			}
			raw, err := json.Marshal([]any{trace, events, report})
			if err != nil || strings.Contains(string(raw), canary) {
				t.Fatal("canary escaped in trace or journal", err)
			}
			if mode == "off" {
				if len(trace) != 0 {
					t.Fatal("unexpected trace")
				}
				return
			}
			if len(trace) < 4 {
				t.Fatalf("trace=%+v", trace)
			}
			last := trace[len(trace)-1].Data
			if last["layer"] != "semantic" || last["reason"] != "review_error" || last["model_calls"] != 1 || last["cost_micros"].(*int64) == nil || *last["cost_micros"].(*int64) != 23 {
				t.Fatalf("review accounting: %s", trace[len(trace)-1].Message)
			}
		})
	}
}

func TestOperationPolicyShadowBusyLedger(t *testing.T) {
	c := operationCoordinator(t, t.TempDir(), "log_only")
	var reason string
	c.SetStatusReporter(func(e StatusEvent) {
		if e.Type == "operation_policy" && e.Data["layer"] == "environment" {
			reason = e.Data["reason"].(string)
		}
	})
	ctx, end, err := c.beginWorkflowInvocation(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	ctx = context.WithValue(ctx, tools.AgentNameKey, "worker")
	ctx = tools.SetToolsAllowed(ctx, []string{"view"})
	recorder := &recordingTool{name: "view"}
	// Hold the ledger throughout the observation. A blocking lookup would
	// consume the entire call deadline.
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	c.eventStore.lock()
	defer c.eventStore.release()
	tools.ObserveToolOperation(ctx, recorder, fantasy.ToolCall{Name: "view", Input: "{}"})
	if ctx.Err() != nil || reason != "operation_state_busy" {
		t.Fatalf("shadow reason=%q, deadline=%v", reason, ctx.Err())
	}
}

func TestOperationPolicyShadowMCP(t *testing.T) {
	fake := newMCPActionFake(collectDebugTool("v1"))
	c, events, _ := newMCPCatalogActionRuntime(t, fake, true)
	var observations []tools.OperationObservation
	var scope toolpolicy.Scope
	policy := operationTestPolicy(func(op toolpolicy.Operation) toolpolicy.Decision { scope = op.Scope(); return toolpolicy.Allow })
	ctx := tools.WithOperationMonitoring(t.Context(), policy, false, func(o tools.OperationObservation) { observations = append(observations, o) })
	ctx = c.withOperationLedger(ctx, operationLedger{events, c.executionRunID})
	task, item := addCatalogActionTodo(c, mcpCatalogActionTask(`{"service":"api"}`))
	if _, err := c.executeRuntimeAction(ctx, task, item.ID); err != nil {
		t.Fatal(err)
	}
	if fake.calls.Load() != 1 || scope.Subject != task.Agent || !slices.Equal(scope.Capabilities, []string{task.Action.Capability}) || len(observations) != 2 || observations[1].Reason != "allow" {
		t.Fatalf("calls=%d subject=%q capabilities=%v observations=%+v", fake.calls.Load(), scope.Subject, scope.Capabilities, observations)
	}
}

func TestOperationPolicySystemOneReplay(t *testing.T) {
	server := newControlModelServer(t, 200, controlChoice("o", 1, 0.99))
	c, generator := newControlTestCoordinator(t, control.GuardReviewer, control.ModeActive, server.URL+"/v1/systemone", "")
	tool := tools.NewViewTool()
	tools.SetGuardReviewer([]fantasy.AgentTool{tool}, c.reviewGuardCall)
	var reviews []tools.OperationObservation
	policy := operationTestPolicy(func(toolpolicy.Operation) toolpolicy.Decision { return toolpolicy.Allow })
	ctx := tools.WithOperationMonitoring(t.Context(), policy, false, func(o tools.OperationObservation) {
		if o.Layer == "semantic" {
			reviews = append(reviews, o)
		}
	})
	ctx = tools.SetToolsAllowed(ctx, []string{"view"})
	ctx = context.WithValue(ctx, tools.GuardRulesKey, []string{"review input"})
	for range 2 {
		resp, err := tool.Run(ctx, fantasy.ToolCall{Name: "view", Input: `{"file_path":"file"}`})
		if err != nil || !resp.IsError {
			t.Fatalf("guard response=%+v err=%v", resp, err)
		}
	}
	if server.calls.Load() != 1 || generator.calls.Load() != 0 || len(reviews) != 2 || reviews[0].ModelCalls != 1 || reviews[0].CostMicros != nil || reviews[1].ModelCalls != 0 || reviews[1].CostMicros == nil || *reviews[1].CostMicros != 0 {
		t.Fatalf("server=%d sidecar=%d observations=%+v", server.calls.Load(), generator.calls.Load(), reviews)
	}
}
