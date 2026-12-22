package team

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/kjelly/hufu/internal/execution"
)

// TaskOccurrenceProjection is the immutable execution contract of one Todo
// occurrence. It is formed only after the runtime has assigned the Todo ID and
// resolved all batch-local edges and workset receipts. Mutable lifecycle state
// (status, output, receipts, verification results, and retry counters) is not
// part of this snapshot.
//
// Keeping this as a typed projection is important: admission and task_created
// must hash and persist the same finalized object. A TaskDef has index-based
// DAG edges and configuration-only fields, so it is not a safe durable
// representation of an executable occurrence.
type TaskOccurrenceProjection struct {
	MediaBinding                  *MediaTaskBinding `json:"MediaBinding,omitempty"`
	MediaInputDigest              string            `json:"MediaInputDigest,omitempty"`
	ID                            string
	PlanTaskID                    string
	PlanFirst                     bool
	PlanID                        string
	Phase                         Phase
	Action                        *Action
	ActionInputBindings           []ActionInputBinding
	RunInputSnapshotID            string
	RunInputSnapshotHash          string
	MaterializedActionPayloadHash string
	BoundInputs                   map[string]string
	InvariantVerification         InvariantVerificationMode
	ContractID                    string
	ContractHash                  string
	ContractRevision              int
	Agent                         string
	Desc                          string
	Goal                          string
	Constraints                   string
	Model                         string
	ModelTopology                 []string
	ExecutionTarget               execution.ExecutionTarget
	ExecutionTopology             []execution.ExecutionTarget
	Sidecar                       bool
	Summarize                     bool
	OutputMode                    string
	ContextFiles                  []string
	Requires                      []string
	Source                        string
	ParentID                      string
	DependsOn                     []string
	OrderAfter                    []string
	OnFailure                     string
	Verify                        string
	VerifyMode                    string
	VerifySpec                    *VerificationSpec
	EvidenceInventoryBinding      *EvidenceInventoryBinding `json:"EvidenceInventoryBinding,omitempty"`
	WorksetBinding                *WorksetBinding
	WorksetReceipt                *WorksetExpansionReceipt
	MaxRetries                    int
	OnFailureClasses              []TaskFailureClass
	SideEffect                    SideEffectClass
	Escalate                      bool
	AdversarialVerify             int
	Recovery                      RecoveryPolicy
	ReconcileTool                 string
	Kind                          TaskKind
	Advances                      []string
	ExpectedStateChange           string
	RecoveryHypothesis            *RecoveryHypothesis
	Execution                     ExecutionContract
	Optional                      bool
	ResourceClaims                []string
	Resources                     []ResourceClaim

	DecisionProfile     string
	DecisionOptions     []DecisionOption
	DecisionAssumptions []DecisionAssumption
	DecisionFacts       map[string]any
	DecisionArtifacts   []ArtifactRef
	DecisionBaseRates   []BaseRateEvidence
	DecisionProvenance  []EvidenceProvenance

	// SubagentProvider is part of the immutable admission-time contract
	// (docs/architecture/execution-runtime.md). ProviderBinding
	// is deliberately absent here: it carries mutable runtime session state,
	// analogous to why ExecutionReceipt/VerifyResult are also absent.
	SubagentProvider string

	DynamicToolAuthorization *DynamicToolAuthorizationSnapshot
	ResourceScopeSnapshot    *TaskResourceScopeSnapshot
	ResultContract           *ResultContractRef
	HistoricalResultBinding  *HistoricalResultTaskBinding `json:"HistoricalResultBinding,omitempty"`
	DependencyResultView     *DependencyResultViewSpec    `json:"DependencyResultView,omitempty"`
	WorkerWorkspace          *WorkerWorkspacePolicy
	WorkItem                 *WorkItemBinding `json:"WorkItem,omitempty"`
	ExecutionRoute           *ExecutionRouteBinding
	CatalogAction            *CatalogActionBinding
	RuntimeOccurrence        *RuntimeOccurrenceMetaV1
	PrimaryAdmission         *PrimaryOccurrenceAdmission
}

