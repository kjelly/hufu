package team

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

// firstRequestWorkflowSection returns the Runtime Workflow section of the
// system prompt as the next coordinator request carries it.
func firstRequestWorkflowSection(t *testing.T, c *Coordinator) string {
	t.Helper()
	section := prWorkflowSection(c.refreshWorkflowPrompt(c.BuildOrchestratorPrompt()))
	if section == "" {
		t.Fatal("system prompt has no Runtime Workflow section")
	}
	return section
}

func prWorkflowSection(prompt string) string {
	_, sections := splitCoordinatorPromptSections(prompt)
	for _, section := range sections {
		if strings.EqualFold(section.heading, "runtime workflow") {
			return section.body
		}
	}
	return ""
}

// Check the current provider request, excluding previous tool results and
// the team's static table of all future steps.
func assertPRDispatchCandidate(t *testing.T, messages json.RawMessage, want string) {
	t.Helper()
	var history []struct{ Role, Content string }
	if err := json.Unmarshal(messages, &history); err != nil {
		t.Errorf("decode coordinator messages: %v", err)
		return
	}
	for _, message := range history {
		if message.Role == "system" {
			guide := prWorkflowSection(message.Content)
			if want == "" {
				if !strings.Contains(guide, "Current runtime-owned phase: `FAILED`") || strings.Contains(guide, "contract_id=") {
					t.Errorf("expected failed workflow with no dispatch candidates: %s", guide)
				}
				return
			}
			if strings.Count(guide, "contract_id=") != 1 || !strings.Contains(guide, `contract_id="`+want+`"`) {
				t.Errorf("expected only %s in coordinator workflow: %s", want, guide)
			}
			return
		}
	}
	t.Error("coordinator request has no system message")
}

func prTodoCount(c *Coordinator) int {
	return len(c.taskTracker.TodoList().Items())
}

// The review order is fetch-pr, every analyze-pr part, then prepare-discovery.
// Each request names only the step that is due, starting with the first one,
// which no agent tool result precedes.
func TestHufuPRCoordinatorRequestNamesOnlyTheDueStep(t *testing.T) {
	w := startCondenseWorkflow(t)
	c := w.c
	if phase := c.phaseWorkflow.State(); phase != PhasePrepare {
		t.Fatalf("fresh run starts in %s", phase)
	}
	// The tool cannot carry the order: it offers every contract in every phase.
	items := (&runAgentsTool{coordinator: c}).Info().Parameters["tasks"].(map[string]any)["items"].(map[string]any)
	offered := items["properties"].(map[string]any)["contract_id"].(map[string]any)["enum"].([]string)
	for _, id := range []string{"fetch-pr", "analyze-pr", "prepare-discovery", "prepare-followup"} {
		if !slices.Contains(offered, id) {
			t.Fatalf("agent tool offers %v, without %s", offered, id)
		}
	}

	const required = "Required batch together: "
	// label is how the guide introduces the step: prepare-discovery is declared
	// optional, so the guide lists it as the one candidate ahead of the rest.
	due := func(step, agent, label string) {
		t.Helper()
		section := firstRequestWorkflowSection(t, c)
		if !strings.Contains(section, label+`contract_id="`+step+`" agent="`+agent+`"`) {
			t.Errorf("request before %s does not name it as the due batch:\n%s", step, section)
		}
		if got := strings.Count(section, "contract_id="); got != 1 {
			t.Errorf("request before %s names %d contracts:\n%s", step, got, section)
		}
	}
	due("fetch-pr", "reviewer", required)
	if err := w.dispatch("fetch-pr"); err != nil {
		t.Fatal(err)
	}
	if c.coordinatorPolicyRepairsAttempt.Load() != 0 {
		t.Fatal("the first dispatch needed a policy repair")
	}
	due("analyze-pr", "reviewer", required)
	if err := w.dispatch("analyze-pr"); err != nil {
		t.Fatal(err)
	}
	if parts := len(w.acceptedParts(t)); parts < 2 {
		t.Fatalf("the review has %d accepted parts; the fixture should span several", parts)
	}
	const optional = "Optional batch (dispatch all members together): "
	due("prepare-discovery", "reviewer", optional)
	if err := w.dispatch("prepare-discovery"); err != nil {
		t.Fatal(err)
	}
	due("integrate-pr", "integrator", optional)
	if err := w.dispatch("integrate-pr"); err != nil {
		t.Fatal(err)
	}
	due("prepare-followup", "reviewer", optional)
	if c.coordinatorPolicyRepairsAttempt.Load() != 0 {
		t.Fatal("the ordered path needed a policy repair")
	}
}

