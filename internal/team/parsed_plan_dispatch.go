package team

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"charm.land/fantasy"

	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/tools"
)

const parsedPlanParserTask = "parsed-plan"
const parsedPlanMaxAttempts = 3

var parsedPlanStepID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

type parsedPlanStep struct {
	ID          string   `json:"id"`
	Description string   `json:"description"`
	DependsOn   []string `json:"depends_on"`
	Criteria    string   `json:"done_criteria"`
}

type parsedPlan struct {
	Steps         []parsedPlanStep `json:"steps"`
	Clarification string           `json:"clarification"`
	Options       []string         `json:"options"`
}

type parsedPlanDiagnostic struct {
	Reason, Question string
	Options          []string
	Answers          []parsedPlanAnswer
}

type parsedPlanAnswer struct {
	Question string `json:"question"`
	Answer   string `json:"answer"`
}

type parsedPlanRequest struct {
	Action string   `json:"action"`
	Steps  []string `json:"steps"`
}

type admittedParsedPlan struct {
	sourceID string
	steps    []parsedPlanStep
	items    map[string]*TodoItem
}

func (c *Coordinator) planDispatchPolicy() *agent.PlanDispatchPolicy {
	if c.session == nil {
		return nil
	}
	return c.session.Config.Delegation.PlanDispatch
}

func planDispatchToolInfo() fantasy.ToolInfo {
	return fantasy.ToolInfo{
		Name: "agent", Description: "Parse the user plan, execute eligible saved step IDs, or verify saved executor results. Runtime supplies all steps, dependencies, and verification criteria.",
		Parameters: map[string]any{
			"action": map[string]any{"type": "string", "enum": []string{"parse", "execute", "verify"}},
			"steps":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Step IDs to execute or verify. Omit when parsing."},
		},
		Required: []string{"action"},
	}
}

func (c *Coordinator) compilePlanDispatch(ctx context.Context, input string) ([]TaskDef, error) {
	var req parsedPlanRequest
	if _, err := decodeUniqueJSON([]byte(input)); err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewBufferString(input))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		return nil, err
	}
	policy := c.planDispatchPolicy()
	plan, diagnostic, err := c.loadParsedPlan(ctx, policy)
	if err != nil {
		return nil, err
	}
	switch req.Action {
	case "parse":
		if len(req.Steps) != 0 {
			return nil, fmt.Errorf("parse does not accept step IDs")
		}
		if plan != nil {
			return nil, fmt.Errorf("the accepted plan is immutable; use its saved step IDs")
		}
		goal := "Extract the typed steps from the original user request. Report ambiguities before any steps can be executed."
		if diagnostic.Question != "" {
			answer, err := c.askParsedPlanClarification(ctx, diagnostic)
			if err != nil {
				return nil, err
			}
			diagnostic.Answers = append(diagnostic.Answers, parsedPlanAnswer{Question: diagnostic.Question, Answer: answer})
		} else if diagnostic.Reason != "" {
			goal += "\nCorrect the previous validation failure: " + diagnostic.Reason
		}
		// Constraints on a parser occurrence are runtime-authored JSON. Keep
		// the complete clarification history so the next parse or resume
		// receives every user answer alongside the original request.
		answers, err := json.Marshal(diagnostic.Answers)
		if err != nil {
			return nil, err
		}
		return []TaskDef{{ID: parsedPlanParserTask, Agent: policy.Parser, Goal: goal, Constraints: string(answers), Execution: ExecutionContract{RequiresResult: true}}}, nil
	case "execute", "verify":
		if len(req.Steps) == 0 {
			return nil, fmt.Errorf("%s requires step IDs", req.Action)
		}
		if plan == nil {
			return nil, fmt.Errorf("no validated plan: %s", firstNonEmpty(diagnostic.Question, diagnostic.Reason, "parse the user plan first"))
		}
		return plan.compile(req, policy)
	default:
		return nil, fmt.Errorf("action must be parse, execute, or verify")
	}
}

