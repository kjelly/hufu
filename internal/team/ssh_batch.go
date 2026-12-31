package team

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"slices"
	"strings"

	"github.com/kjelly/hufu/internal/sshpolicy"
	"github.com/kjelly/hufu/internal/tools"
	"golang.org/x/crypto/ssh"
)

// The operator supplies all operations. A trusted adapter names only the
// contracts and probes used to implement them.
type sshBatchEntry struct {
	Target    string         `json:"target_id"`
	Operation string         `json:"operation_id"`
	Params    map[string]any `json:"params"`
}

type sshBatchStage struct {
	Receipted bool   `json:"receipted_change,omitempty"`
	Baseline  string `json:"baseline_contract"`
	Plan      string `json:"plan_contract"`
	Review    string `json:"review_contract"`
	Dispatch  string `json:"dispatch_contract"`
	Check     string `json:"check_contract"`
	Probe     string `json:"probe"`
	Lines     int    `json:"max_lines"`
}

type sshBatch struct {
	Entries  []sshBatchEntry `json:"batch"`
	Stages   []sshBatchStage `json:"stages"`
	Scope    string          `json:"scope_contract"`
	Complete string          `json:"complete_contract"`
	Report   string          `json:"report_contract"`
}

func isSSHBatchAction(t TaskDef) bool { return t.Action != nil && t.Action.Type == "prepare_ssh_batch" }

// HasSSHBatch identifies workflows whose terminal response is a native batch report.
func (c *Coordinator) HasSSHBatch() bool {
	return c != nil && c.session != nil && slices.ContainsFunc(c.session.ContractTasks, isSSHBatchAction)
}

func (c *Coordinator) frozenSSHBatch(snapshot *RunInputSnapshot) ([]sshBatchEntry, error) {
	if snapshot == nil || ValidateRunInputSnapshot(snapshot) != nil {
		return nil, fmt.Errorf("invalid SSH batch snapshot")
	}
	for _, task := range c.session.ContractTasks {
		if !isSSHBatchAction(task) {
			continue
		}
		for _, b := range task.Action.InputBindings {
			if b.Target != "/batch" {
				continue
			}
			for _, in := range snapshot.Inputs {
				var entries []sshBatchEntry
				if in.Name == b.Input && (in.Source == RunInputSourceCLI || in.Source == RunInputSourceFile) && json.Unmarshal(in.CanonicalValue, &entries) == nil && len(entries) > 0 {
					return entries, nil
				}
			}
		}
	}
	return nil, fmt.Errorf("SSH batch requires explicit ordered operator input")
}

// Never turn a larger operator allowlist into permission to add a host.
func (c *Coordinator) sshBatchScope(entries []sshBatchEntry) (sshpolicy.ApprovedScope, error) {
	scope := c.sshApprovedScope
	limit := max(1, c.restrictedSSH.OperatorPolicy.MaxTargets)
	if len(entries) > limit {
		return scope, fmt.Errorf("SSH batch exceeds operator max_targets %d", limit)
	}
	var ids []string
	for _, entry := range entries {
		if entry.Target == "" || slices.Contains(ids, entry.Target) || (scope.ApprovedTargets != nil && !slices.Contains(scope.ApprovedTargets, entry.Target)) {
			return scope, fmt.Errorf("duplicate or unauthorized SSH target %q", entry.Target)
		}
		ids = append(ids, entry.Target)
	}
	scope.ApprovedTargets = ids
	return scope, nil
}

func (c *Coordinator) batchPolicy(entries []sshBatchEntry) (*sshpolicy.PolicySnapshot, string, error) {
	scope, err := c.sshBatchScope(entries)
	if err != nil {
		return nil, "", err
	}
	rt := c.restrictedSSH
	path := rt.OperatorPolicy.InventoryPath
	inv, digest, err := sshpolicy.LoadInventoryFile(path)
	if err != nil {
		return nil, "", err
	}
	policy, err := sshpolicy.ResolveSnapshot(inv, digest, path, rt.OperatorPolicy, rt.TeamPolicy, sshpolicy.RolePolicy{}, scope)
	if err != nil {
		return nil, "", err
	}
	var environment string
	endpoints := map[netip.AddrPort]bool{}
	keys := map[string]bool{}
	identities := []string{policy.PolicyVersion}
	for _, e := range entries {
		host, ok := policy.Targets[e.Target]
		addr, err := netip.ParseAddr(host.Endpoint)
		endpoint := netip.AddrPortFrom(addr.Unmap(), uint16(host.Port))
		if !ok || err != nil || endpoints[endpoint] || (environment != "" && environment != host.Environment) {
			return nil, "", fmt.Errorf("SSH batch requires distinct authorized endpoints in one environment")
		}
		environment = host.Environment
		endpoints[endpoint] = true
		for _, pin := range host.HostKeys {
			key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(pin))
			if err != nil || keys[string(key.Marshal())] {
				return nil, "", fmt.Errorf("SSH batch requires distinct pinned host identities")
			}
			keys[string(key.Marshal())] = true
		}
		path, err := sshpolicy.ResolveCredentialPath(host.CredentialRef, rt.OperatorPolicy.Credentials)
		if err != nil {
			return nil, "", err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, "", err
		}
		signer, err := ssh.ParsePrivateKey(data)
		if err != nil {
			return nil, "", fmt.Errorf("unusable SSH credential for %q", host.TargetID)
		}
		identities = append(identities, ssh.FingerprintSHA256(signer.PublicKey()))
	}
	binding, err := hashCanonicalAssertionValue(identities)
	return policy, binding, err
}

