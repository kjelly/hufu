package team

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
)

// Clone a referenced parent at its use site before removing runtime-owned
// children. Shared definitions and unrelated uses retain their model fields.
func materializeRuntimeInputParents(root map[string]any, pointer string) error {
	current := root
	tokens := fixedCollectionPointerTokens(pointer)
	for _, name := range tokens[:len(tokens)-1] {
		properties, _ := current["properties"].(map[string]any)
		child, ok := properties[name].(map[string]any)
		if !ok {
			return fmt.Errorf("runtime input parent is unavailable")
		}
		for hops := 0; child["$ref"] != nil; hops++ {
			ref, ok := child["$ref"].(string)
			if !ok || !strings.HasPrefix(ref, "#/") || hops >= 64 {
				return fmt.Errorf("runtime input parent reference is invalid")
			}
			value, err := resolveJSONPointer(root, strings.TrimPrefix(ref, "#"))
			if err != nil {
				return err
			}
			raw, err := json.Marshal(value)
			if err != nil {
				return err
			}
			decoded, err := decodeResultContractJSON(raw)
			if err != nil {
				return err
			}
			copy, ok := decoded.(map[string]any)
			if !ok {
				return fmt.Errorf("runtime input parent schema is not an object")
			}
			for _, annotation := range []string{"title", "description", "$comment"} {
				if value, exists := child[annotation]; exists {
					copy[annotation] = value
				}
			}
			child = copy
			properties[name] = child
		}
		current = child
	}
	return nil
}

// Runtime-owned scalars come from the immutable manifest occurrence assigned
// to this child, never from model prose or a sibling's mutable task metadata.
func (c *Coordinator) resultWorksetBindingValues(ctx context.Context, taskID string) (map[string]string, error) {
	binding, err := c.verifiedResultWorksetBinding(ctx, taskID)
	if err != nil {
		return nil, err
	}
	return binding.Bindings, nil
}

type worksetSourceVerificationKey struct{}

type worksetSourceVerification struct {
	taskID string
	parent *worksetSourceVerification
}

type worksetManifestValidationKey struct{}

// A synchronous validation may share whole-manifest proofs while the same
// canonical source view is selected. Each use still checks its consumer and
// assigned artifact bytes against that view.
type worksetManifestValidation struct {
	replay    *recoveryEvidenceReplay
	workspace string
	head      validatedEventHead
	manifests map[string]verifiedWorksetManifest
}

type verifiedWorksetManifest struct {
	receipt        *WorksetExpansionReceipt
	producerTaskID string
	rows           map[string]WorksetItem
}

func (c *Coordinator) withWorksetManifestValidation(ctx context.Context) context.Context {
	ctx = c.withRecoveryEvidenceReplay(ctx)
	replay := c.recoveryEvidenceReplay(ctx)
	if replay == nil || c.session == nil {
		return ctx
	}
	head, valid := replay.store.validatedHead(ctx)
	if !valid || head.branch != replay.branch {
		return ctx
	}
	return context.WithValue(ctx, worksetManifestValidationKey{}, &worksetManifestValidation{
		replay: replay, workspace: c.session.Workspace, head: head,
		manifests: make(map[string]verifiedWorksetManifest),
	})
}

func (v *worksetManifestValidation) matches(c *Coordinator, head validatedEventHead) bool {
	if head != v.head || c.session == nil || v.workspace != c.session.Workspace || v.replay.workspace != c.artifactStoreRootPath() {
		return false
	}
	snapshot, _ := c.terminalRunInputs(c.executionRunID)
	return sameCanonicalEvidence(v.replay.snapshot, snapshot)
}

func (c *Coordinator) worksetManifestValidation(ctx context.Context) *worksetManifestValidation {
	if _, bounded := ctx.Value(artifactReadBudgetKey{}).(*ArtifactReadBudget); bounded {
		return nil
	}
	validation, _ := ctx.Value(worksetManifestValidationKey{}).(*worksetManifestValidation)
	if validation != nil && validation.replay == c.recoveryEvidenceReplay(ctx) {
		return validation
	}
	return nil
}

