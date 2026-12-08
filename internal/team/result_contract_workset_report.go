package team

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"text/template"
	"text/template/parse"

	"charm.land/fantasy"
)

// Leave room to combine multiple individually bounded reports without letting
// a team template generate unbounded terminal data.
const worksetFinalReportMaxBytes = 16 << 20

var errWorksetReportDelivery = errors.New("verified workset report delivery failed")

func compileFinalReportWorkset(root map[string]any, hasReport bool) (string, error) {
	raw, present := root["x-hufu-final-report-workset"]
	if !present {
		return "", nil
	}
	source, ok := raw.(string)
	if !ok || !hasReport || strings.TrimSpace(source) == "" || len(source) > maxWorksetKeyBytes {
		return "", errors.New("x-hufu-final-report-workset requires a source task ID and x-hufu-final-report")
	}
	return source, nil
}

type finalReportWorksetItem struct {
	Key   string
	Model string
	Value any
}

type finalReportItemGroup struct {
	Value   map[string]any
	Sources []finalReportWorksetItem
}

// groupFinalReportWorksetItems groups array entries by exact field values.
// Keep every original entry, model and item key available to the template.
func groupFinalReportWorksetItems(items []finalReportWorksetItem, property string, fields ...string) ([]finalReportItemGroup, error) {
	var groups []finalReportItemGroup
	indices := make(map[string]int)
	for _, item := range items {
		object, _ := item.Value.(map[string]any)
		entries, ok := object[property].([]any)
		if !ok {
			return nil, fmt.Errorf("final report item %q has no array %q", item.Key, property)
		}
		for _, entry := range entries {
			value, ok := entry.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("final report item %q property %q must contain objects", item.Key, property)
			}
			identity := make(map[string]any, len(fields))
			for _, field := range fields {
				if part, present := value[field]; present {
					identity[field] = part
				}
			}
			encoded, err := json.Marshal(identity)
			if err != nil {
				return nil, err
			}
			key := string(encoded)
			index, exists := indices[key]
			if !exists {
				index = len(groups)
				indices[key] = index
				groups = append(groups, finalReportItemGroup{Value: value})
			}
			groups[index].Sources = append(groups[index].Sources, finalReportWorksetItem{Key: item.Key, Model: item.Model, Value: value})
		}
	}
	return groups, nil
}

func (c *Coordinator) configuredFinalReportWorkset() (*CompiledResultContract, error) {
	if c == nil || c.session == nil {
		return nil, nil
	}
	return selectFinalReportWorkset(c.session.ResultContracts)
}

func selectFinalReportWorkset(contracts map[string]*CompiledResultContract) (*CompiledResultContract, error) {
	var workset *CompiledResultContract
	reports := 0
	for _, contract := range contracts {
		if contract.finalReport != nil {
			reports++
		}
		if contract.finalReportWorkset != "" {
			workset = contract
		}
	}
	if workset != nil && reports != 1 {
		return nil, fmt.Errorf("multiple final report contracts are ambiguous with a final report workset")
	}
	return workset, nil
}

func validateFinalReportWorkset(session *TeamSession, contracts map[string]*CompiledResultContract, agentRefs map[string]ResultContractRef) error {
	contract, err := selectFinalReportWorkset(contracts)
	if contract == nil || err != nil {
		return err
	}
	phases, err := normalizeWorkflowPhases(session.Config.Workflow.Phases)
	if err != nil {
		return err
	}
	for agent, ref := range agentRefs {
		if ref.ID == contract.ID {
			return fmt.Errorf("final report workset schema %q cannot be used by agent %q", contract.ID, agent)
		}
	}
	source := normalizeTaskReferenceID(contract.finalReportWorkset)
	owners := 0
	for _, task := range session.ContractTasks {
		if task.ResultContract == nil || task.ResultContract.ID != contract.ID {
			continue
		}
		owners++
		if normalizeTaskReferenceID(task.ID) != source || !task.ResultContract.RequireStructured ||
			task.FanOut == nil || task.FanOut.SourceArtifact.TaskID == "" ||
			!slices.Contains(phases, task.Phase) ||
			(task.VerifySpec == nil && strings.TrimSpace(task.Verify) == "") {
			return fmt.Errorf("final report workset %q requires a verified, artifact-backed fan-out task with a required structured result in the workflow", source)
		}
	}
	if owners != 1 {
		return fmt.Errorf("final report workset %q requires exactly one owning contract task", source)
	}
	return nil
}

func (c *Coordinator) renderFinalReportWorkset(ctx context.Context, contract *CompiledResultContract) (string, error) {
	source := contract.finalReportWorkset
	if _, err := c.executeWorksetCompleteVerification(ctx, VerificationSpec{
		Type:              VerifyWorksetComplete,
		WorksetSourceTask: source, WorksetRequireTerminal: true, WorksetRequireVerified: true,
		WorksetAcceptedStatuses: []string{TaskResultStatusSuccess, TaskResultStatusCompletedWithGaps},
	}); err != nil {
		return "", fmt.Errorf("final report workset %q: %w", source, err)
	}
	receipt, err := c.findWorksetReceipt(source)
	if err != nil {
		return "", err
	}
	items := c.taskTracker.TodoList().Items()
	views := make([]finalReportWorksetItem, 0, len(receipt.Children))
	for _, key := range slices.Sorted(maps.Keys(receipt.Children)) {
		item := findTodoItem(items, receipt.Children[key])
		if item == nil || item.TypedResult == nil || item.TypedResult.StructuredPayload == nil {
			return "", fmt.Errorf("final report item %q has no accepted structured payload", key)
		}
		if err := c.validateAcceptedDependencyPayloadWithContext(ctx, item); err != nil {
			return "", err
		}
		value, err := contract.finalReportPayloadValue(item.TypedResult.StructuredPayload)
		if err != nil {
			return "", fmt.Errorf("final report item %q: %w", key, err)
		}
		views = append(views, finalReportWorksetItem{Key: key, Model: item.ExecutionTarget.String(), Value: value})
	}
	report, err := contract.finalReport.Clone()
	if err != nil {
		return "", err
	}
	report.Funcs(template.FuncMap{
		"verifiedOutput": func(task, output string) any {
			value, err := c.resolveRuntimeOutputValue(ctx, FactRef{Name: "final report", TaskID: task}, output)
			if err != nil {
				return nil
			}
			return finalReportTemplateValue(value)
		},
	})
	renderer := *contract
	renderer.finalReport = report
	return renderer.executeFinalReport(views, worksetFinalReportMaxBytes)
}