func newTaskOccurrenceProjection(item *TodoItem) (TaskOccurrenceProjection, error) {
	if item == nil || strings.TrimSpace(item.ID) == "" {
		return TaskOccurrenceProjection{}, fmt.Errorf("task occurrence projection requires a Todo ID")
	}
	if err := validateTaskMediaShape(item); err != nil {
		return TaskOccurrenceProjection{}, err
	}
	if err := validateHistoricalResultTaskBindingShape(item); err != nil {
		return TaskOccurrenceProjection{}, err
	}
	if err := validateDynamicToolAuthorizationSnapshot(item.DynamicToolAuthorization); err != nil {
		return TaskOccurrenceProjection{}, err
	}
	if err := validateTaskResourceScopeSnapshot(item.ResourceScopeSnapshot, item.SideEffect); err != nil {
		return TaskOccurrenceProjection{}, err
	}
	if err := validateWorkItemBinding(item.WorkItem); err != nil {
		return TaskOccurrenceProjection{}, err
	}
	if item.WorksetBinding != nil {
		if err := validateRequiredArtifactReads(item.WorksetBinding.Inputs, item.WorksetBinding.RequiredReads); err != nil {
			return TaskOccurrenceProjection{}, fmt.Errorf("required_reads_invalid: %w", err)
		}
	}
	model := item.Model
	modelTopology := cloneModelTopology(item.ModelTopology)
	provider := item.SubagentProvider
	if !item.ExecutionTarget.IsZero() {
		// Typed execution identity is the only admission input for new
		// occurrences. Normalize compatibility shadows so replayed checkpoints
		// and freshly admitted tasks hash the same contract without persisting
		// the retired model/provider split.
		model = item.ExecutionTarget.String()
		modelTopology = modelTopologyFromExecutionTargets(item.ExecutionTopology)
		provider = ""
	}
	return TaskOccurrenceProjection{
		ID: item.ID, PlanTaskID: item.PlanTaskID, PlanFirst: item.PlanFirst, PlanID: item.PlanID,
		Phase: item.Phase, Action: cloneActionPtr(item.Action), ActionInputBindings: append([]ActionInputBinding(nil), item.ActionInputBindings...), RunInputSnapshotID: item.RunInputSnapshotID,
		RunInputSnapshotHash: item.RunInputSnapshotHash, MediaBinding: item.MediaBinding.Clone(), MediaInputDigest: item.MediaInputDigest, MaterializedActionPayloadHash: item.MaterializedActionPayloadHash,
		BoundInputs: cloneStringMap(item.BoundInputs), InvariantVerification: item.InvariantVerification, ContractID: item.ContractID,
		ContractHash: item.ContractHash, ContractRevision: item.ContractRevision, Agent: item.Agent,
		Desc: item.Desc, Goal: item.Goal, Constraints: item.Constraints, Model: model,
		ModelTopology: modelTopology, Source: item.Source, ParentID: item.ParentID,
		ExecutionTarget: item.ExecutionTarget, ExecutionTopology: cloneExecutionTopology(item.ExecutionTopology),
		Sidecar: item.Sidecar, Summarize: item.Summarize, OutputMode: item.OutputMode,
		ContextFiles: append([]string(nil), item.ContextFiles...), Requires: append([]string(nil), item.Requires...),
		DependsOn: append([]string(nil), item.DependsOn...), OrderAfter: append([]string(nil), item.OrderAfter...), OnFailure: item.OnFailure,
		Verify: item.Verify, VerifyMode: item.VerifyMode, VerifySpec: cloneVerificationSpecPtr(item.VerifySpec),
		EvidenceInventoryBinding: item.EvidenceInventoryBinding.clone(),
		WorksetBinding:           cloneWorksetBinding(item.WorksetBinding), WorksetReceipt: cloneWorksetReceipt(item.WorksetReceipt),
		DynamicToolAuthorization: cloneDynamicToolAuthorizationSnapshot(item.DynamicToolAuthorization),
		ResourceScopeSnapshot:    cloneTaskResourceScopeSnapshot(item.ResourceScopeSnapshot),
		ResultContract:           item.ResultContract.clone(),
		HistoricalResultBinding:  item.HistoricalResultBinding.clone(),
		DependencyResultView:     item.DependencyResultView.clone(),
		WorkerWorkspace:          item.WorkerWorkspace.clone(),
		WorkItem:                 item.WorkItem.clone(),
		ExecutionRoute:           item.ExecutionRoute.clone(),
		CatalogAction:            item.CatalogAction.clone(),
		RuntimeOccurrence:        cloneRuntimeOccurrenceMeta(item.RuntimeOccurrence),
		PrimaryAdmission:         clonePrimaryOccurrenceAdmission(item.PrimaryAdmission),
		MaxRetries:               item.MaxRetries, OnFailureClasses: append([]TaskFailureClass(nil), item.OnFailureClasses...), SideEffect: item.SideEffect, Recovery: item.Recovery,
		Escalate: item.Escalate, AdversarialVerify: item.AdversarialVerify,
		ReconcileTool: item.ReconcileTool, Kind: item.Kind, Advances: append([]string(nil), item.Advances...),
		ExpectedStateChange: item.ExpectedStateChange, RecoveryHypothesis: cloneRecoveryHypothesis(item.RecoveryHypothesis),
		Execution: cloneExecutionContract(item.Execution), Optional: item.Optional,
		ResourceClaims: append([]string(nil), item.ResourceClaims...), Resources: append([]ResourceClaim(nil), item.Resources...),
		DecisionProfile:     item.DecisionProfile,
		DecisionOptions:     append([]DecisionOption(nil), item.DecisionOptions...),
		DecisionAssumptions: cloneDecisionAssumptions(item.DecisionAssumptions),
		DecisionFacts:       cloneDecisionFacts(item.DecisionFacts), DecisionArtifacts: append([]ArtifactRef(nil), item.DecisionArtifacts...),
		DecisionBaseRates: cloneBaseRateEvidence(item.DecisionBaseRates), DecisionProvenance: cloneEvidenceProvenance(item.DecisionProvenance),
		SubagentProvider: provider,
	}, nil
}

