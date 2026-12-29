package evalharness

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"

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
	var model, provider string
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
			var p modelprofile.TelemetryProjection
			if json.Unmarshal(e.Payload, &p) != nil || (p.SchemaVersion != 1 && p.SchemaVersion != 2) || p.InvocationID == "" || p.ModelID == "" || p.Provider == "" || (model != "" && (model != p.ModelID || provider != p.Provider)) {
				return Conditions{}, "", false
			}
			model, provider = p.ModelID, p.Provider
		case "acceptance_contract_modified":
			return Conditions{}, "", false
		}
	}
	b := start.HufuBuild
	if b == nil || b.Modified == nil || *b.Modified || b.GoVersion == "" || start.TeamRevision == "" || len(b.Revision) != 40 || model == "" {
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
	for i, route := range policy.ModelRoutes {
		if route.Model == model {
			policy.ModelRoutes[i].Model = ""
		}
	}
	if l := policy.Launch; l != nil {
		if l.Generation.Model == model {
			l.Generation.Model = ""
		}
		if l.WorkerModel == model {
			l.WorkerModel = ""
		}
	}
	environment := digest([]any{b.GoVersion, start.Team, start.TeamRevision, provider, policy})
	return Conditions{InputHash: input, AcceptanceHash: acceptance, SourceSHA: b.Revision, EnvironmentHash: environment, MaxRunMicros: budget}, model, input != "" && acceptance != "" && environment != "" && budget > 0
}

func digest(value any) string {
	raw, err := json.Marshal(value, json.Deterministic(true))
	if err != nil {
		return ""
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256(raw))
}
