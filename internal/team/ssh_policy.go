package team

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/sshpolicy"
	"github.com/kjelly/hufu/internal/tools"
)

var defaultRestrictedSSHConflictingTools = map[string]bool{
	"bash":               true,
	"sudo":               true,
	"scp":                true,
	"ssh_disconnect":     true,
	"golang":             true,
	"wait_for":           true,
	"terminal":           true,
	"terminal_start":     true,
	"terminal_write":     true,
	"terminal_wait":      true,
	"terminal_close":     true,
	"terminal_reconcile": true,
	"fetch":              true,
	"download":           true,
	"agentic_fetch":      true,
	"web_search":         true,
	"web_fetch":          true,
	"create_skill":       true,
}

func isRestrictedSSHConflictingTool(name string, extraDenied []string) bool {
	norm := strings.ToLower(strings.TrimSpace(name))
	if defaultRestrictedSSHConflictingTools[norm] {
		return true
	}
	for _, extra := range extraDenied {
		if strings.ToLower(strings.TrimSpace(extra)) == norm && norm != "" {
			return true
		}
	}
	return false
}

// WithOperatorSSHPolicy installs the operator-managed restricted SSH policy.
// It cannot be weakened by team or agent configuration.
func WithOperatorSSHPolicy(op *sshpolicy.OperatorPolicy) CoordinatorOption {
	return func(params *coordinatorParams) error {
		if op == nil {
			return nil
		}
		cp := *op
		params.OperatorSSHPolicy = &cp
		return nil
	}
}

// WithSSHApprovals injects a runtime approval store for mutating restricted SSH operations.
func WithSSHApprovals(store *sshpolicy.ApprovalStore) CoordinatorOption {
	return func(params *coordinatorParams) error {
		params.SSHApprovals = store
		return nil
	}
}

// WithSSHApprovedScope binds the per-invocation approved target/operation scope.
func WithSSHApprovedScope(scope sshpolicy.ApprovedScope) CoordinatorOption {
	return func(params *coordinatorParams) error {
		params.SSHApprovedScope = scope
		return nil
	}
}

func restrictedSSHEnabled(session *TeamSession, op *sshpolicy.OperatorPolicy) bool {
	if op != nil && op.Enabled {
		return true
	}
	if session != nil && session.Config.RestrictedSSH != nil && session.Config.RestrictedSSH.Enabled {
		return true
	}
	return false
}

// ValidateRestrictedSSHTeam rejects implicit tool grants and conflicting tools
// on non-builtin agents when restricted SSH mode is active.
func ValidateRestrictedSSHTeam(session *TeamSession, op *sshpolicy.OperatorPolicy) error {
	if !restrictedSSHEnabled(session, op) || session == nil {
		return nil
	}
	var extraDenied []string
	if op != nil {
		extraDenied = op.DeniedTools
	}
	for name, def := range session.Agents {
		if def == nil {
			continue
		}
		// Skip the built-in generic helper synthesized by LoadTeam when not
		// explicitly declared in the team directory.
		if strings.EqualFold(name, "helper") && def.Role == "worker" && def.RestrictedSSH == nil && strings.TrimSpace(def.Tools) == "" {
			continue
		}
		grant := strings.TrimSpace(def.Tools)
		if grant == "" || strings.EqualFold(grant, "all") {
			return fmt.Errorf("restricted SSH policy forbids implicit or wildcard tools grant on agent %q (%q); declare explicit tools", def.Name, grant)
		}
		for _, field := range strings.Split(grant, ",") {
			toolName := strings.TrimSpace(field)
			if isRestrictedSSHConflictingTool(toolName, extraDenied) {
				return fmt.Errorf("restricted SSH policy rejects conflicting tool %q granted to agent %q", toolName, def.Name)
			}
		}
	}
	return nil
}

