package team

import (
	"context"
	"fmt"
	"strings"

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

// restrictedSSHSnapshotKey scopes a frozen task snapshot to the agent whose role
// policy produced it. A task can be re-dispatched to a different agent, and
// reusing the first agent's snapshot would silently skip the second agent's
// role restrictions.
func restrictedSSHSnapshotKey(taskID string, def *agent.AgentDef) string {
	agentID := ""
	if def != nil {
		agentID = strings.ToLower(strings.TrimSpace(def.Name))
		if agentID == "" {
			agentID = strings.ToLower(strings.TrimSpace(def.FileAlias))
		}
	}
	return taskID + "\x00" + agentID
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
	snapshotKey := restrictedSSHSnapshotKey(taskID, def)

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
		scope.TaskID = taskID
		if scope.RunID == "" {
			scope.RunID = c.executionRunID
		}
		snap, err = sshpolicy.ResolveSnapshot(inv, digest, invPath, c.restrictedSSH.OperatorPolicy, c.restrictedSSH.TeamPolicy, rolePolicy, scope)
		if err != nil {
			return ctx, fmt.Errorf("resolve restricted SSH snapshot for task %q: %w", taskID, err)
		}
		c.sshSnapshotMu.Lock()
		if existing, ok := c.sshTaskSnapshots[snapshotKey]; ok {
			snap = existing
		} else {
			c.sshTaskSnapshots[snapshotKey] = snap
		}
		c.sshSnapshotMu.Unlock()
	}

	return tools.SetRestrictedSSHContext(ctx, tools.RestrictedSSHContext{
		Runtime:    c.restrictedSSH,
		Snapshot:   snap,
		RolePolicy: rolePolicy,
		TaskID:     taskID,
		Attempt:    attempt,
	}), nil
}
