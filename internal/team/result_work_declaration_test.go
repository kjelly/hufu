package team

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/execution"
)

func TestParseWorkDeclaration(t *testing.T) {
	block := func(body string) string { return "```" + workDeclarationFence + "\n" + body + "\n```" }
	delivered := block(`{"report_status": "delivered"}`)
	for _, tt := range []struct {
		name   string
		report string
		want   string
		reason string
	}{
		{name: "declaration after the report", report: "Reviewed the patch.\n\n" + delivered, want: "delivered"},
		{name: "windows line endings", report: strings.ReplaceAll("Reviewed.\n"+delivered, "\n", "\r\n"), want: "delivered"},
		{name: "indented fences", report: "Evidence read.\n  ```" + workDeclarationFence + "\n{\"report_status\":\"unavailable\"}\n  ```", want: "unavailable"},
		{name: "declaration only", report: delivered, reason: "no text outside"},
		{name: "declaration after blank lines", report: " \n\t\n" + delivered + "\n\n", reason: "no text outside"},
		{name: "progress text without declaration", report: "已讀取變更，準備開始審查", reason: "has 0 " + workDeclarationFence + " blocks"},
		{name: "json fence is not a declaration", report: "```json\n{\"report_status\": \"delivered\"}\n```", reason: "has 0 " + workDeclarationFence + " blocks"},
		{name: "repeated declaration", report: "Reviewed.\n" + delivered + "\n" + delivered, reason: "has 2 " + workDeclarationFence + " blocks"},
		{name: "unterminated declaration", report: "Reviewed.\n```" + workDeclarationFence + "\n{\"report_status\": \"delivered\"}", reason: "unterminated"},
		{name: "invalid json", report: "Reviewed.\n" + block(`{"report_status": delivered}`), reason: "decode"},
		{name: "duplicate keys", report: "Reviewed.\n" + block(`{"report_status": "unavailable", "report_status": "delivered"}`), reason: "decode"},
		{name: "not an object", report: "Reviewed.\n" + block(`["delivered"]`), reason: "must be a JSON object"},
		{name: "oversized", report: "Reviewed.\n" + block(`{"report_status": "delivered", "note": "`+strings.Repeat("x", maxWorkDeclarationBytes)+`"}`), reason: "exceeds"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			declaration, err := parseWorkDeclaration(tt.report)
			if tt.want == "" {
				if !errors.Is(err, errWorkDeclarationUnavailable) || !strings.Contains(err.Error(), tt.reason) {
					t.Fatalf("parseWorkDeclaration() = %v, %v; want %v with %q", declaration, err, errWorkDeclarationUnavailable, tt.reason)
				}
				return
			}
			if err != nil || declaration["report_status"] != tt.want {
				t.Fatalf("parseWorkDeclaration() = %v, %v; want report_status %q", declaration, err, tt.want)
			}
		})
	}
}

func TestWithoutWorkDeclarationInputs(t *testing.T) {
	compiled := &CompiledResultContract{runtimeInputs: []resultRuntimeInputSpec{
		{Target: "/scope", SourceTask: "fetch-pr", Output: "scope"},
		{Target: "/report_status", SourceKind: workDeclarationSourceKind, Output: "report_status"},
	}}
	subset := withoutWorkDeclarationInputs(compiled)
	if len(subset.runtimeInputs) != 1 || subset.runtimeInputs[0].Target != "/scope" || len(compiled.runtimeInputs) != 2 {
		t.Fatalf("withoutWorkDeclarationInputs() = %+v; original %+v", subset.runtimeInputs, compiled.runtimeInputs)
	}
	if withoutWorkDeclarationInputs(nil) != nil {
		t.Fatal("withoutWorkDeclarationInputs(nil) should stay nil")
	}
}

const workDeclarationTestSchema = `{
 "type":"object","additionalProperties":false,
 "required":["decision","report_status"],
 "properties":{
   "decision":{"type":"boolean"},
   "report_status":{"type":"string","enum":["delivered","unavailable"]}
 },
 "x-hufu-runtime-inputs":[{"target":"/report_status","source_kind":"work_declaration","output":"report_status"}]
}`