// A request for a later step, alone or beside the due one, is refused before
// any task exists or GitHub is read. The accepted steps are not repeated.
func TestHufuPRRejectsStepsAheadOfTheDueOne(t *testing.T) {
	w := startCondenseWorkflow(t)
	c := w.c
	reviewer := func(ids ...string) []TaskDef {
		tasks := make([]TaskDef, len(ids))
		for i, id := range ids {
			tasks[i] = TaskDef{Agent: "reviewer", ContractID: id, Goal: id}
		}
		return tasks
	}
	rejected := func(when string, ids ...string) {
		t.Helper()
		todos, calls := prTodoCount(c), githubCalls(t, w.logPath)
		_, err := c.ExecuteTasks(w.ctx, reviewer(ids...))
		var violation *delegationPolicyViolation
		if !errors.As(err, &violation) {
			t.Fatalf("%s: %v was not refused as a delegation policy violation: %v", when, ids, err)
		}
		if slices.Contains(ids, "prepare-followup") {
			prompt, exhausted := c.coordinatorPolicyRepairPrompt(violation)
			if exhausted || !strings.Contains(prompt, c.dispatchGuide()) || strings.Contains(c.dispatchGuide(), `contract_id="prepare-followup"`) {
				t.Errorf("%s: repair lacks the current dispatch guide", when)
			}
		}
		if got := prTodoCount(c); got != todos {
			t.Errorf("%s: refusing %v left %d tasks, want %d", when, ids, got, todos)
		}
		if got := githubCalls(t, w.logPath); got != calls {
			t.Errorf("%s: refusing %v read GitHub:\n%s", when, ids, strings.TrimPrefix(got, calls))
		}
	}

	for _, ahead := range [][]string{
		{"prepare-discovery"},
		{"analyze-pr"},
		{"fetch-pr", "analyze-pr"},
		{"fetch-pr", "prepare-discovery"},
		{"publish-pr-review"},
	} {
		rejected("before fetch-pr", ahead...)
	}
	if err := w.dispatch("fetch-pr"); err != nil {
		t.Fatal(err)
	}
	fetched := w.item("fetch-pr").ID
	for _, ahead := range [][]string{
		{"prepare-discovery"},
		{"analyze-pr", "prepare-discovery"},
		{"publish-pr-review"},
	} {
		rejected("before analyze-pr", ahead...)
	}
	if err := w.dispatch("analyze-pr"); err != nil {
		t.Fatal(err)
	}
	parts := w.acceptedParts(t)
	rejected("before prepare-discovery", "publish-pr-review")
	rejected("before prepare-discovery", "prepare-followup")
	rejected("before prepare-discovery", "prepare-discovery", "prepare-followup")
	if err := w.dispatch("prepare-discovery"); err != nil {
		t.Fatal(err)
	}
	discovery := w.item("prepare-discovery").ID
	rejected("before integrate-pr", "prepare-followup")
	if err := w.dispatch("integrate-pr"); err != nil {
		t.Fatal(err)
	}
	w.finish(t)
	if got := w.item("prepare-discovery").ID; got != discovery {
		t.Errorf("prepare-discovery was repeated: task %s replaced %s", got, discovery)
	}
	if got := w.item("fetch-pr").ID; got != fetched {
		t.Errorf("fetch-pr was repeated: task %s replaced %s", got, fetched)
	}
	if got := w.acceptedParts(t); len(got) != len(parts) {
		t.Errorf("analyze-pr parts changed from %d to %d", len(parts), len(got))
	}
	for id, identity := range w.acceptedParts(t) {
		if parts[id] != identity {
			t.Errorf("part %s was replaced after the refusals", id)
		}
	}
}