func (c *Coordinator) askParsedPlanClarification(ctx context.Context, diagnostic parsedPlanDiagnostic) (string, error) {
	options := make([]map[string]string, 0, len(diagnostic.Options))
	for _, option := range diagnostic.Options {
		options = append(options, map[string]string{"label": option, "value": option})
	}
	args, err := json.Marshal(map[string]any{"question": diagnostic.Question, "options": options})
	if err != nil {
		return "", err
	}
	tool := c.gatePolicyTools([]fantasy.AgentTool{tools.NewAskUserTool()})[0]
	response, err := tool.Run(tools.RequireExplicitAskUser(ctx), fantasy.ToolCall{ID: "clarify-parsed-plan", Name: "ask_user", Input: string(args)})
	if err != nil {
		return "", err
	}
	var answer tools.AskUserResponse
	if response.IsError || json.Unmarshal([]byte(response.Content), &answer) != nil || answer.Cancelled || answer.Declined {
		return "", fmt.Errorf("plan clarification unanswered: %s", diagnostic.Question)
	}
	if len(options) == 0 && strings.TrimSpace(answer.Free) != "" {
		return answer.Free, nil
	}
	if len(answer.Answers) == 1 && slices.Contains(diagnostic.Options, answer.Answers[0]) {
		return answer.Answers[0], nil
	}
	return "", fmt.Errorf("plan clarification unanswered: %s", diagnostic.Question)
}

func (c *Coordinator) loadParsedPlan(ctx context.Context, policy *agent.PlanDispatchPolicy) (*admittedParsedPlan, parsedPlanDiagnostic, error) {
	var diagnostic parsedPlanDiagnostic
	items := make(map[string]*TodoItem)
	var source *TodoItem
	var steps []parsedPlanStep
	for _, item := range c.taskTracker.TodoList().Items() {
		if item.PlanTaskID == "" {
			continue
		}
		if item.PlanTaskID != parsedPlanParserTask {
			if !strings.HasPrefix(item.PlanTaskID, parsedPlanParserTask+"/") {
				continue
			}
			if successfulPlanTask(item) && item.Agent == policy.Verifier {
				if err := c.validateAcceptedDependencyPayloadWithContext(ctx, item); err != nil {
					return nil, parsedPlanDiagnostic{}, fmt.Errorf("validate saved step verification: %w", err)
				}
			}
			if _, duplicate := items[item.PlanTaskID]; duplicate {
				return nil, parsedPlanDiagnostic{}, fmt.Errorf("duplicate saved plan occurrence %q", item.PlanTaskID)
			}
			items[item.PlanTaskID] = item
			continue
		}
		if item.Agent != policy.Parser {
			continue
		}
		if item.Constraints != "" {
			if err := decodeSingleJSON([]byte(item.Constraints), &diagnostic.Answers); err != nil {
				return nil, parsedPlanDiagnostic{}, fmt.Errorf("decode prior user clarifications: %w", err)
			}
		}
		if !successfulPlanTask(item) || item.TypedResult.StructuredPayload == nil {
			continue
		}
		if err := c.validateAcceptedDependencyPayloadWithContext(ctx, item); err != nil {
			return nil, parsedPlanDiagnostic{}, fmt.Errorf("validate saved plan source: %w", err)
		}
		var parsed parsedPlan
		if err := decodeSingleJSON(item.TypedResult.StructuredPayload.Value, &parsed); err != nil {
			return nil, parsedPlanDiagnostic{}, fmt.Errorf("decode saved plan: %w", err)
		}
		if parsed.Clarification != "" {
			diagnostic.Question, diagnostic.Options, diagnostic.Reason = parsed.Clarification, parsed.Options, ""
			continue
		}
		if err := validateParsedPlan(parsed.Steps); err != nil {
			diagnostic.Question, diagnostic.Options, diagnostic.Reason = "", nil, err.Error()
			continue
		}
		if source != nil {
			return nil, parsedPlanDiagnostic{}, fmt.Errorf("more than one validated plan is present")
		}
		source, steps = item, parsed.Steps
	}
	if source == nil {
		return nil, diagnostic, nil
	}
	return &admittedParsedPlan{sourceID: source.ID, steps: steps, items: items}, parsedPlanDiagnostic{}, nil
}

