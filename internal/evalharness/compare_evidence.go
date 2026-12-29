package evalharness

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"slices"

	"github.com/kjelly/hufu/internal/execution"
	"github.com/kjelly/hufu/internal/inspect"
	"github.com/kjelly/hufu/internal/modelprofile"
	"github.com/kjelly/hufu/internal/team"
)

// Require direct evidence for one model and one frozen request. Inherited
// snapshots, mixed models and revised contracts cannot prove a fixed trial.
func runConditions(run inspect.EconomicsComparedRun, events []team.RunEvent) (Conditions, execution.ExecutionTarget, bool) {
	var start team.LifecycleEventPayload
	var inputs team.RunInputSnapshot
	var policy team.ExecutionPolicySnapshot
	var model execution.ExecutionTarget
	for _, e := range events {
		switch team.EventType(e.Type) {
		case team.EventRunStarted:
			if start.HufuBuild != nil || json.Unmarshal(e.Payload, &start) != nil {
				return Conditions{}, execution.ExecutionTarget{}, false
			}
		case team.EventRunInputsResolved:
			if inputs.ID != "" || json.Unmarshal(e.Payload, &inputs) != nil {
				return Conditions{}, execution.ExecutionTarget{}, false
			}
		case team.EventExecutionPolicySnapshot:
			if policy.ConfigurationHash != "" || json.Unmarshal(e.Payload, &policy) != nil {
				return Conditions{}, execution.ExecutionTarget{}, false
			}
		case team.EventModelProfileResolved:
			current, ok := profileModel(e.Payload)
			if !ok || (!model.IsZero() && model != current) {
				return Conditions{}, execution.ExecutionTarget{}, false
			}
			model = current
		case "acceptance_contract_modified":
			return Conditions{}, execution.ExecutionTarget{}, false
		}
	}
	b := start.HufuBuild
	if b == nil || b.Modified == nil || *b.Modified || b.GoVersion == "" || start.TeamRevision == "" || len(b.Revision) != 40 || model.IsZero() {
		return Conditions{}, execution.ExecutionTarget{}, false
	}
	if _, err := hex.DecodeString(b.Revision); err != nil {
		return Conditions{}, execution.ExecutionTarget{}, false
	}
	if policy.ConfigurationHash != run.Snapshots.PolicyHash || team.ValidateExecutionPolicySnapshot(&policy) != nil || policy.Cost == nil || policy.Cost.MaxRunMicros == nil {
		return Conditions{}, execution.ExecutionTarget{}, false
	}
	contract, err := team.RequestAcceptanceContractFromSnapshot(&inputs)
	if err != nil || !run.Terminal || inputs.SchemaHash != policy.RunInputSchemaHash || inputs.SnapshotHash != run.Snapshots.InputSnapshotHash || inputs.Team != start.Team || inputs.RunID != run.Selection.RunID {
		return Conditions{}, execution.ExecutionTarget{}, false
	}

	// Snapshot IDs include invocation identity. Compare the request and named
	// values independently from the acceptance specification instead.
	values := map[string]string{}
	for _, v := range inputs.Inputs {
		if v.Name != "hufu.request_acceptance" {
			values[v.Name] = v.ValueHash
		}
	}
	input := digest([]any{contract.Request, inputs.SchemaHash, values})
	acceptance := digest(contract)
	budget := *policy.Cost.MaxRunMicros
	// Keep backend, routing, launch restrictions and non-model policy pinned.
	// The price catalog is model-specific and accounting belongs downstream.
	policy.ConfigurationHash = ""
	policy.Cost.PolicyHash = ""
	policy.Cost.Prices = nil
	policy.Cost.MaxRunMicros = nil
	normalizeModel(&policy, model)
	environment := digest([]any{b.GoVersion, start.Team, start.TeamRevision, model.Backend, policy})
	return Conditions{InputHash: input, AcceptanceHash: acceptance, SourceSHA: b.Revision, EnvironmentHash: environment, MaxRunMicros: budget}, model, input != "" && acceptance != "" && environment != "" && budget > 0
}

// The runtime-bound target proves which model was called. ModelID keeps the
// operator's spelling, so it only has to select that same target.
func profileModel(payload []byte) (execution.ExecutionTarget, bool) {
	var p modelprofile.TelemetryProjection
	if json.Unmarshal(payload, &p) != nil || (p.SchemaVersion != 1 && p.SchemaVersion != 2) || p.InvocationID == "" || p.Provider == "" {
		return execution.ExecutionTarget{}, false
	}
	selector, err := execution.ParseExecutionSelector(p.ExecutionTarget)
	target := execution.ExecutionTarget{Backend: selector.Backend, Model: selector.Model}
	if err != nil || target.Validate() != nil || !selectsTarget(p.ModelID, target.Backend, target) {
		return execution.ExecutionTarget{}, false
	}
	return target, true
}

// selectsTarget resolves a bare selector against defaultBackend, as routing does.
func selectsTarget(raw, defaultBackend string, target execution.ExecutionTarget) bool {
	selector, err := execution.ParseExecutionSelector(raw)
	return err == nil && execution.TargetsEqual(target, execution.ExecutionTarget{Backend: cmp.Or(selector.Backend, defaultBackend), Model: selector.Model})
}

func digest(value any) string {
	raw, err := json.Marshal(value, json.Deterministic(true))
	if err != nil {
		return ""
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256(raw))
}

// A single CLI override can appear in several launch settings. Replace every
// spelling of the observed target. Its backend is pinned separately.
func normalizeModel(policy *team.ExecutionPolicySnapshot, target execution.ExecutionTarget) {
	normalize := func(value *string, defaultBackend string) {
		if selectsTarget(*value, defaultBackend, target) {
			*value = "<observed>"
		}
	}
	for i := range policy.ModelRoutes {
		normalize(&policy.ModelRoutes[i].Model, policy.ModelRoutes[i].Backend)
	}
	// Persisted routes are sorted and deduplicated by their original spelling.
	slices.SortFunc(policy.ModelRoutes, func(a, b team.ExecutionModelRouteSnapshot) int {
		return cmp.Or(cmp.Compare(a.Model, b.Model), cmp.Compare(a.Backend, b.Backend), cmp.Compare(a.ProviderKey, b.ProviderKey))
	})
	policy.ModelRoutes = slices.Compact(policy.ModelRoutes)
	if l := policy.Launch; l != nil {
		for _, field := range []*string{&l.Generation.Model, &l.WorkerModel, &l.CoordinatorModel, &l.SidecarModel, &l.GuardModel, &l.JudgeModel, &l.PlanReviewerModel} {
			normalize(field, policy.DefaultLLMBackend)
		}
		for name, agent := range l.Agents {
			normalize(&agent.Generation.Model, policy.DefaultLLMBackend)
			l.Agents[name] = agent
		}
	}
}