func compileWorkDeclarationTestSchema(t *testing.T) *CompiledResultContract {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "review.json"), []byte(workDeclarationTestSchema), 0o600); err != nil {
		t.Fatal(err)
	}
	compiled, err := compileResultContractSchema(dir, "review.json")
	if err != nil {
		t.Fatal(err)
	}
	return compiled
}

// A team binding that can never seal a runtime-collected report is rejected
// when the team loads, before any work is dispatched.
func TestWorkDeclarationRejectsStaticToolTransport(t *testing.T) {
	t.Parallel()
	compiled := compileWorkDeclarationTestSchema(t)
	ref := compiled.ref(true)
	for _, tt := range []struct {
		name       string
		team, peer agent.ResultTransport
		agentRef   bool
		task       func(*TaskDef)
		wantErr    bool
	}{
		{name: "default runtime transport", agentRef: true},
		{name: "contract task on default transport", task: func(*TaskDef) {}},
		{name: "team tool transport", team: agent.ResultTransportTool, agentRef: true, wantErr: true},
		{name: "agent runtime overrides team tool", team: agent.ResultTransportTool, peer: agent.ResultTransportRuntime, agentRef: true},
		{name: "agent tool transport", peer: agent.ResultTransportTool, agentRef: true, wantErr: true},
		{name: "contract task on agent tool transport", peer: agent.ResultTransportTool, task: func(*TaskDef) {}, wantErr: true},
		{name: "closed submit_result sequence", task: func(task *TaskDef) { task.Execution.ToolSequence = []string{submitResultToolName} }, wantErr: true},
		{name: "sidecar task", task: func(task *TaskDef) { task.Sidecar = true }, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			session := &TeamSession{Config: agent.TeamConfig{ResultTransport: tt.team},
				Agents: map[string]*agent.AgentDef{"reviewer": {Name: "reviewer", Role: "worker", ResultTransport: tt.peer}}}
			agents := map[string]ResultContractRef{}
			if tt.agentRef {
				agents["reviewer"] = ref
			}
			if tt.task != nil {
				task := TaskDef{ID: "review", Agent: "reviewer", ResultContract: &ref}
				tt.task(&task)
				session.ContractTasks = []TaskDef{task}
			}
			err := validateRuntimeInputSources(session, map[string]*CompiledResultContract{ref.ID: compiled}, agents)
			if tt.wantErr != errors.Is(err, errWorkDeclarationTransport) || !tt.wantErr && err != nil {
				t.Fatalf("validateRuntimeInputSources() = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

// Admission resolves the frozen transport on the primary target and every
// route fallback, so an external backend or tool policy cannot reach dispatch.
func TestWorkDeclarationAdmissionRequiresRuntimeCollection(t *testing.T) {
	t.Parallel()
	local := execution.ExecutionTarget{Backend: execution.OllamaBackendName, Model: "test"}
	external := execution.ExecutionTarget{Backend: "codex", Model: "gpt-5"}
	for _, tt := range []struct {
		name     string
		tool     bool
		target   execution.ExecutionTarget
		topology []execution.ExecutionTarget
		route    []execution.ExecutionTarget
		wantErr  bool
	}{
		{name: "local language model", target: local},
		{name: "local extra-model leaves", target: local, topology: []execution.ExecutionTarget{local, local}},
		{name: "external extra-model leaf", target: local, topology: []execution.ExecutionTarget{local, external}, wantErr: true},
		{name: "local route", target: local, route: []execution.ExecutionTarget{local}},
		{name: "external backend", target: external, wantErr: true},
		{name: "external route fallback", target: local, route: []execution.ExecutionTarget{local, external}, wantErr: true},
		{name: "explicit tool transport", tool: true, target: local, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, item, _, _ := resultCollectionProviderFixture(t, "http://127.0.0.1:1/v1", !tt.tool, func(c *Coordinator) {
				if tt.tool {
					c.session.Agents["worker"].ResultTransport = agent.ResultTransportTool
				}
			})
			if backend, err := c.ExecutionRegistry().ResolveBackend(external.Backend); err != nil || backend.Kind() == execution.BackendKindLLM {
				t.Fatalf("backend %q = %v, %v; want an external agent backend", external.Backend, backend, err)
			}
			compiled := compileWorkDeclarationTestSchema(t)
			c.session.ResultContracts = map[string]*CompiledResultContract{compiled.ID: compiled}
			ref := compiled.ref(true)
			task := taskDefFromTodoItem(item)
			task.ResultContract, task.ResolvedExecutionTarget, task.ExecutionTopology = &ref, tt.target, tt.topology
			if tt.route != nil {
				task.ExecutionRoute = &ExecutionRouteBinding{Name: "review", Candidates: tt.route}
			}
			err := c.validateWorkDeclarationTargets(task, c.session.Agents["worker"])
			if tt.wantErr != errors.Is(err, errWorkDeclarationTransport) || !tt.wantErr && err != nil {
				t.Fatalf("validateWorkDeclarationTargets() = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

// An attempt whose resolved transport cannot seal a work report is blocked
// before the worker runs, even for an occurrence that admission did not check,
// such as one replayed from an earlier journal.
func TestWorkDeclarationBlocksToolTransportAttempt(t *testing.T) {
	backend := &countingClassificationBackend{classificationTestBackend: classificationTestBackend{argsJSON: `{"status":"success","summary":"reviewed"}`}}
	c, worker := newClassificationTestCoordinatorWithBackend(t, backend)
	item := admitClassificationTestTask(t, c, worker, nil)
	compiled := compileWorkDeclarationTestSchema(t)
	c.session.ResultContracts = map[string]*CompiledResultContract{compiled.ID: compiled}
	ref := compiled.ref(true)
	item.ResultContract = &ref
	if err := c.validateWorkDeclarationTargets(taskDefFromTodoItem(item), worker); !errors.Is(err, errWorkDeclarationTransport) {
		t.Fatalf("fixture transport check = %v, want tool transport rejected", err)
	}
	task := TaskDef{Agent: worker.Name, Goal: item.Goal, Execution: ExecutionContract{RequiresResult: true}}
	if _, err := c.executeTask(t.Context(), task, item.ID); !errors.Is(err, errWorkDeclarationTransport) {
		got := c.todoItemByID(item.ID)
		t.Fatalf("executeTask() = %v, want %v (turns %d status %s)", err, errWorkDeclarationTransport, backend.turns.Load(), got.Status)
	}
	if turns := backend.turns.Load(); turns != 0 {
		t.Fatalf("worker turns = %d, want none", turns)
	}
	if got := c.todoItemByID(item.ID); got.Status != TaskBlocked {
		t.Fatalf("task status = %s, want %s", got.Status, TaskBlocked)
	}
}

// Only an attempt that collects a result needs a sealed work report; a
// plan-first planning attempt is left to plan review.
func TestWorkDeclarationAttemptError(t *testing.T) {
	t.Parallel()
	declared := compileWorkDeclarationTestSchema(t)
	plain := &CompiledResultContract{}
	target := execution.ExecutionTarget{Backend: "codex", Model: "gpt-5"}
	result := ExecutionContract{RequiresResult: true}
	for _, tt := range []struct {
		name      string
		task      TaskDef
		compiled  *CompiledResultContract
		transport agent.ResultTransport
		wantErr   bool
	}{
		{name: "runtime collection", task: TaskDef{Execution: result}, compiled: declared, transport: agent.ResultTransportRuntime},
		{name: "tool transport", task: TaskDef{Execution: result}, compiled: declared, transport: agent.ResultTransportTool, wantErr: true},
		{name: "approved plan execution", task: TaskDef{Execution: result, PlanFirst: true, PlanID: "plan-1"}, compiled: declared, transport: agent.ResultTransportTool, wantErr: true},
		{name: "planning attempt", task: TaskDef{Execution: result, PlanFirst: true}, compiled: declared, transport: agent.ResultTransportTool},
		{name: "no result required", compiled: declared, transport: agent.ResultTransportTool},
		{name: "no declaration input", task: TaskDef{Execution: result}, compiled: plain, transport: agent.ResultTransportTool},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := workDeclarationAttemptError(tt.task, tt.compiled, target, tt.transport)
			if tt.wantErr != errors.Is(err, errWorkDeclarationTransport) || !tt.wantErr && err != nil {
				t.Fatalf("workDeclarationAttemptError() = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr && !strings.Contains(err.Error(), target.String()) {
				t.Fatalf("error %q does not name the attempt target %s", err, target)
			}
		})
	}
}