func taskOccurrenceProjectionFromSpec(spec TodoSpec, id string) (TaskOccurrenceProjection, error) {
	return newTaskOccurrenceProjection(todoItemFromSpec(spec, id))
}

// taskOccurrenceProjectionForRetry retains every immutable input from the
// current durable Todo. Retry changes only the attempt number in its admission
// key and the mutable lifecycle projection.
func taskOccurrenceProjectionForRetry(item *TodoItem) (TaskOccurrenceProjection, error) {
	return newTaskOccurrenceProjection(item)
}

// taskOccurrenceProjectionFromTaskDef is a compatibility adapter for pure
// decision-engine callers. It deliberately leaves the runtime ID empty: a
// TaskDef carries a logical plan ID, not the ID of a Todo occurrence. Durable
// coordinator paths must start from TodoSpec/TodoItem and never use this
// adapter to validate an executable occurrence.
func taskOccurrenceProjectionFromTaskDef(task TaskDef, runtimeID string) (TaskOccurrenceProjection, error) {
	goal := task.Goal
	desc := goal
	item := todoItemFromSpec(TodoSpec{
		EvidenceInventoryBinding: task.EvidenceInventoryBinding.clone(),
		PlanTaskID:               task.ID, PlanFirst: task.PlanFirst, PlanID: task.PlanID, Phase: task.Phase,
		Action: cloneActionPtr(task.Action), ActionInputBindings: append([]ActionInputBinding(nil), task.ActionInputBindings...), RunInputSnapshotID: task.RunInputSnapshotID, RunInputSnapshotHash: task.RunInputSnapshotHash, MediaBinding: task.MediaBinding.Clone(), MediaInputDigest: task.MediaInputDigest,
		MaterializedActionPayloadHash: task.MaterializedActionPayloadHash, BoundInputs: cloneStringMap(task.BoundInputs),
		InvariantVerification: task.InvariantVerification, ContractID: task.ContractID, ContractHash: task.ContractHash,
		ContractRevision: task.ContractRevision, Agent: task.Agent, Desc: desc, Goal: goal,
		Constraints: task.Constraints, Model: task.Model, ModelTopology: cloneModelTopology(task.ModelTopology),
		ExecutionTarget: task.ResolvedExecutionTarget, ExecutionTopology: cloneExecutionTopology(task.ExecutionTopology),
		Sidecar: task.Sidecar, Summarize: task.Summarize, OutputMode: task.OutputMode,
		ContextFiles: append([]string(nil), task.ContextFiles...), Requires: append([]string(nil), task.Requires...),
		Verify: task.Verify, VerifyMode: task.VerifyMode,
		VerifySpec: cloneVerificationSpecPtr(task.VerifySpec), MaxRetries: task.MaxRetries,
		OnFailureClasses: append([]TaskFailureClass(nil), task.OnFailureClasses...),
		SideEffect:       task.SideEffect, Escalate: task.Escalate, AdversarialVerify: task.AdversarialVerify,
		Recovery: task.Recovery, ReconcileTool: task.ReconcileTool,
		Source: TaskSourceCoordinator,
		Kind:   task.Kind, Advances: append([]string(nil), task.Advances...), ExpectedStateChange: task.ExpectedStateChange,
		RecoveryHypothesis: cloneRecoveryHypothesis(task.RecoveryHypothesis), Execution: cloneExecutionContract(task.Execution),
		Optional: task.Optional, ResourceClaims: append([]string(nil), task.ResourceClaims...), Resources: append([]ResourceClaim(nil), task.Resources...),
		DecisionProfile: task.DecisionProfile, DecisionOptions: append([]DecisionOption(nil), task.DecisionOptions...),
		DecisionAssumptions: cloneDecisionAssumptions(task.DecisionAssumptions), DecisionFacts: cloneDecisionFacts(task.DecisionFacts),
		DecisionArtifacts: append([]ArtifactRef(nil), task.DecisionArtifacts...), DecisionBaseRates: cloneBaseRateEvidence(task.DecisionBaseRates),
		DecisionProvenance:   cloneEvidenceProvenance(task.DecisionProvenance),
		SubagentProvider:     task.SubagentProvider,
		ResultContract:       task.ResultContract.clone(),
		DependencyResultView: task.DependencyResultView.clone(),
		WorkerWorkspace:      task.WorkerWorkspace.clone(),
		WorkItem:             task.WorkItem.clone(),
		ExecutionRoute:       task.ExecutionRoute.clone(),
		CatalogAction:        task.CatalogAction.clone(),
	}, runtimeID)
	if strings.TrimSpace(runtimeID) == "" {
		// Digest-only compatibility callers do not have an occurrence ID. The
		// projection remains valid for hashing because runtime identity is
		// intentionally represented separately from the logical PlanTaskID.
		item.ID = "compatibility-occurrence"
	}
	return newTaskOccurrenceProjection(item)
}