func (c *Coordinator) verifiedResultWorksetBinding(ctx context.Context, taskID string) (*WorksetBinding, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	if owner := c.dependencyViewOwner(taskID); owner != c {
		return owner.verifiedResultWorksetBinding(ctx, taskID)
	}
	parent, _ := ctx.Value(worksetSourceVerificationKey{}).(*worksetSourceVerification)
	for source := parent; source != nil; source = source.parent {
		if source.taskID == taskID {
			return nil, fmt.Errorf("workset source verification contains a dependency cycle")
		}
	}
	ctx = context.WithValue(ctx, worksetSourceVerificationKey{}, &worksetSourceVerification{taskID: taskID, parent: parent})
	item := c.todoItemByID(taskID)
	if item == nil || item.WorksetBinding == nil {
		return nil, fmt.Errorf("workset runtime input requires a bound child")
	}
	binding := item.WorksetBinding
	receipt, err := c.findWorksetReceipt(binding.ParentTaskID)
	if err != nil {
		return nil, err
	}
	if receipt.WorksetID != binding.WorksetID || receipt.Children[binding.ItemKey] != item.ID ||
		receipt.SourceArtifactID != binding.SourceArtifactID || receipt.SourceSHA256 != binding.SourceSHA256 ||
		!sameArtifactOccurrence(receipt.SourceArtifact, binding.SourceArtifact) {
		return nil, fmt.Errorf("workset runtime input has a mismatched expansion receipt")
	}
	ctx = c.withRecoveryEvidenceReplay(ctx)
	source, producerTaskID, err := c.verifiedWorksetSource(ctx, receipt)
	if err != nil {
		return nil, err
	}
	if receipt.RunID != c.executionRunID {
		if err := c.validateRecoveredWorksetReceipt(ctx, receipt, item); err != nil {
			return nil, err
		}
	}
	row, err := c.verifiedResultWorksetRow(ctx, receipt, binding, source, producerTaskID)
	if err != nil {
		return nil, err
	}
	if !sameCanonicalEvidence(row.Bindings, binding.Bindings) || !sameCanonicalEvidence(row.Inputs, binding.Inputs) ||
		!sameCanonicalEvidence(row.RequiredReads, binding.RequiredReads) || !sameCanonicalEvidence(row.TouchedPaths, binding.TouchedPaths) {
		return nil, fmt.Errorf("workset runtime input differs from its frozen manifest row")
	}
	return cloneWorksetBinding(binding), nil
}

func (c *Coordinator) verifiedResultWorksetRow(ctx context.Context, receipt *WorksetExpansionReceipt, binding *WorksetBinding, source ArtifactRef, producerTaskID string) (WorksetItem, error) {
	validation := c.worksetManifestValidation(ctx)
	if validation != nil {
		if verified, ok := validation.manifests[receipt.WorksetID]; ok {
			if !equivalentWorksetReceipts(verified.receipt, receipt) || verified.producerTaskID != producerTaskID {
				return WorksetItem{}, fmt.Errorf("workset runtime input source manifest changed")
			}
			row, ok := verified.rows[binding.ItemKey]
			if !ok {
				return WorksetItem{}, fmt.Errorf("workset runtime input has no assigned manifest row")
			}
			// validateWorksetInputs normalizes the input slice in place. Keep
			// both this consumer's verification and the cached rows detached.
			row.Inputs = slices.Clone(row.Inputs)
			manifest, err := c.validateWorksetInputs(ctx, WorksetManifest{Items: []WorksetItem{row}}, producerTaskID)
			if err != nil {
				return WorksetItem{}, err
			}
			return manifest.Items[0], nil
		}
	}
	store, err := OpenFileArtifactStoreReadOnly(c.session.Workspace, c.session.Workspace)
	if err != nil {
		return WorksetItem{}, err
	}
	data, err := readWorksetManifestArtifact(ctx, store, source)
	if err != nil {
		return WorksetItem{}, err
	}
	manifest, err := normalizeStructuredWorkset(data)
	if err != nil {
		return WorksetItem{}, err
	}
	manifest, err = c.validateWorksetInputs(ctx, manifest, producerTaskID)
	if err != nil {
		return WorksetItem{}, err
	}
	if worksetID(source.ID, source.SHA256, manifest.Items) != binding.WorksetID || len(manifest.Items) != receipt.ItemCount {
		return WorksetItem{}, fmt.Errorf("workset runtime input source manifest changed")
	}
	index := slices.IndexFunc(manifest.Items, func(row WorksetItem) bool { return row.Key == binding.ItemKey })
	if index < 0 {
		return WorksetItem{}, fmt.Errorf("workset runtime input has no assigned manifest row")
	}
	if validation != nil {
		rows := make(map[string]WorksetItem, len(manifest.Items))
		for _, row := range manifest.Items {
			rows[row.Key] = row
		}
		validation.manifests[receipt.WorksetID] = verifiedWorksetManifest{cloneWorksetReceipt(receipt), producerTaskID, rows}
	}
	return manifest.Items[index], nil
}

// Permit bounded local references along an object path without mutating the
// canonical schema. Ambiguous ref siblings and external references fail closed.
func runtimeInputSchemaAt(root map[string]any, pointer string) (map[string]any, error) {
	current := root
	for _, name := range fixedCollectionPointerTokens(pointer) {
		seen := make(map[string]bool)
		for hops := 0; current["$ref"] != nil; hops++ {
			ref, ok := current["$ref"].(string)
			if !ok || !strings.HasPrefix(ref, "#/") || seen[ref] || hops >= 64 {
				return nil, fmt.Errorf("runtime input requires bounded local schema references")
			}
			seen[ref] = true
			for key := range current {
				if key != "$ref" && key != "description" && key != "title" && key != "$comment" {
					return nil, fmt.Errorf("runtime input path has ambiguous reference siblings")
				}
			}
			node, err := resolveJSONPointer(root, strings.TrimPrefix(ref, "#"))
			if err != nil {
				return nil, err
			}
			current, ok = node.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("runtime input schema reference must select an object")
			}
		}
		properties, _ := current["properties"].(map[string]any)
		next, ok := properties[name].(map[string]any)
		if !ok || current["type"] != "object" {
			return nil, fmt.Errorf("runtime input path must traverse object properties")
		}
		current = next
	}
	return current, nil
}