func (c *Coordinator) checkWorksetReportCommit() error {
	if c.TerminalLifecycleConfirmed() || c.terminalCandidate() == nil || c.phaseWorkflow == nil || c.phaseWorkflow.State() != PhaseDone {
		return nil
	}
	if contract, _ := c.configuredFinalReportWorkset(); contract != nil {
		return errTerminalPersistenceUnconfirmed
	}
	return nil
}

// finalizeCompletedWorksetReport uses the normal finish boundary when a
// coordinator stops or a session resumes between verification and delivery.
// Once it owns delivery, it returns handled even if delivery fails.
func (c *Coordinator) finalizeCompletedWorksetReport(ctx context.Context) (string, bool, error) {
	if ctx.Err() != nil || c.finishCalled.Load() || c.phaseWorkflow == nil || !c.phaseWorkflow.Enabled() || c.phaseWorkflow.State() != PhaseDone {
		return "", false, nil
	}
	contract, err := c.configuredFinalReportWorkset()
	if err != nil {
		return "", true, fmt.Errorf("%w: %w", errWorksetReportDelivery, err)
	}
	if contract == nil {
		return "", false, nil
	}
	tool := &finishTool{coordinator: c}
	response, err := tool.Run(ctx, fantasy.ToolCall{Input: `{"response":"Verified workset ready for delivery."}`})
	if err != nil {
		return "", true, fmt.Errorf("%w: %w", errWorksetReportDelivery, err)
	}
	if response.IsError {
		// The finish tool can return a verification error as text. Retain
		// the cancellation cause for the terminal outcome evaluator.
		if cause := context.Cause(ctx); cause != nil {
			return "", true, cause
		}
		return "", true, fmt.Errorf("%w: %s", errWorksetReportDelivery, response.Content)
	}
	return c.canonicalFinishedResponse(response.Content), true, nil
}

// finalReportVerifiedOutputTasks returns the normalized task IDs passed as
// literal first arguments to verifiedOutput in a final-report template.
func finalReportVerifiedOutputTasks(tmpl *template.Template) map[string]bool {
	if tmpl == nil || tmpl.Tree == nil || tmpl.Root == nil {
		return nil
	}
	tasks := make(map[string]bool)
	var walk func(parse.Node)
	walk = func(node parse.Node) {
		switch n := node.(type) {
		case *parse.ListNode:
			if n == nil {
				return
			}
			for _, child := range n.Nodes {
				walk(child)
			}
		case *parse.ActionNode:
			if n != nil {
				walk(n.Pipe)
			}
		case *parse.IfNode:
			if n != nil {
				walk(n.Pipe)
				walk(n.List)
				walk(n.ElseList)
			}
		case *parse.RangeNode:
			if n != nil {
				walk(n.Pipe)
				walk(n.List)
				walk(n.ElseList)
			}
		case *parse.WithNode:
			if n != nil {
				walk(n.Pipe)
				walk(n.List)
				walk(n.ElseList)
			}
		case *parse.PipeNode:
			if n == nil {
				return
			}
			for _, cmd := range n.Cmds {
				walk(cmd)
			}
		case *parse.CommandNode:
			if n == nil {
				return
			}
			if len(n.Args) >= 2 {
				if id, ok := n.Args[0].(*parse.IdentifierNode); ok && id.Ident == "verifiedOutput" {
					if s, ok := n.Args[1].(*parse.StringNode); ok && strings.TrimSpace(s.Text) != "" {
						tasks[normalizeTaskReferenceID(s.Text)] = true
					}
				}
			}
			for _, arg := range n.Args {
				if pipe, ok := arg.(*parse.PipeNode); ok {
					walk(pipe)
				}
			}
		}
	}
	walk(tmpl.Root)
	return tasks
}

func (c *Coordinator) worksetReportDeliveryPending(result *RunResult) bool {
	contract, err := c.configuredFinalReportWorkset()
	if err != nil || contract == nil {
		return false
	}
	if result == nil {
		return true
	}
	if result.Acceptance != nil || IsRunOutcomeSuccess(result.Outcome) {
		return false
	}
	switch result.StopReason {
	case StopReasonRunFailed, StopReasonCancelled, StopReasonInvocationStalled, StopReasonCoordinatorInterrupted:
		return true
	default:
		return false
	}
}

// PendingWorksetReportDelivery reports whether the restored completed
// workflow still needs its verified report committed. Startup uses this only
// for an authorized resume source, after freezing the execution policy.
func (c *Coordinator) PendingWorksetReportDelivery() bool {
	if c.phaseWorkflow == nil || !c.phaseWorkflow.Enabled() || c.phaseWorkflow.State() != PhaseDone {
		return false
	}
	pending := false
	c.viewSessionData(func(sd *SessionData) { pending = c.worksetReportDeliveryPending(sd.RunResult) })
	return pending
}