// compareTaskDefWithTodoOccurrence compares the complete executable contract
// at the scheduler boundary. PlanID is deliberately excluded because it is a
// plan lifecycle marker owned by approval/rejection, not an execution input.
// Every other field used by scheduling or execution is compared exactly;
// empty values are not treated as unspecified.
func compareTaskDefWithTodoOccurrence(task TaskDef, item *TodoItem, indexByID map[string]int) error {
	if item == nil {
		return fmt.Errorf("task occurrence comparison requires a Todo item")
	}
	want := taskDefFromTodoItem(item)
	want.DependsOn = nil
	for _, depID := range item.DependsOn {
		depIndex, ok := indexByID[depID]
		if !ok {
			return fmt.Errorf("task %s durable dependency %q is not in the scheduler batch", item.ID, depID)
		}
		want.DependsOn = append(want.DependsOn, depIndex)
	}
	want.OrderAfter = nil
	for _, predecessorID := range item.OrderAfter {
		predecessorIndex, ok := indexByID[predecessorID]
		if !ok {
			return fmt.Errorf("task %s durable ordering predecessor %q is not in the scheduler batch", item.ID, predecessorID)
		}
		want.OrderAfter = append(want.OrderAfter, predecessorIndex)
	}
	if item.OnFailure != "" {
		failureIndex, ok := indexByID[item.OnFailure]
		if !ok {
			return fmt.Errorf("task %s durable on_failure target %q is not in the scheduler batch", item.ID, item.OnFailure)
		}
		want.OnFailure = &failureIndex
	}
	// Pipeline and plan ID are lifecycle/compile-time conveniences and have no
	// meaning after the durable occurrence is created. FanOut is likewise a
	// compile-time expansion directive; expanded children must not retain it in
	// the durable execution contract.
	task.Pipeline = false
	task.FanOut = nil
	task.EvidenceInventory = nil
	want.Pipeline = false
	task.PlanID = ""
	want.PlanID = ""
	clearEmptyCollections(&task)
	clearEmptyCollections(&want)
	if !reflect.DeepEqual(task, want) {
		return fmt.Errorf("task %s scheduler contract differs from durable Todo occurrence (%s)", item.ID, taskOccurrenceDiff(task, want))
	}
	return nil
}