func initRestrictedSSHRuntime(params coordinatorParams, observer func(sshpolicy.DecisionRecord)) (*sshpolicy.Runtime, error) {
	if !restrictedSSHEnabled(params.Session, params.OperatorSSHPolicy) {
		return nil, nil
	}
	if err := ValidateRestrictedSSHTeam(params.Session, params.OperatorSSHPolicy); err != nil {
		return nil, err
	}
	var op sshpolicy.OperatorPolicy
	if params.OperatorSSHPolicy != nil {
		op = *params.OperatorSSHPolicy
	}
	var teamPolicy sshpolicy.TeamPolicy
	if params.Session != nil && params.Session.Config.RestrictedSSH != nil {
		teamPolicy = *params.Session.Config.RestrictedSSH
	}
	invPath := op.InventoryPath
	if invPath == "" {
		invPath = teamPolicy.InventoryPath
	}
	if strings.TrimSpace(invPath) == "" {
		return nil, fmt.Errorf("restricted SSH mode is enabled but no inventory_path is configured")
	}
	if _, _, err := sshpolicy.LoadInventoryFile(invPath); err != nil {
		return nil, fmt.Errorf("restricted SSH inventory validation failed: %w", err)
	}
	approvals := params.SSHApprovals
	if approvals == nil {
		approvals = sshpolicy.NewApprovalStore()
	}
	return &sshpolicy.Runtime{
		OperatorPolicy: op,
		TeamPolicy:     teamPolicy,
		Approvals:      approvals,
		Observer:       observer,
	}, nil
}

func (c *Coordinator) restrictedSSHConflictingToolDenial(toolName string) string {
	if c == nil || c.restrictedSSH == nil {
		return ""
	}
	if isRestrictedSSHConflictingTool(toolName, c.restrictedSSH.OperatorPolicy.DeniedTools) {
		return fmt.Sprintf("tool %q is denied by restricted SSH policy because it may execute arbitrary commands or bypass target authorization", toolName)
	}
	return ""
}