func (b sshBatch) validate(policy *sshpolicy.PolicySnapshot) error {
	if len(b.Stages) != len(b.Entries) || b.Scope == "" || b.Report == "" || b.Complete == "" {
		return fmt.Errorf("incomplete SSH batch stages")
	}
	used := map[string]bool{b.Scope: true, b.Report: true, b.Complete: true}
	for i, e := range b.Entries {
		s := b.Stages[i]
		op := policy.Operations[e.Operation]
		if !policy.TargetOperations[e.Target][e.Operation] || e.Params == nil || s.Lines <= 0 {
			return fmt.Errorf("unauthorized SSH operation at position %d", i+1)
		}
		ids := []string{s.Baseline}
		params := maps.Clone(e.Params)
		if s.Probe != "" {
			ids = append(ids, s.Plan, s.Review, s.Dispatch, s.Check)
			probe := policy.Operations[s.Probe]
			if !policy.AllowMutations || op.Mode != sshpolicy.OperationModeMutating || !policy.TargetOperations[e.Target][s.Probe] || probe.Mode != sshpolicy.OperationModeReadOnly {
				return fmt.Errorf("unauthorized SSH change or probe at position %d", i+1)
			}
			if _, _, err := sshpolicy.ValidateOperationParams(probe, params); err != nil {
				return err
			}
			// Validate the operation schema locally. The real condition is supplied
			// only by the receipt-backed baseline, never by the operator or planner.
			params["expected_instance_id"] = "preflight"
			params["expected_healthy"] = true
		} else if op.Mode != sshpolicy.OperationModeReadOnly {
			return fmt.Errorf("missing SSH change protocol")
		}
		if _, _, err := sshpolicy.ValidateOperationParams(op, params); err != nil {
			return err
		}
		for _, id := range ids {
			if id == "" || used[id] {
				return fmt.Errorf("missing or reused SSH batch contract")
			}
			used[id] = true
		}
	}
	return nil
}

func (b sshBatch) confirm(ctx context.Context, p *sshpolicy.PolicySnapshot, from int) error {
	var q strings.Builder
	fmt.Fprintf(&q, "Confirm ordered SSH batch in %q, starting at position %d. Stop on the first failure, denial, timeout, revocation, cancellation or unknown result. No rollback or retry. Changes require separate approvals.\n", p.Targets[b.Entries[0].Target].Environment, from+1)
	for i, e := range b.Entries {
		fmt.Fprintf(&q, "%d. %s\n", i+1, stringifyFactValue(e))
	}
	return askSSHApproval(ctx, q.String(), "Confirm batch")
}

type sshBatchAccess struct{}

// Check the entire frozen authorization again at the tool boundary. An
// operator may have changed credentials or revoked another member while
// the approval dialog was open.
func (c *Coordinator) checkSSHBatchAccess(ctx context.Context) error {
	if !c.HasSSHBatch() {
		return nil
	}
	original, _ := ctx.Value(sshBatchAccess{}).(sshBatchPermit)
	if original.binding == "" || ctx.Err() != nil {
		return fmt.Errorf("SSH batch requires a confirmed native step")
	}
	entries, err := c.frozenSSHBatch(c.RunInputSnapshot())
	if err != nil {
		return err
	}
	policy, binding, err := c.batchPolicy(entries)
	if err != nil || !equalJSONValues(entries, original.batch.Entries) {
		return fmt.Errorf("SSH batch scope changed before connection")
	}
	current, err := c.authorizeSSHBatch(ctx, original.batch, policy, binding, false)
	if err != nil {
		return err
	}
	if current.binding != original.binding {
		return fmt.Errorf("SSH batch authorization changed before connection")
	}
	return nil
}