func validateParsedPlan(steps []parsedPlanStep) error {
	if len(steps) == 0 || len(steps) > 50 {
		return fmt.Errorf("plan must contain between 1 and 50 steps")
	}
	indices := make(map[string]int, len(steps))
	tasks := make([]TaskDef, len(steps))
	for i, step := range steps {
		if !parsedPlanStepID.MatchString(step.ID) || strings.TrimSpace(step.Description) == "" || strings.TrimSpace(step.Criteria) == "" {
			return fmt.Errorf("plan step %d requires a stable ID, description, and acceptance criteria", i+1)
		}
		if _, exists := indices[step.ID]; exists {
			return fmt.Errorf("duplicate plan step ID %q", step.ID)
		}
		indices[step.ID] = i
	}
	for i, step := range steps {
		for _, dependency := range step.DependsOn {
			index, ok := indices[dependency]
			if !ok || slices.Contains(tasks[i].DependsOn, index) {
				return fmt.Errorf("step %q has unknown or duplicate dependency %q", step.ID, dependency)
			}
			tasks[i].DependsOn = append(tasks[i].DependsOn, index)
		}
	}
	if index, cyclic := planCycle(tasks); cyclic {
		return fmt.Errorf("plan has a dependency cycle at %q", steps[index].ID)
	}
	return nil
}

func (p *admittedParsedPlan) attemptID(action, step string, attempt int) string {
	return fmt.Sprintf("parsed-plan/%s/%s/%s/%d", p.sourceID, step, action, attempt)
}

func successfulPlanTask(item *TodoItem) bool {
	return item != nil && item.Status == TaskDone && item.TypedResult != nil && item.TypedResult.Status == TaskResultStatusSuccess
}

func planVerdict(item *TodoItem) string {
	if !successfulPlanTask(item) || item.TypedResult.StructuredPayload == nil {
		return ""
	}
	var verdict struct {
		Verdict string `json:"verdict"`
	}
	if err := json.Unmarshal(item.TypedResult.StructuredPayload.Value, &verdict); err != nil {
		return ""
	}
	return verdict.Verdict
}

func (p *admittedParsedPlan) verification(step string, attempt int) *TodoItem {
	executor := p.items[p.attemptID("execute", step, attempt)]
	verifier := p.items[p.attemptID("verify", step, attempt)]
	if successfulPlanTask(executor) && verifier != nil && slices.Equal(verifier.EvidenceFrom, []string{executor.ID}) {
		return verifier
	}
	return nil
}

func (p *admittedParsedPlan) passed(step string) bool {
	for attempt := 1; attempt <= parsedPlanMaxAttempts; attempt++ {
		if planVerdict(p.verification(step, attempt)) == "pass" {
			return true
		}
	}
	return false
}

func (p *admittedParsedPlan) compile(req parsedPlanRequest, policy *agent.PlanDispatchPolicy) ([]TaskDef, error) {
	tasks := make([]TaskDef, 0, len(req.Steps))
	seen := make(map[string]bool, len(req.Steps))
	for _, id := range req.Steps {
		i := slices.IndexFunc(p.steps, func(step parsedPlanStep) bool { return step.ID == id })
		if i < 0 || seen[id] {
			return nil, fmt.Errorf("unknown or duplicate step ID %q", id)
		}
		seen[id] = true
		step := p.steps[i]
		for _, dependency := range step.DependsOn {
			if !p.passed(dependency) {
				return nil, fmt.Errorf("step %q is waiting for verified dependency %q", id, dependency)
			}
		}
		task, err := p.compileStep(req.Action, step, policy)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, task)
	}
	return tasks, nil
}