// restrictedSSHDowngradeDenial refuses legacy SSH for a task whose durable
// admission was recorded under restricted mode. The recorded binding, not the
// current configuration, decides whether the hardened path stays in force: a
// restart with the policy disabled must not silently widen a task that was
// already bound to the restricted runtime.
func (c *Coordinator) restrictedSSHDowngradeDenial(taskID string) string {
	if c == nil || c.restrictedSSH != nil || strings.TrimSpace(taskID) == "" {
		return ""
	}
	owner := c.restrictedSSHBindingOwner()
	if owner == nil || owner.eventStore == nil {
		return ""
	}
	cache := owner.sshBindings
	if cache == nil {
		return ""
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if !cache.loaded {
		if err := owner.loadRestrictedSSHBindingsLocked(cache); err != nil {
			return fmt.Sprintf("[SSH Denied: %s] the task's recorded restricted SSH admission cannot be verified: %v", sshpolicy.DenialPolicyDrift, err)
		}
	}
	for _, binding := range cache.byKey {
		if binding.TaskID == taskID {
			return fmt.Sprintf("[SSH Denied: %s] task %q was admitted under restricted SSH, but the current configuration disables it; re-enable restricted-ssh instead of falling back to legacy SSH", sshpolicy.DenialNoDowngrade, taskID)
		}
	}
	return ""
}

func restrictedSSHAgentID(def *agent.AgentDef) string {
	if def == nil {
		return ""
	}
	if id := strings.ToLower(strings.TrimSpace(def.Name)); id != "" {
		return id
	}
	return strings.ToLower(strings.TrimSpace(def.FileAlias))
}

// restrictedSSHSnapshotKeyFor scopes a frozen task snapshot to the agent whose
// role policy produced it. A task can be re-dispatched to a different agent, and
// reusing the first agent's snapshot would silently skip the second agent's
// role restrictions.
func restrictedSSHSnapshotKeyFor(taskID, agentID string) string {
	return taskID + "\x00" + agentID
}

const restrictedSSHBindingKind = "restricted_ssh_binding"

// restrictedSSHBinding is the durable authorization anchor for a task's first
// policy snapshot. The snapshot itself is recomputed on demand; this record
// keeps a restarted or resumed session from silently re-resolving the task
// against an inventory or policy that drifted after authorization.
type restrictedSSHBinding struct {
	TaskID        string                  `json:"task_id"`
	Agent         string                  `json:"agent,omitempty"`
	PolicyVersion string                  `json:"policy_version"`
	Scope         sshpolicy.ApprovedScope `json:"scope"`
}

type restrictedSSHBindingCache struct {
	mu     sync.Mutex
	loaded bool
	byKey  map[string]restrictedSSHBinding
}

// sshTaskSnapshotsSnapshot copies the frozen snapshot references so an
// isolated leaf coordinator resolves the same inventory version as its parent
// without sharing the parent's mutex-guarded map.
func (c *Coordinator) sshTaskSnapshotsSnapshot() map[string]*sshpolicy.PolicySnapshot {
	if c == nil {
		return nil
	}
	c.sshSnapshotMu.Lock()
	defer c.sshSnapshotMu.Unlock()
	snapshots := make(map[string]*sshpolicy.PolicySnapshot, len(c.sshTaskSnapshots))
	for key, snap := range c.sshTaskSnapshots {
		snapshots[key] = snap
	}
	return snapshots
}

func (c *Coordinator) bindRestrictedSSHContext(ctx context.Context, def *agent.AgentDef, taskID string, attempt int) (context.Context, error) {
	if c == nil || c.restrictedSSH == nil {
		return ctx, nil
	}
	if taskID == "" {
		taskID, _ = ctx.Value(todoIDKey{}).(string)
	}
	if taskID == "" {
		taskID, _ = ctx.Value(tools.TaskIDKey).(string)
	}
	if attempt <= 0 {
		attempt, _ = ctx.Value(executionAttemptKey{}).(int)
	}

	var rolePolicy sshpolicy.RolePolicy
	if def != nil && def.RestrictedSSH != nil {
		rolePolicy = *def.RestrictedSSH
	}
	agentID := restrictedSSHAgentID(def)
	snapshotKey := restrictedSSHSnapshotKeyFor(taskID, agentID)

	c.sshSnapshotMu.Lock()
	if c.sshTaskSnapshots == nil {
		c.sshTaskSnapshots = make(map[string]*sshpolicy.PolicySnapshot)
	}
	snap, exists := c.sshTaskSnapshots[snapshotKey]
	c.sshSnapshotMu.Unlock()

	if !exists {
		invPath := c.restrictedSSH.OperatorPolicy.InventoryPath
		if invPath == "" {
			invPath = c.restrictedSSH.TeamPolicy.InventoryPath
		}
		loader := c.restrictedSSH.LoadInventory
		if loader == nil {
			loader = sshpolicy.LoadInventoryFile
		}
		inv, digest, err := loader(invPath)
		if err != nil {
			return ctx, fmt.Errorf("load restricted SSH inventory: %w", err)
		}
		scope := c.sshApprovedScope
		if c.HasSSHBatch() {
			entries, err := c.frozenSSHBatch(c.RunInputSnapshot())
			if err != nil {
				return ctx, err
			}
			scope, err = c.sshBatchScope(entries)
			if err != nil {
				return ctx, err
			}
		}
		scope.TaskID = taskID
		if scope.RunID == "" {
			scope.RunID = c.executionRunID
		}
		snap, err = c.admitRestrictedSSHSnapshot(inv, digest, invPath, rolePolicy, scope, taskID, agentID, snapshotKey)
		if err != nil {
			return ctx, err
		}
		c.sshSnapshotMu.Lock()
		if existing, ok := c.sshTaskSnapshots[snapshotKey]; ok {
			snap = existing
		} else {
			c.sshTaskSnapshots[snapshotKey] = snap
		}
		c.sshSnapshotMu.Unlock()
	}

	// Always bind the owner, even for a cached snapshot or a context inherited
	// from another team. Model leaves borrow their parent's audit logger.
	ctx = tools.SetAuditLogger(ctx, c.auditLogger)
	return tools.SetRestrictedSSHContext(ctx, tools.RestrictedSSHContext{
		Runtime:    c.restrictedSSH,
		Snapshot:   snap,
		RolePolicy: rolePolicy,
		TaskID:     taskID,
		Attempt:    attempt,
	}), nil
}

// admitRestrictedSSHSnapshot reuses a durable task binding across process
// restarts. The first admission records the effective policy version and the
// approved scope; later admissions recompute the snapshot from that same
// scope and fail closed when the version no longer matches.
func (c *Coordinator) admitRestrictedSSHSnapshot(inv *sshpolicy.Inventory, digest, invPath string, rolePolicy sshpolicy.RolePolicy, scope sshpolicy.ApprovedScope, taskID, agentID, snapshotKey string) (*sshpolicy.PolicySnapshot, error) {
	if taskID == "" {
		// A task-less call has no durable authorization to anchor; it keeps the
		// in-memory snapshot semantics instead of writing a binding that a later
		// task could not be matched against.
		return sshpolicy.ResolveSnapshot(inv, digest, invPath, c.restrictedSSH.OperatorPolicy, c.restrictedSSH.TeamPolicy, rolePolicy, scope)
	}
	cache := c.sshBindings
	if cache == nil {
		return nil, fmt.Errorf("restricted SSH task binding cache is not initialized")
	}
	owner := c.restrictedSSHBindingOwner()
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if !cache.loaded {
		if err := owner.loadRestrictedSSHBindingsLocked(cache); err != nil {
			return nil, err
		}
	}
	if binding, ok := cache.byKey[snapshotKey]; ok {
		if !sameApprovedScope(binding.Scope, scope) {
			return nil, fmt.Errorf("restricted SSH task %q approval scope changed since it was bound; a new task is required", taskID)
		}
		snap, err := sshpolicy.ResolveSnapshot(inv, digest, invPath, c.restrictedSSH.OperatorPolicy, c.restrictedSSH.TeamPolicy, rolePolicy, binding.Scope)
		if err != nil {
			return nil, fmt.Errorf("restricted SSH task %q policy binding cannot be re-resolved: %w", taskID, err)
		}
		if snap.PolicyVersion != binding.PolicyVersion {
			return nil, fmt.Errorf("restricted SSH task %q policy binding drifted from %s to %s; re-authorization required", taskID, binding.PolicyVersion, snap.PolicyVersion)
		}
		return snap, nil
	}
	snap, err := sshpolicy.ResolveSnapshot(inv, digest, invPath, c.restrictedSSH.OperatorPolicy, c.restrictedSSH.TeamPolicy, rolePolicy, scope)
	if err != nil {
		return nil, fmt.Errorf("resolve restricted SSH snapshot for task %q: %w", taskID, err)
	}
	binding := restrictedSSHBinding{TaskID: taskID, Agent: agentID, PolicyVersion: snap.PolicyVersion, Scope: scope}
	if err := owner.persistRestrictedSSHBindingLocked(binding, snapshotKey); err != nil {
		return nil, err
	}
	if cache.byKey == nil {
		cache.byKey = make(map[string]restrictedSSHBinding)
	}
	cache.byKey[snapshotKey] = binding
	return snap, nil
}

// restrictedSSHBindingOwner returns the coordinator that owns the durable
// event journal and session tree. An isolated model leaf runs with a
// disposable workspace but the same task, so its parent owns the binding.
func (c *Coordinator) restrictedSSHBindingOwner() *Coordinator {
	if c != nil && c.modelFanout != nil && c.modelFanout.parent != nil {
		return c.modelFanout.parent
	}
	return c
}

// sameApprovedScope compares the authorization that produced a binding with
// the caller's current approval. RunID is excluded because a restart supplies
// a new run identity for the same task.
func sameApprovedScope(bound, current sshpolicy.ApprovedScope) bool {
	if bound.TaskID != current.TaskID || bound.MaxTargets != current.MaxTargets {
		return false
	}
	return sameStringSet(bound.ApprovedTargets, current.ApprovedTargets) &&
		sameStringSet(bound.AllowedOperations, current.AllowedOperations)
}

func sameStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	sortedA := slices.Clone(a)
	sortedB := slices.Clone(b)
	slices.Sort(sortedA)
	slices.Sort(sortedB)
	return slices.Equal(sortedA, sortedB)
}

