package team

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
)

// A work declaration is a structured statement a runtime-collected worker
// makes about its own report, in one fenced block of its final response:
//
//	```hufu-declaration
//	{"report_status": "delivered"}
//	```
//
// A result schema binds a declared value with the runtime input source kind
// work_declaration. The runtime reads it from the sealed work report of the
// same task occurrence, so the collector can neither supply nor override it.
const (
	workDeclarationSourceKind = "work_declaration"
	workDeclarationFence      = "hufu-declaration"
	maxWorkDeclarationBytes   = 4096
)

var errWorkDeclarationUnavailable = errors.New("work declaration unavailable")

// parseWorkDeclaration returns the single declaration object in a work
// report. A missing, repeated, unterminated, oversized or non-object block
// is unusable evidence and fails closed.
func parseWorkDeclaration(report string) (map[string]any, error) {
	lines := strings.Split(strings.ReplaceAll(report, "\r\n", "\n"), "\n")
	var blocks []string
	for i := 0; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) != "```"+workDeclarationFence {
			continue
		}
		end := i + 1
		for end < len(lines) && strings.TrimSpace(lines[end]) != "```" {
			end++
		}
		if end == len(lines) {
			return nil, fmt.Errorf("%w: unterminated %s block", errWorkDeclarationUnavailable, workDeclarationFence)
		}
		blocks = append(blocks, strings.Join(lines[i+1:end], "\n"))
		i = end
	}
	if len(blocks) != 1 {
		return nil, fmt.Errorf("%w: the work report has %d %s blocks; exactly one is required", errWorkDeclarationUnavailable, len(blocks), workDeclarationFence)
	}
	if len(blocks[0]) > maxWorkDeclarationBytes {
		return nil, fmt.Errorf("%w: the %s block exceeds %d bytes", errWorkDeclarationUnavailable, workDeclarationFence, maxWorkDeclarationBytes)
	}
	value, err := decodeUniqueJSON([]byte(blocks[0]))
	if err != nil {
		return nil, fmt.Errorf("%w: decode %s block: %w", errWorkDeclarationUnavailable, workDeclarationFence, err)
	}
	declaration, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w: the %s block must be a JSON object", errWorkDeclarationUnavailable, workDeclarationFence)
	}
	return declaration, nil
}

// workDeclarationValue reads one declared value from the sealed work report
// of the task's current collection. Work that has not been sealed has no
// declaration to bind.
func (c *Coordinator) workDeclarationValue(ctx context.Context, taskID, key string) (any, error) {
	item := c.todoItemByID(taskID)
	checkpoint := currentResultCollection(item)
	if checkpoint == nil {
		return nil, fmt.Errorf("%w: task %q has no sealed work report", errWorkDeclarationUnavailable, taskID)
	}
	report, err := c.readSealedWorkReport(ctx, item, checkpoint)
	if err != nil {
		return nil, fmt.Errorf("read sealed work report: %w", err)
	}
	declaration, err := parseWorkDeclaration(report)
	if err != nil {
		return nil, err
	}
	value, ok := declaration[key]
	if !ok {
		return nil, fmt.Errorf("%w: the %s block does not declare %q", errWorkDeclarationUnavailable, workDeclarationFence, key)
	}
	return value, nil
}

// readSealedWorkReport reads the report sealed for this task occurrence. A
// declaration is a fact about those immutable bytes, so it checks the content
// digest and the seal's task, input and receipt identity, but not the branch,
// policy or evidence freshness that gate continuing a collection. An accepted
// result therefore replays unchanged after a fork or in a recovery child.
func (c *Coordinator) readSealedWorkReport(ctx context.Context, item *TodoItem, checkpoint *ResultCollectionCheckpoint) (string, error) {
	if err := validateResultCollectionCheckpoint(checkpoint); err != nil {
		return "", err
	}
	if checkpoint.TaskID != item.ID || checkpoint.Agent != strings.ToLower(strings.TrimSpace(item.Agent)) ||
		checkpoint.InputsID != item.RunInputSnapshotID || checkpoint.InputsSHA256 != item.RunInputSnapshotHash {
		return "", errResultCollectionStale
	}
	body, err := c.readCollectionBytes(ctx, checkpoint.Work, resultCollectionWorkMaxBytes)
	if err != nil {
		return "", err
	}
	var work resultCollectionWork
	if err := json.Unmarshal(body, &work, json.RejectUnknownMembers(true), collectionDurationFormat); err != nil {
		return "", fmt.Errorf("decode sealed work: %w", err)
	}
	binding, err := collectionWorkBinding(item, checkpoint)
	if err != nil || work.Version != resultCollectionVersion || work.BindingSHA256 != binding ||
		work.Receipt.RunID != checkpoint.SourceRunID || work.Receipt.TaskID != item.ID || work.Receipt.Attempt != checkpoint.Attempt ||
		work.Receipt.ModelExecutionID != checkpoint.ModelExecutionID || work.Receipt.ExecutionTarget != checkpoint.ExecutionTarget ||
		!strings.EqualFold(work.Receipt.ProducerID, checkpoint.Agent) {
		return "", errResultCollectionStale
	}
	return string(work.Report), nil
}

// withoutWorkDeclarationInputs drops bindings that exist only after the work
// report is sealed, for checks that run before or during the work turn.
func withoutWorkDeclarationInputs(compiled *CompiledResultContract) *CompiledResultContract {
	if compiled == nil {
		return nil
	}
	subset := *compiled
	subset.runtimeInputs = nil
	for _, spec := range compiled.runtimeInputs {
		if spec.SourceKind != workDeclarationSourceKind {
			subset.runtimeInputs = append(subset.runtimeInputs, spec)
		}
	}
	return &subset
}