// clearEmptyCollections sets every empty top-level slice and map of task to
// nil. A model that writes "depends_on": [] or "context_files": [] means the
// same as leaving the field out, and a durable occurrence rebuilds nil.
func clearEmptyCollections(task *TaskDef) {
	value := reflect.ValueOf(task).Elem()
	for index := 0; index < value.NumField(); index++ {
		field := value.Field(index)
		if !field.CanSet() || (field.Kind() != reflect.Slice && field.Kind() != reflect.Map) {
			continue
		}
		if !field.IsNil() && field.Len() == 0 {
			field.Set(reflect.Zero(field.Type()))
		}
	}
}

// withoutEmptyCollections returns a copy of tasks with empty top-level
// collections cleared, so model-written empty lists match durable state.
func withoutEmptyCollections(tasks []TaskDef) []TaskDef {
	out := slices.Clone(tasks)
	for index := range out {
		clearEmptyCollections(&out[index])
	}
	return out
}

func taskOccurrenceDiff(got, want TaskDef) string {
	gotValue := reflect.ValueOf(got)
	wantValue := reflect.ValueOf(want)
	typeOf := gotValue.Type()
	for index := 0; index < gotValue.NumField(); index++ {
		if !gotValue.Field(index).CanInterface() || !wantValue.Field(index).CanInterface() {
			continue
		}
		if !reflect.DeepEqual(gotValue.Field(index).Interface(), wantValue.Field(index).Interface()) {
			return fmt.Sprintf("field %s differs", typeOf.Field(index).Name)
		}
	}
	return "field values differ"
}

// reconstructSchedulerTaskDefs resolves executable TaskDefs from the current
// Todo occurrences. The caller-supplied slice is used only for the exact
// boundary comparison and for the sanctioned extra-model leaf metadata; no
// mutable TaskDef field becomes an execution input after this function.
func (c *Coordinator) reconstructSchedulerTaskDefs(tasks []TaskDef, items []*TodoItem, duplicates map[int]bool) ([]TaskDef, error) {
	if len(tasks) != len(items) {
		return nil, fmt.Errorf("scheduler task/Todo occurrence count mismatch: %d/%d", len(tasks), len(items))
	}
	indexByID := make(map[string]int, len(items))
	for i, item := range items {
		if item == nil || strings.TrimSpace(item.ID) == "" {
			return nil, fmt.Errorf("scheduler task %d has no durable Todo occurrence", i)
		}
		indexByID[item.ID] = i
	}
	reconstructed := make([]TaskDef, len(items))
	for i, supplied := range tasks {
		item := items[i]
		if err := compareTaskDefWithTodoOccurrence(supplied, item, indexByID); err != nil {
			return nil, err
		}
		canonical := item
		if c != nil {
			if current := c.todoItemByID(item.ID); current != nil {
				canonical = current
			} else if !duplicates[i] {
				return nil, fmt.Errorf("task %s durable Todo occurrence disappeared before scheduler construction", item.ID)
			}
		}
		reconstructed[i] = taskDefFromTodoItem(canonical)
		for _, depID := range canonical.DependsOn {
			depIndex, ok := indexByID[depID]
			if !ok {
				return nil, fmt.Errorf("task %s durable dependency %q is not in the scheduler batch", canonical.ID, depID)
			}
			reconstructed[i].DependsOn = append(reconstructed[i].DependsOn, depIndex)
		}
		for _, predecessorID := range canonical.OrderAfter {
			predecessorIndex, ok := indexByID[predecessorID]
			if !ok {
				return nil, fmt.Errorf("task %s durable ordering predecessor %q is not in the scheduler batch", canonical.ID, predecessorID)
			}
			reconstructed[i].OrderAfter = append(reconstructed[i].OrderAfter, predecessorIndex)
		}
		if canonical.OnFailure != "" {
			failureIndex, ok := indexByID[canonical.OnFailure]
			if !ok {
				return nil, fmt.Errorf("task %s durable on_failure target %q is not in the scheduler batch", canonical.ID, canonical.OnFailure)
			}
			reconstructed[i].OnFailure = &failureIndex
		}
	}
	return reconstructed, nil
}
