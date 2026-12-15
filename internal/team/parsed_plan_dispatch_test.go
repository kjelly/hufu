package team

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"charm.land/fantasy"

	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/tools"
)

func TestValidateParsedPlan(t *testing.T) {
	step := parsedPlanStep{ID: "a", Description: "read a file", Criteria: "file is inspected"}
	for _, tc := range []struct {
		name  string
		steps []parsedPlanStep
		want  string
	}{
		{name: "independent steps", steps: []parsedPlanStep{step, {ID: "b", Description: "read", Criteria: "read"}}},
		{name: "duplicate", steps: []parsedPlanStep{step, step}, want: "duplicate plan step"},
		{name: "unknown edge", steps: []parsedPlanStep{step, {ID: "b", Description: "read", Criteria: "read", DependsOn: []string{"c"}}}, want: "unknown"},
		{name: "cycle", steps: []parsedPlanStep{{ID: "a", Description: "read", Criteria: "read", DependsOn: []string{"b"}}, {ID: "b", Description: "read", Criteria: "read", DependsOn: []string{"a"}}}, want: "cycle"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateParsedPlan(tc.steps)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("validate = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestParsedPlanDispatchUsesSavedCriteriaAndExactAttempt(t *testing.T) {
	policy := &agent.PlanDispatchPolicy{Parser: "parser", Executor: "executor", Verifier: "verifier"}
	p := &admittedParsedPlan{
		sourceID: "parse-result",
		steps: []parsedPlanStep{
			{ID: "a", Description: "make a change", Criteria: "file A exists"},
			{ID: "b", Description: "inspect A", Criteria: "result reports A", DependsOn: []string{"a"}},
			{ID: "c", Description: "read another file", Criteria: "file C read"},
		},
		items: make(map[string]*TodoItem),
	}
	compile := func(action string, steps ...string) []TaskDef {
		t.Helper()
		got, err := p.compile(parsedPlanRequest{Action: action, Steps: steps}, policy)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	finish := func(task TaskDef, id, verdict string) {
		t.Helper()
		result := &TaskResult{Status: TaskResultStatusSuccess}
		if verdict != "" {
			raw, err := json.Marshal(map[string]string{"verdict": verdict})
			if err != nil {
				t.Fatal(err)
			}
			result.StructuredPayload = &ResultPayload{Value: raw}
		}
		p.items[task.ID] = &TodoItem{ID: id, Agent: task.Agent, Status: TaskDone, EvidenceFrom: task.EvidenceFrom, TypedResult: result}
	}
	parallel := compile("execute", "a", "c")
	if len(parallel) != 2 || parallel[0].Goal == parallel[1].Goal {
		t.Fatalf("independent batch = %+v", parallel)
	}
	if _, err := p.compile(parsedPlanRequest{Action: "execute", Steps: []string{"a", "b"}}, policy); err == nil {
		t.Fatal("accepted dependent step without passing verification")
	}
	finish(parallel[0], "exec-a1", "")
	verify := compile("verify", "a")[0]
	if !slices.Equal(verify.EvidenceFrom, []string{"exec-a1"}) {
		t.Fatalf("verifier sources = %v", verify.EvidenceFrom)
	}
	finish(verify, "check-a1", "deviation")
	retry := compile("execute", "a")[0]
	if retry.Goal != parallel[0].Goal || !slices.Equal(retry.EvidenceFrom, []string{"check-a1"}) {
		t.Fatalf("retry changed the step or lost deviation: %+v", retry)
	}
	finish(retry, "exec-a2", "")
	secondCheck := compile("verify", "a")[0]
	finish(secondCheck, "check-a2", "pass")
	p.items[secondCheck.ID].EvidenceFrom = []string{"exec-a1"}
	if p.passed("a") {
		t.Fatal("accepted verification of the wrong attempt")
	}
	p.items[secondCheck.ID].EvidenceFrom = []string{"exec-a2"}
	replayed := &admittedParsedPlan{sourceID: p.sourceID, steps: p.steps, items: p.items}
	if !replayed.passed("a") || len(compile("execute", "b")) != 1 {
		t.Fatal("saved PASS did not unlock dependent work")
	}
	if _, err := replayed.compile(parsedPlanRequest{Action: "execute", Steps: []string{"a"}}, policy); err == nil {
		t.Fatal("accepted redispatch of a passed step")
	}
}

func TestParsedPlanDispatchRunsEveryBoundRetryThroughAgentTool(t *testing.T) {
	session, err := LoadTeam(filepath.Join(bundledTeamsDir(t), "operator"), nil, nil, DefaultProviderRegistry)
	if err != nil {
		t.Fatal(err)
	}
	c := newTestCoordinator(t, withMaxRetries(0))
	session.Workspace = c.session.Workspace
	c.session = session
	c.delegatedTasks = make(map[string]int)
	var questions []string
	tools.SetOnAskUserTUI(func(_ context.Context, question, _ string, _ []tools.AskUserTUIOption, _ bool) (string, bool) {
		questions = append(questions, question)
		switch question {
		case "Which file?":
			return `{"answers":["A"]}`, true
		case "Which mode?":
			return `{"answers":["read"]}`, true
		default:
			t.Errorf("unexpected question %q", question)
			return "", false
		}
	})
	t.Cleanup(func() { tools.SetOnAskUserTUI(nil) })
	c.workerAgentOverride = scriptWorker(scriptedTurn{stream: func(ctx context.Context, _ fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		id, _ := ctx.Value(todoIDKey{}).(string)
		item := c.todoItemByID(id)
		var body string
		switch item.Agent {
		case "plan-parser":
			var answers []parsedPlanAnswer
			if err := json.Unmarshal([]byte(item.Constraints), &answers); err != nil {
				return nil, err
			}
			switch len(answers) {
			case 0:
				body = `{"status":"success","summary":"Which file?","structured_payload":{"steps":[],"clarification":"Which file?","options":["A","B"]}}`
			case 1:
				body = `{"status":"success","summary":"Which mode?","structured_payload":{"steps":[],"clarification":"Which mode?","options":["read","write"]}}`
			case 2:
				if answers[0].Answer != "A" || answers[1].Answer != "read" {
					return nil, fmt.Errorf("wrong clarification history: %+v", answers)
				}
				body = `{"status":"success","summary":"step a","structured_payload":{"steps":[{"id":"a","description":"read A","depends_on":[],"done_criteria":"report file A"}],"clarification":"","options":[]}}`
			default:
				return nil, fmt.Errorf("unexpected clarification history: %+v", answers)
			}
		case "executor":
			body = `{"status":"success","summary":"file A reported"}`
		case "verifier":
			if !strings.HasPrefix(item.Goal, "Verify only") || len(item.EvidenceFrom) != 1 {
				return nil, fmt.Errorf("invalid verification binding: %+v", item)
			}
			body = `{"status":"success","summary":"criteria not yet proven","structured_payload":{"verdict":"deviation"}}`
			if strings.HasSuffix(item.PlanTaskID, "/3") {
				body = `{"status":"success","summary":"criteria proven","structured_payload":{"verdict":"pass"}}`
			}
		default:
			return nil, fmt.Errorf("unexpected worker %s", item.Agent)
		}
		ctx = tools.SetToolsAllowed(ctx, []string{submitResultToolName})
		response, err := (&submitResultTool{coordinator: c, todoID: id}).Run(ctx, fantasy.ToolCall{ID: "fixture-result", Name: submitResultToolName, Input: body})
		if err != nil || response.IsError {
			return nil, fmt.Errorf("submit %s: %s (%v)", item.Agent, response.Content, err)
		}
		return textAgentResult("submitted"), nil
	}})
	tool := &runAgentsTool{coordinator: c}
	fire := func(input string) {
		t.Helper()
		response, err := tool.Run(t.Context(), fantasy.ToolCall{Input: input})
		if err != nil || response.IsError {
			t.Fatalf("agent(%s): %s (%v)", input, response.Content, err)
		}
	}
	for range 3 {
		fire(`{"action":"parse"}`)
	}
	if !slices.Equal(questions, []string{"Which file?", "Which mode?"}) {
		t.Fatalf("questions = %v", questions)
	}
	if c.canDeterministicallyFinishCompletedTasks(t.Context()) {
		t.Fatal("accepted EOF completion after only parsing")
	}
	for range 3 {
		fire(`{"action":"execute","steps":["a"]}`)
		fire(`{"action":"verify","steps":["a"]}`)
	}
	if !c.canDeterministicallyFinishCompletedTasks(t.Context()) {
		t.Fatal("final PASS did not complete the saved plan")
	}
}