func (c *Coordinator) loadRestrictedSSHBindingsLocked(cache *restrictedSSHBindingCache) error {
	if c.eventStore == nil {
		return fmt.Errorf("restricted SSH task binding requires an initialized event journal")
	}
	events, err := c.eventStore.ReadEvents()
	if err != nil {
		return fmt.Errorf("read restricted SSH task bindings: %w", err)
	}
	tree, err := c.loadJournalSessionTree(context.Background(), c.session.Workspace)
	if err != nil {
		return fmt.Errorf("load restricted SSH task binding session tree: %w", err)
	}
	lineage, err := ProjectValidatedEventsForBranch(events, tree, c.activeBranchID())
	if err != nil {
		return fmt.Errorf("project restricted SSH task bindings: %w", err)
	}
	bindings := make(map[string]restrictedSSHBinding)
	for _, event := range lineage {
		if event.Type != string(EventPolicyDecision) {
			continue
		}
		var payload struct {
			Kind          string                  `json:"kind"`
			TaskID        string                  `json:"task_id"`
			Agent         string                  `json:"agent"`
			PolicyVersion string                  `json:"policy_version"`
			Scope         sshpolicy.ApprovedScope `json:"scope"`
		}
		if err := json.Unmarshal(event.Payload, &payload); err != nil || payload.Kind != restrictedSSHBindingKind {
			continue
		}
		if strings.TrimSpace(payload.TaskID) == "" || strings.TrimSpace(payload.PolicyVersion) == "" || payload.Scope.TaskID != payload.TaskID {
			return fmt.Errorf("restricted SSH task binding event %s is incomplete", event.ID)
		}
		key := restrictedSSHSnapshotKeyFor(payload.TaskID, payload.Agent)
		if existing, ok := bindings[key]; ok && existing.PolicyVersion != payload.PolicyVersion {
			return fmt.Errorf("conflicting restricted SSH task bindings for task %q", payload.TaskID)
		}
		bindings[key] = restrictedSSHBinding{
			TaskID:        payload.TaskID,
			Agent:         payload.Agent,
			PolicyVersion: payload.PolicyVersion,
			Scope:         payload.Scope,
		}
	}
	cache.byKey = bindings
	cache.loaded = true
	return nil
}