func (c *Coordinator) executeSSHBatch(ctx context.Context, x sshChangeAttempt, prepared ActionResult) (ActionResult, error) {
	if c.EventStore() == nil || !c.phaseWorkflow.Enabled() || x.task.CatalogAction != nil || c.restrictedSSH == nil || !c.restrictedSSH.OperatorPolicy.Enabled || c.maxConcurrent != 1 || c.session.Config.MaxConcurrent != 1 {
		return ActionResult{}, fmt.Errorf("SSH batch requires serial restricted execution and a journal")
	}
	snapshot := c.RunInputSnapshot()
	entries, err := c.frozenSSHBatch(snapshot)
	if err != nil {
		return ActionResult{}, err
	}
	raw, err := json.Marshal(prepared.Outputs)
	var b sshBatch
	if err != nil || json.Unmarshal(raw, &b) != nil || !equalJSONValues(entries, b.Entries) || x.task.RunInputSnapshotID != snapshot.ID || x.task.RunInputSnapshotHash != snapshot.SnapshotHash || len(x.task.ActionInputBindings) == 0 {
		return ActionResult{}, fmt.Errorf("SSH batch differs from frozen input")
	}
	if err := c.validateMaterializedActionIdentity(x.task); err != nil {
		return ActionResult{}, err
	}
	policy, binding, err := c.batchPolicy(entries)
	if err != nil {
		return ActionResult{}, err
	}
	if err := b.validate(policy); err != nil {
		return ActionResult{}, err
	}
	if err := c.recheckSSHReads(snapshot); err != nil {
		return ActionResult{}, err
	}
	def, _, err := c.AgentPool().ResolveAgentName(x.task.Agent)
	if err != nil {
		return ActionResult{}, err
	}
	ctx, err = c.bindRestrictedSSHContext(ctx, def, x.id, x.attempt)
	if err != nil {
		return ActionResult{}, err
	}
	admitted, ok := tools.GetRestrictedSSHContext(ctx)
	if !ok || admitted.Snapshot == nil || admitted.Snapshot.InventoryDigest != policy.InventoryDigest {
		return ActionResult{}, fmt.Errorf("SSH batch inventory mismatch")
	}
	x.snap = admitted.Snapshot
	x.branch = c.activeBranchID()
	scope := x.task.ContractID == b.Scope && c.phaseWorkflow.State() == PhasePrepare
	if scope {
		if err := c.checkSSHBatchRoles(b); err != nil {
			return ActionResult{}, err
		}
	}
	permit, err := c.authorizeSSHBatch(ctx, b, policy, binding, scope)
	if err != nil {
		return ActionResult{}, err
	}
	if scope {
		prepared.Outputs["binding"] = permit.binding
		if permit.grant != nil {
			return prepared, nil
		}
		if err := b.confirm(ctx, policy, 0); err != nil {
			return ActionResult{}, err
		}
		return prepared, nil
	}
	accepted, original, err := c.acceptedSSHBatch(ctx, snapshot)
	if err != nil {
		return ActionResult{}, err
	}
	if original != permit.binding || !equalJSONValues(accepted, b) {
		return ActionResult{}, fmt.Errorf("SSH batch scope, credentials or authorization changed")
	}
	ctx, cancel := c.withSSHBatchPermit(ctx, permit)
	defer cancel()
	return c.runSSHBatchStage(ctx, x, b)
}

func (c *Coordinator) runSSHBatchStage(ctx context.Context, x sshChangeAttempt, b sshBatch) (ActionResult, error) {
	id := x.task.ContractID
	for i, s := range b.Stages {
		if id == s.Baseline || id == s.Dispatch || id == s.Check {
			if c.phaseWorkflow.State() != PhaseExecute || len(x.task.Execution.Steps) != 1 || ctx.Err() != nil {
				return ActionResult{}, fmt.Errorf("SSH batch requires a single active step")
			}
			x.sshChange = b.change(i)
			x.bindSSHGrant(ctx)
			if err := c.checkSSHBatchPosition(ctx, x); err != nil {
				return ActionResult{}, err
			}
			if id == s.Baseline {
				return c.inspectSSHBatchEntry(ctx, x, s)
			}
			if s.Probe == "" || !x.snap.TargetOperations[x.Target][s.Probe] {
				return ActionResult{}, fmt.Errorf("unauthorized SSH probe")
			}
			return c.runSSHChangeStage(ctx, x, ActionResult{})
		}
		if err := c.verifySSHBatchEntry(ctx, b, i); err != nil {
			return ActionResult{}, fmt.Errorf("SSH batch stopped at position %d: %w", i+1, err)
		}
	}
	if (id == b.Complete && c.phaseWorkflow.State() == PhaseExecute) || (id == b.Report && c.phaseWorkflow.State() == PhaseVerify) {
		return ActionResult{Outputs: map[string]any{"verified": true, "count": len(b.Entries)}}, nil
	}
	return ActionResult{}, fmt.Errorf("undeclared SSH batch stage")
}