func (p *admittedParsedPlan) compileStep(action string, step parsedPlanStep, policy *agent.PlanDispatchPolicy) (TaskDef, error) {
	data, err := json.Marshal(step)
	if err != nil {
		return TaskDef{}, err
	}
	if p.passed(step.ID) {
		return TaskDef{}, fmt.Errorf("step %q is already verified", step.ID)
	}
	task := TaskDef{Goal: "Apply only this saved plan step:\n" + string(data), Execution: ExecutionContract{RequiresResult: true}, Recovery: RecoveryNever}
	for attempt := 1; attempt <= parsedPlanMaxAttempts; attempt++ {
		execID := p.attemptID("execute", step.ID, attempt)
		verifyID := p.attemptID("verify", step.ID, attempt)
		executor, verifier := p.items[execID], p.items[verifyID]
		switch action {
		case "execute":
			if executor == nil {
				task.ID, task.Agent = execID, policy.Executor
				if attempt > 1 {
					prior := p.verification(step.ID, attempt-1)
					task.EvidenceFrom = []string{prior.ID}
					task.Constraints = "Repair this step using the bound verification deviation. The original criteria still apply."
				}
				return task, nil
			}
			if planVerdict(p.verification(step.ID, attempt)) != "deviation" {
				return TaskDef{}, fmt.Errorf("step %q already has attempt %d; it needs verification or a user decision", step.ID, attempt)
			}
		case "verify":
			if planVerdict(p.verification(step.ID, attempt)) == "deviation" {
				continue
			}
			if !successfulPlanTask(executor) || verifier != nil {
				return TaskDef{}, fmt.Errorf("step %q has no successful unverified executor result", step.ID)
			}
			task.ID, task.Agent = verifyID, policy.Verifier
			task.Goal = "Verify only this saved plan step against the bound executor result. Do not execute it:\n" + string(data)
			task.EvidenceFrom = []string{executor.ID}
			task.Execution.RequiresEvidence = true
			return task, nil
		}
	}
	return TaskDef{}, fmt.Errorf("step %q has exhausted its two deviation retries", step.ID)
}

func (c *Coordinator) requireNewPlanSession(ctx context.Context) error {
	policy := c.planDispatchPolicy()
	resume, _ := ctx.Value(sessionResumeKey{}).(bool)
	if policy == nil || resume {
		return nil
	}
	plan, _, err := c.loadParsedPlan(ctx, policy)
	if err != nil {
		return err
	}
	if plan != nil && !slices.ContainsFunc(plan.steps, func(step parsedPlanStep) bool { return !plan.passed(step.ID) }) {
		return fmt.Errorf("the saved plan is complete; start a new session for a new plan")
	}
	return nil
}

func (c *Coordinator) eofUnresolvedTasks(ctx context.Context, items []*TodoItem) []TaskReference {
	tasks := toTaskReferences(items)
	if ctx.Err() != nil {
		return tasks
	}
	steps, err := c.unresolvedPlanSteps(ctx)
	if err != nil {
		steps = []TaskReference{{ID: parsedPlanParserTask, Status: string(TaskBlocked), Error: err.Error()}}
	}
	return append(tasks, steps...)
}

func (c *Coordinator) unresolvedPlanSteps(ctx context.Context) ([]TaskReference, error) {
	policy := c.planDispatchPolicy()
	if policy == nil {
		return nil, nil
	}
	plan, diagnostic, err := c.loadParsedPlan(ctx, policy)
	if err != nil {
		return nil, err
	}
	if plan == nil {
		reason := firstNonEmpty(diagnostic.Question, diagnostic.Reason, "the user plan has not been validated")
		return []TaskReference{{ID: parsedPlanParserTask, Desc: "Validate the user plan", Status: string(TaskBlocked), Error: reason}}, nil
	}
	var unresolved []TaskReference
	for _, step := range plan.steps {
		if !plan.passed(step.ID) {
			unresolved = append(unresolved, TaskReference{ID: step.ID, Desc: step.Description, Status: string(TaskBlocked), Error: "plan step has no passing verification"})
		}
	}
	return unresolved, nil
}

func formatPlanStepReferences(refs []TaskReference) string {
	ids := make([]string, len(refs))
	for i, ref := range refs {
		ids[i] = ref.ID
	}
	return strings.Join(ids, ", ")
}
