package team

import (
	"strings"
	"testing"

	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/execution"
)

func TestWorksetModelBindingLintNamesConflictingField(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		task      TaskDef
		wantField string
	}{
		{name: "action", task: TaskDef{Action: &Action{Capability: "prepare"}}, wantField: "tasks[0].action"},
		{name: "sidecar", task: TaskDef{Sidecar: true}, wantField: "tasks[0].sidecar"},
		{name: "read-only worker"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			task := test.task
			task.ID, task.Agent, task.SideEffect = "consume", "worker", SideEffectNone
			task.FanOut = &FanOutSpec{
				SourceArtifact: FactRef{TaskID: "producer", Artifact: "manifest"},
				GoalTemplate:   "Process the assigned item", ModelBinding: "model",
			}
			var conflicts []ContractFinding
			for _, finding := range validateFanOutTaskContract("tasks[0]", task) {
				if finding.Code == FindingWorksetModelBindingConflict {
					conflicts = append(conflicts, finding)
				}
			}
			if test.wantField == "" {
				if len(conflicts) != 0 {
					t.Fatalf("read-only model binding produced conflicts: %#v", conflicts)
				}
				return
			}
			if len(conflicts) != 1 || conflicts[0].Field != test.wantField || conflicts[0].Severity != FindingSeverityError ||
				!strings.Contains(conflicts[0].Message, "fan-out.model-binding") {
				t.Fatalf("conflicts = %#v, want one error at %s naming fan-out.model-binding", conflicts, test.wantField)
			}
		})
	}
}

func TestWorksetModelBindingAdmissionNamesConflictingField(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		task TaskDef
		want string
	}{
		{name: "action", task: TaskDef{Action: &Action{Capability: "prepare"}}, want: "conflicts with action"},
		{name: "sidecar", task: TaskDef{Sidecar: true}, want: "conflicts with sidecar"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := &Coordinator{session: &TeamSession{Config: agent.TeamConfig{}}}
			registry := NewExecutionRegistry()
			backend := fakeLanguageModelBackend{fakeExecutionBackend{
				name: "local", kind: execution.BackendKindLLM,
				caps: execution.BackendCapabilities{DirectLanguageModel: true},
			}}
			if err := registry.Register(backend); err != nil {
				t.Fatal(err)
			}
			c.SetExecutionRegistry(registry)
			task := test.task
			task.Agent, task.Goal, task.SideEffect = "worker", "Process the assigned item", SideEffectNone
			task.worksetModel = "ollama/fixture"
			_, err := c.canonicalizeTaskOccurrence(task, &agent.AgentDef{Name: "worker"}, "ollama/fixture")
			if err == nil || !strings.Contains(err.Error(), test.want) || !strings.Contains(err.Error(), "fan_out.model-binding") {
				t.Fatalf("admission error = %v, want %q naming fan_out.model-binding", err, test.want)
			}
		})
	}
}