func (c *Coordinator) persistRestrictedSSHBindingLocked(binding restrictedSSHBinding, snapshotKey string) error {
	payload, err := json.Marshal(struct {
		Kind          string                  `json:"kind"`
		TaskID        string                  `json:"task_id"`
		Agent         string                  `json:"agent,omitempty"`
		PolicyVersion string                  `json:"policy_version"`
		Scope         sshpolicy.ApprovedScope `json:"scope"`
	}{
		Kind:          restrictedSSHBindingKind,
		TaskID:        binding.TaskID,
		Agent:         binding.Agent,
		PolicyVersion: binding.PolicyVersion,
		Scope:         binding.Scope,
	})
	if err != nil {
		return fmt.Errorf("marshal restricted SSH task binding: %w", err)
	}
	emitted, err := c.emitEventOnce(fmt.Sprintf("restricted-ssh-binding:%x", sha256.Sum256([]byte(snapshotKey))), RunEvent{
		Type:    string(EventPolicyDecision),
		Actor:   "coordinator",
		TaskID:  binding.TaskID,
		Payload: payload,
	})
	if err != nil {
		return fmt.Errorf("persist restricted SSH task %q binding: %w", binding.TaskID, err)
	}
	if !emitted {
		return fmt.Errorf("restricted SSH task %q binding was already recorded with a different policy", binding.TaskID)
	}
	return nil
}