func (c *Coordinator) inspectSSHBatchEntry(ctx context.Context, x sshChangeAttempt, s sshBatchStage) (ActionResult, error) {
	step := x.task.Execution.Steps[0]
	if step.Tool != "ssh" || step.Effect != ExecutionEffectRead || len(step.Input) != 1 || step.Input["source"] != "batch" || len(step.Outputs)+len(step.References) != 0 || x.task.SideEffect != SideEffectNone || x.snap.AllowMutations {
		return ActionResult{}, fmt.Errorf("expected declared read-only SSH batch step")
	}
	if s.Probe != "" {
		step.Input = map[string]any{"operation_id": s.Probe}
		x.task.Execution.Steps = []ExecutionStep{step}
		return c.runSSHChangeStage(ctx, x, ActionResult{})
	}
	step.Input = x.input(x.Operation, x.Params)
	observation := x.input(x.Operation, x.Params)
	if err := c.runSSHRead(ctx, x.task, x.id, x.attempt, step, s.Lines, observation); err != nil {
		return ActionResult{}, err
	}
	return ActionResult{Outputs: map[string]any{"baseline": observation}}, nil
}

func (c *Coordinator) verifySSHBatchEntry(ctx context.Context, b sshBatch, i int) error {
	s, e := b.Stages[i], b.Entries[i]
	contract, field := s.Baseline, "baseline"
	if s.Probe != "" {
		contract, field = s.Check, "outcome"
	}
	value, item, _, err := c.resolveVerifiedRuntimeOutput(ctx, FactRef{TaskID: contract}, field)
	if err != nil {
		return err
	}
	data, ok := value.(map[string]any)
	if !ok || item.ContractID != contract || data["target_id"] != e.Target || data["operation_id"] != e.Operation || stringifyFactValue(data["params"]) != stringifyFactValue(e.Params) || data["receipt_id"] == nil || (s.Probe != "" && item.TypedResult.RuntimeOutputs["verified"] != true) {
		return fmt.Errorf("missing or mismatched SSH result for %q", e.Target)
	}
	return nil
}

// An inspector, executor or verifier may narrow the operator grants. Verify
// those intersections for all positions before the first network call.
func (c *Coordinator) checkSSHBatchRoles(b sshBatch) error {
	scope, err := c.sshBatchScope(b.Entries)
	if err != nil {
		return err
	}
	rt := c.restrictedSSH
	path := rt.OperatorPolicy.InventoryPath
	inv, digest, err := sshpolicy.LoadInventoryFile(path)
	if err != nil {
		return err
	}
	for i, s := range b.Stages {
		e := b.Entries[i]
		required := map[string][]string{s.Baseline: {e.Operation}}
		if s.Probe != "" {
			required[s.Baseline] = []string{s.Probe}
			required[s.Dispatch] = []string{s.Probe, e.Operation}
			required[s.Check] = []string{s.Probe}
		}
		for id, ops := range required {
			index := slices.IndexFunc(c.session.ContractTasks, func(t TaskDef) bool { return t.ID == id && isSSHBatchAction(t) })
			if index < 0 {
				return fmt.Errorf("missing SSH batch contract %q", id)
			}
			def, _, err := c.AgentPool().ResolveAgentName(c.session.ContractTasks[index].Agent)
			if err != nil || def.RestrictedSSH == nil || def.NoNet || def.ForceMCP || !slices.Contains(strings.Split(def.Tools, ","), "ssh") {
				return fmt.Errorf("missing restricted SSH role for %q", id)
			}
			snap, err := sshpolicy.ResolveSnapshot(inv, digest, path, rt.OperatorPolicy, rt.TeamPolicy, *def.RestrictedSSH, scope)
			if err != nil {
				return err
			}
			for _, op := range ops {
				if !snap.TargetOperations[e.Target][op] {
					return fmt.Errorf("role for %q cannot execute %q on %q", id, op, e.Target)
				}
			}
		}
	}
	return nil
}

// Even a stale coordinator request for an earlier position must not open a
// new connection. The only permitted step after intent is verification.
func (c *Coordinator) checkSSHBatchPosition(ctx context.Context, x sshChangeAttempt) error {
	for _, item := range c.taskTracker.TodoList().Items() {
		if item.RunInputSnapshotID == x.task.RunInputSnapshotID && item.ID != x.id && item.ContractID == x.task.ContractID && item.Status == TaskDone {
			return fmt.Errorf("SSH batch stage already completed")
		}
	}
	if x.task.ContractID != x.Baseline && x.task.ContractID != x.Dispatch {
		return nil
	}
	events, err := c.readActiveLineageEvents(ctx)
	if err != nil {
		return err
	}
	for _, event := range events {
		if event.IdempotencyKey == x.intentKey() {
			return fmt.Errorf("SSH batch intent already consumed; reconcile before continuing")
		}
	}
	return nil
}
