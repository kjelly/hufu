package team

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// A native workset producer can constrain each result with a keyed row of
// its receipt-verified output. The joined pair exists only during validation.
type resultEvidencePlan struct {
	Output   string         `json:"output"`
	Manifest string         `json:"manifest_pointer"`
	Batches  string         `json:"batches_pointer"`
	Items    string         `json:"items_pointer"`
	ID       string         `json:"id_pointer"`
	Artifact string         `json:"artifact_pointer"`
	Evidence string         `json:"evidence_pointer"`
	Rule     map[string]any `json:"rule"`
	Message  string         `json:"message"`
	rule     *jsonschema.Schema
}

func (s *resultEvidenceKeysSpec) plan() *resultEvidencePlan {
	if s == nil {
		return nil
	}
	return s.WorksetPlan
}

func (p *resultEvidencePlan) compile(keys *resultEvidenceKeysSpec, compiler *jsonschema.Compiler, url string) error {
	if p == nil {
		return nil
	}
	if !keys.RuntimeOwnedFilesRead || p.Output == "" || len(p.Rule) == 0 || strings.TrimSpace(p.Message) == "" || len(p.Message) > 512 {
		return fmt.Errorf("workset_plan requires native reads, output, rule and bounded message")
	}
	for _, ptr := range []string{p.Manifest, p.Batches, p.Items, p.ID, p.Artifact, p.Evidence} {
		if ptr == "" || len(ptr) > maxTaskResultPointerBytes || validateJSONPointer(ptr) != nil {
			return fmt.Errorf("invalid workset_plan pointer %q", ptr)
		}
	}
	if !slices.Contains(keys.Pointers, p.Items+"/*"+p.Evidence+"/*") {
		return fmt.Errorf("workset_plan evidence must select an evidence key array")
	}
	var err error
	p.rule, err = compiler.Compile(url + "#/x-hufu-evidence-keys/workset_plan/rule")
	return err
}

func (c *Coordinator) verifiedEvidencePlan(ctx context.Context, taskID string, p *resultEvidencePlan) (map[string]any, error) {
	binding, err := c.verifiedResultWorksetBinding(ctx, taskID)
	if err != nil {
		return nil, err
	}
	owner := c.dependencyViewOwner(taskID)
	source := binding.SourceArtifact.TaskID
	item := owner.todoItemByID(taskID)
	if source == "" || item == nil || !slices.Equal(item.EvidenceFrom, []string{source}) {
		return nil, fmt.Errorf("workset plan requires its producer as evidence")
	}
	output, producer, _, err := owner.resolveVerifiedRuntimeOutput(ctx, FactRef{Name: p.Output, TaskID: source}, p.Output)
	if err != nil {
		return nil, err
	}
	manifest, _ := resolveJSONPointer(output, p.Manifest)
	raw, _ := resolveJSONPointer(output, p.Batches)
	batches, _ := raw.(map[string]any)
	rows, _ := batches[binding.ItemKey].(map[string]any)
	if producer.ID != source || manifest != binding.SourceArtifactID || len(rows) == 0 || len(rows) != len(binding.Inputs) {
		return nil, fmt.Errorf("workset plan does not match the frozen manifest or batch")
	}
	assigned := make(map[string]bool, len(rows))
	for _, ref := range binding.Inputs {
		assigned[ref.ID] = true
	}
	for id, row := range rows {
		ref, _ := resolveJSONPointer(row, p.Artifact)
		artifact, _ := ref.(string)
		if strings.TrimSpace(id) == "" || !assigned[artifact] {
			return nil, fmt.Errorf("workset plan does not match assigned artifacts")
		}
		delete(assigned, artifact)
	}
	return rows, nil
}

// This is a judgment about authenticated evidence, not a malformed field
// eligible for edits-only repair or a failure to authenticate the source.
type evidencePlanMismatch struct{ error }

func (p *resultEvidencePlan) validate(value any, rows map[string]any) error {
	raw, _ := resolveJSONPointer(value, p.Items)
	items, _ := raw.([]any)
	if len(items) != len(rows) {
		return fmt.Errorf("%s requires one entry for each of %d assigned IDs", p.Items, len(rows))
	}
	seen := make(map[string]bool, len(items))
	for i, item := range items {
		key, _ := resolveJSONPointer(item, p.ID)
		id, _ := key.(string)
		row, ok := rows[id]
		if !ok || seen[id] {
			return fmt.Errorf("%s/%d%s must be a unique assigned ID", p.Items, i, p.ID)
		}
		seen[id] = true
		ref, _ := resolveJSONPointer(row, p.Artifact)
		evidence, _ := resolveJSONPointer(item, p.Evidence)
		refs, _ := evidence.([]any)
		if len(refs) != 1 || refs[0] != ref {
			return fmt.Errorf("%s/%d ID %.128q requires its own assigned evidence key", p.Items, i, id)
		}
		if err := p.rule.Validate(map[string]any{"source": row, "item": item}); err != nil {
			return fmt.Errorf("%s/%d ID %.128q: %s", p.Items, i, id, p.Message)
		}
	}
	return nil
}

// Signal the full-submission caller to leave the worker stream open. A
// prepared patch or a dedicated repair invocation has its own budget.
func (t *submitResultTool) correctablePlanMismatch(err error, stopOnSchemaFailure bool) error {
	if mismatch, ok := errors.AsType[*evidencePlanMismatch](err); ok && t.candidate == nil && !stopOnSchemaFailure && localResultRejectionReason(err) == RepairFailureInvalidSchema {
		return mismatch
	}
	return nil
}
