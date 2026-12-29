package evalharness

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"

	"github.com/kjelly/hufu/internal/execution"
	"github.com/kjelly/hufu/internal/inspect"
	"github.com/kjelly/hufu/internal/modelprofile"
	"github.com/kjelly/hufu/internal/team"
)

// Require direct evidence for one model and one frozen request. Inherited
// snapshots, mixed models and revised contracts cannot prove a fixed trial.
func runConditions(run inspect.EconomicsComparedRun, events []team.RunEvent) (Conditions, string, bool) {
	var start team.LifecycleEventPayload
	var inputs team.RunInputSnapshot
	var policy team.ExecutionPolicySnapshot
	var model observedModel
	for _, e := range events {
		switch team.EventType(e.Type) {
		case team.EventRunStarted:
			if start.HufuBuild != nil || json.Unmarshal(e.Payload, &start) != nil {
				return Conditions{}, "", false
			}
		case team.EventRunInputsResolved:
			if inputs.ID != "" || json.Unmarshal(e.Payload, &inputs) != nil {
				return Conditions{}, "", false
			}
		case team.EventExecutionPolicySnapshot:
			if policy.ConfigurationHash != "" || json.Unmarshal(e.Payload, &policy) != nil {
				return Conditions{}, "", false
			}
		case team.EventModelProfileResolved:
			current, ok := profileModel(e.Payload)
			if !ok || (model.name != "" && model != current) {
				return Conditions{}, "", false
			}
			model = current
		case "acceptance_contract_modified":
			return Conditions{}, "", false
		}
	}
	b := start.HufuBuild
	if b == nil || b.Modified == nil || *b.Modified || b.GoVersion == "" || start.TeamRevision == "" || len(b.Revision) != 40 || model.name == "" {
		return Conditions{}, "", false
	}
	if _, err := hex.DecodeString(b.Revision); err != nil {
		return Conditions{}, "", false
	}
	if policy.ConfigurationHash != run.Snapshots.PolicyHash || team.ValidateExecutionPolicySnapshot(&policy) != nil || policy.Cost == nil || policy.Cost.MaxRunMicros == nil {
		return Conditions{}, "", false
	}
	contract, err := team.RequestAcceptanceContractFromSnapshot(&inputs)
	if err != nil || !run.Terminal || inputs.SchemaHash != policy.RunInputSchemaHash || inputs.SnapshotHash != run.Snapshots.InputSnapshotHash || inputs.Team != start.Team || inputs.RunID != run.Selection.RunID {
		return Conditions{}, "", false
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
	normalizeModel(&policy, model.backend, model.name)
	environment := digest([]any{b.GoVersion, start.Team, start.TeamRevision, model.provider, model.backend, policy})
	return Conditions{InputHash: input, AcceptanceHash: acceptance, SourceSHA: b.Revision, EnvironmentHash: environment, MaxRunMicros: budget}, model.name, input != "" && acceptance != "" && environment != "" && budget > 0
}

type observedModel struct{ name, provider, backend string }

func profileModel(payload []byte) (observedModel, bool) {
	var p modelprofile.TelemetryProjection
	if json.Unmarshal(payload, &p) != nil || (p.SchemaVersion != 1 && p.SchemaVersion != 2) || p.InvocationID == "" || p.ModelID == "" || p.Provider == "" {
		return observedModel{}, false
	}
	result := observedModel{p.ModelID, p.Provider, p.Provider}
	if p.ExecutionTarget != "" {
		target, err := execution.ParseExecutionSelector(p.ExecutionTarget)
		if err != nil || target.Backend == "" || !strings.EqualFold(target.Model, p.ModelID) {
			return observedModel{}, false
		}
		result.name, result.backend = target.Model, target.Backend
	}
	return result, true
}

func digest(value any) string {
	raw, err := json.Marshal(value, json.Deterministic(true))
	if err != nil {
		return ""
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256(raw))
}

// A single CLI override can appear in several launch settings. Preserve
// unrelated targets and the backend, including in qualified selectors.
func normalizeModel(policy *team.ExecutionPolicySnapshot, backend, model string) {
	normalize := func(value string) string {
		switch value {
		case model:
			return "<observed>"
		case backend + "/" + model:
			return backend + "/<observed>"
		default:
			return value
		}
	}
	for i, route := range policy.ModelRoutes {
		if route.Backend == backend {
			policy.ModelRoutes[i].Model = normalize(route.Model)
		}
	}
	// Persisted routes are sorted by their original model names.
	slices.SortFunc(policy.ModelRoutes, func(a, b team.ExecutionModelRouteSnapshot) int {
		return cmp.Or(cmp.Compare(a.Model, b.Model), cmp.Compare(a.Backend, b.Backend), cmp.Compare(a.ProviderKey, b.ProviderKey))
	})
	if l := policy.Launch; l != nil {
		for _, field := range []*string{&l.Generation.Model, &l.WorkerModel, &l.CoordinatorModel, &l.SidecarModel, &l.GuardModel, &l.JudgeModel, &l.PlanReviewerModel} {
			*field = normalize(*field)
		}
		for name, agent := range l.Agents {
			agent.Generation.Model = normalize(agent.Generation.Model)
			l.Agents[name] = agent
		}
	}
}
