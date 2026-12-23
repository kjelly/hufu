package sshpolicy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

// ResolveSnapshot computes the effective restricted SSH policy snapshot as the
// intersection of inventory, operator, team, role, and approved task scope.
// The default target cap is 1; expanding beyond 1 requires explicit MaxTargets > 1
// and explicit per-target entries in scope.ApprovedTargets.
func ResolveSnapshot(inv *Inventory, invDigest, invPath string, op OperatorPolicy, team TeamPolicy, role RolePolicy, scope ApprovedScope) (*PolicySnapshot, error) {
	if err := op.validateGrants(); err != nil {
		return nil, err
	}
	if err := team.validateGrants(); err != nil {
		return nil, err
	}
	if err := role.validateGrants(); err != nil {
		return nil, err
	}
	if err := scope.validateGrants(); err != nil {
		return nil, err
	}
	if err := ValidateInventory(inv); err != nil {
		return nil, err
	}

	revokedTargets := toSet(inv.Revoked.TargetIDs)
	revokedOps := toSet(inv.Revoked.OperationIDs)

	opsByID := make(map[string]OperationSpec, len(inv.Operations))
	for _, spec := range inv.Operations {
		if revokedOps[spec.OperationID] {
			continue
		}
		opsByID[spec.OperationID] = cloneOperationSpec(spec)
	}

	allowMutations := team.AllowMutations
	if role.AllowMutations != nil && !*role.AllowMutations {
		allowMutations = false
	}

	effectiveCap := resolveEffectiveMaxTargets(op.MaxTargets, team.MaxTargets, role.MaxTargets, scope.MaxTargets)

	// Build candidate targets allowed by all policy layers.
	admittedTargets := make(map[string]TargetSpec)
	admittedTargetOps := make(map[string]map[string]bool)
	admittedOps := make(map[string]OperationSpec)

	opTargets := optionalSet(op.AllowedTargets)
	teamTargets := optionalSet(team.AllowedTargets)
	roleTargets := optionalSet(role.AllowedTargets)
	scopeTargets := optionalSet(scope.ApprovedTargets)

	opEnvs := optionalSet(op.AllowedEnvironments)
	teamEnvs := optionalSet(team.AllowedEnvironments)
	roleEnvs := optionalSet(role.AllowedEnvironments)

	opOps := optionalSet(op.AllowedOperations)
	teamOps := optionalSet(team.AllowedOperations)
	roleOps := optionalSet(role.AllowedOperations)
	scopeOps := optionalSet(scope.AllowedOperations)

	inventoryTargets := make(map[string]TargetSpec, len(inv.Targets))
	for _, t := range inv.Targets {
		inventoryTargets[t.TargetID] = t
	}

	// Validate explicit scope.ApprovedTargets requests against the intersection and cap.
	if len(scope.ApprovedTargets) > 0 {
		uniqueScopeTargets := toSet(scope.ApprovedTargets)
		if len(uniqueScopeTargets) > effectiveCap {
			return nil, fmt.Errorf("approved_targets count %d exceeds effective max_targets %d", len(uniqueScopeTargets), effectiveCap)
		}
	}

	for _, t := range inv.Targets {
		if revokedTargets[t.TargetID] {
			continue
		}
		if !inOptionalSet(opTargets, t.TargetID) ||
			!inOptionalSet(teamTargets, t.TargetID) ||
			!inOptionalSet(roleTargets, t.TargetID) ||
			!inOptionalSet(scopeTargets, t.TargetID) {
			continue
		}
		if !inOptionalSet(opEnvs, t.Environment) ||
			!inOptionalSet(teamEnvs, t.Environment) ||
			!inOptionalSet(roleEnvs, t.Environment) {
			continue
		}

		allowedForTarget := make(map[string]bool)
		for _, opID := range t.AllowedOperations {
			spec, ok := opsByID[opID]
			if !ok {
				continue
			}
			if !inOptionalSet(opOps, opID) ||
				!inOptionalSet(teamOps, opID) ||
				!inOptionalSet(roleOps, opID) ||
				!inOptionalSet(scopeOps, opID) {
				continue
			}
			if spec.Mode == OperationModeMutating && !allowMutations {
				continue
			}
			allowedForTarget[opID] = true
			admittedOps[opID] = spec
		}
		if len(allowedForTarget) == 0 {
			continue
		}
		admittedTargets[t.TargetID] = cloneTargetSpec(t)
		admittedTargetOps[t.TargetID] = allowedForTarget
	}

	// An explicitly approved target must remain usable under operator and team
	// policy; otherwise the approval is a misconfiguration the operator should
	// see. A narrower role may legitimately use only part of the task's
	// approval, so role restrictions alone do not invalidate it.
	approval := targetApproval{
		approved:       scope.ApprovedTargets,
		admitted:       admittedTargets,
		inventory:      inventoryTargets,
		ops:            opsByID,
		opTargets:      opTargets,
		teamTargets:    teamTargets,
		opEnvs:         opEnvs,
		teamEnvs:       teamEnvs,
		opOps:          opOps,
		teamOps:        teamOps,
		scopeOps:       scopeOps,
		revokedTargets: revokedTargets,
		revokedOps:     revokedOps,
		teamMutations:  team.AllowMutations,
	}
	if err := approval.validate(); err != nil {
		return nil, err
	}
	if len(admittedTargets) > effectiveCap {
		return nil, fmt.Errorf("effective admitted targets (%d) exceed max_targets (%d); specify approved_targets to bind task scope or raise max_targets explicitly", len(admittedTargets), effectiveCap)
	}

	// Raising the cap must not widen a task's authorization to inventory
	// targets that were never explicitly approved. Any admission of more than
	// one target therefore needs an explicit approved_targets list; a later
	// inventory edit cannot add a second target to an unbounded scope.
	if len(admittedTargets) > 1 && len(scopeTargets) == 0 {
		return nil, fmt.Errorf("effective admitted targets (%d) require explicit approved_targets; max_targets alone must not widen task scope", len(admittedTargets))
	}

	credentialPaths := make(map[string]string, len(admittedTargets))
	for id, target := range admittedTargets {
		credentialPaths[id] = op.Credentials[target.CredentialRef]
	}

	snap := &PolicySnapshot{
		Targets:          admittedTargets,
		Operations:       admittedOps,
		TargetOperations: admittedTargetOps,
		CredentialPaths:  credentialPaths,
		MaxTargets:       effectiveCap,
		AllowMutations:   allowMutations,
		TaskID:           scope.TaskID,
		RunID:            scope.RunID,
		InventoryPath:    invPath,
		InventoryDigest:  invDigest,
		InventoryVersion: inv.Version,
	}
	snap.PolicyVersion = computePolicyVersion(snap)
	return snap, nil
}

// targetApproval validates explicit task approvals against the operator and
// team layers.
type targetApproval struct {
	approved       []string
	admitted       map[string]TargetSpec
	inventory      map[string]TargetSpec
	ops            map[string]OperationSpec
	opTargets      map[string]bool
	teamTargets    map[string]bool
	opEnvs         map[string]bool
	teamEnvs       map[string]bool
	opOps          map[string]bool
	teamOps        map[string]bool
	scopeOps       map[string]bool
	revokedTargets map[string]bool
	revokedOps     map[string]bool
	teamMutations  bool
}

func (a targetApproval) validate() error {
	for _, reqID := range a.approved {
		if _, ok := a.admitted[reqID]; ok {
			continue
		}
		target, ok := a.inventory[reqID]
		if !ok || a.revokedTargets[reqID] ||
			!inOptionalSet(a.opTargets, reqID) || !inOptionalSet(a.teamTargets, reqID) ||
			!inOptionalSet(a.opEnvs, target.Environment) || !inOptionalSet(a.teamEnvs, target.Environment) {
			return fmt.Errorf("approved target %q is not permitted by operator or team policy", reqID)
		}
		if !a.usableOperation(target) {
			return fmt.Errorf("approved target %q has no operation permitted by operator or team policy", reqID)
		}
	}
	return nil
}

func (a targetApproval) usableOperation(target TargetSpec) bool {
	for _, opID := range target.AllowedOperations {
		spec, ok := a.ops[opID]
		if !ok || a.revokedOps[opID] ||
			!inOptionalSet(a.opOps, opID) || !inOptionalSet(a.teamOps, opID) || !inOptionalSet(a.scopeOps, opID) {
			continue
		}
		if spec.Mode == OperationModeMutating && !a.teamMutations {
			continue
		}
		return true
	}
	return false
}

// CheckRevocationAndDrift compares a frozen PolicySnapshot against the freshly
// reloaded inventory before execution or resume.
func CheckRevocationAndDrift(snap *PolicySnapshot, currentInv *Inventory, targetID, operationID string) (DenialCategory, error) {
	if snap == nil {
		return DenialPolicyDrift, fmt.Errorf("restricted SSH policy snapshot is missing")
	}
	if err := ValidateInventory(currentInv); err != nil {
		return DenialPolicyDrift, fmt.Errorf("current inventory invalid: %w", err)
	}

	revokedTargets := toSet(currentInv.Revoked.TargetIDs)
	revokedOps := toSet(currentInv.Revoked.OperationIDs)
	if revokedTargets[targetID] {
		return DenialPolicyRevoked, fmt.Errorf("target %q has been revoked", targetID)
	}
	if revokedOps[operationID] {
		return DenialPolicyRevoked, fmt.Errorf("operation %q has been revoked", operationID)
	}

	frozenTarget, ok := snap.Targets[targetID]
	if !ok {
		return DenialTargetNotAllowed, fmt.Errorf("target %q is not in the task policy snapshot", targetID)
	}
	frozenOp, ok := snap.Operations[operationID]
	if !ok || !snap.TargetOperations[targetID][operationID] {
		return DenialOperationNotAllowed, fmt.Errorf("operation %q is not allowed on target %q in the task policy snapshot", operationID, targetID)
	}

	if currentInv.Version != snap.InventoryVersion {
		return DenialPolicyDrift, fmt.Errorf("inventory version drifted from %q to %q; re-authorization required", snap.InventoryVersion, currentInv.Version)
	}

	var curTarget *TargetSpec
	for i := range currentInv.Targets {
		if currentInv.Targets[i].TargetID == targetID {
			curTarget = &currentInv.Targets[i]
			break
		}
	}
	if curTarget == nil {
		return DenialPolicyRevoked, fmt.Errorf("target %q is no longer present in inventory", targetID)
	}
	if !targetSpecsEqual(frozenTarget, *curTarget) {
		return DenialPolicyDrift, fmt.Errorf("target %q definition drifted from frozen task snapshot; re-authorization required", targetID)
	}

	var curOp *OperationSpec
	for i := range currentInv.Operations {
		if currentInv.Operations[i].OperationID == operationID {
			curOp = &currentInv.Operations[i]
			break
		}
	}
	if curOp == nil {
		return DenialPolicyRevoked, fmt.Errorf("operation %q is no longer present in inventory", operationID)
	}
	if !operationSpecsEqual(frozenOp, *curOp) {
		return DenialPolicyDrift, fmt.Errorf("operation %q definition drifted from frozen task snapshot; re-authorization required", operationID)
	}
	return "", nil
}

// VerifyCredentialBinding compares the credential file resolved for target
// against the path frozen into the task snapshot. A different mapping is a
// policy change that needs new authorization even though the credential
// reference in the inventory is unchanged.
func VerifyCredentialBinding(snap *PolicySnapshot, targetID, credentialPath string) error {
	if snap == nil {
		return fmt.Errorf("restricted SSH policy snapshot is missing")
	}
	expected, ok := snap.CredentialPaths[targetID]
	if !ok {
		return fmt.Errorf("no credential binding recorded for target %q", targetID)
	}
	if expected == "" || filepath.Clean(expected) != filepath.Clean(credentialPath) {
		return fmt.Errorf("credential binding for target %q changed since the task snapshot; re-authorization required", targetID)
	}
	return nil
}

// ValidateOperationParams validates structured params against the operation's
// JSON Schema and returns canonical JSON bytes and their SHA-256 hex digest.
func ValidateOperationParams(op OperationSpec, params map[string]any) ([]byte, string, error) {
	if params == nil {
		params = map[string]any{}
	}
	schema, err := compileParamsSchema(op.OperationID, op.ParamsSchema)
	if err != nil {
		return nil, "", fmt.Errorf("compile params schema: %w", err)
	}
	if err := schema.Validate(params); err != nil {
		return nil, "", fmt.Errorf("params failed schema validation for operation %q: %w", op.OperationID, err)
	}
	canonical, err := json.Marshal(params)
	if err != nil {
		return nil, "", fmt.Errorf("marshal canonical params: %w", err)
	}
	sum := sha256.Sum256(canonical)
	return canonical, hex.EncodeToString(sum[:]), nil
}

// CanonicalParamsHash returns the canonical SHA-256 hex digest for structured params.
func CanonicalParamsHash(params map[string]any) (string, error) {
	if params == nil {
		params = map[string]any{}
	}
	canonical, err := json.Marshal(params)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

// RevokedApprovalIDs returns the set of approval IDs currently revoked in inv.
func RevokedApprovalIDs(inv *Inventory) map[string]bool {
	if inv == nil {
		return nil
	}
	return toSet(inv.Revoked.ApprovalIDs)
}

func resolveEffectiveMaxTargets(caps ...int) int {
	effective := 0
	for _, c := range caps {
		if c > 0 && (effective == 0 || c < effective) {
			effective = c
		}
	}
	if effective <= 0 {
		return 1
	}
	return effective
}

func toSet(items []string) map[string]bool {
	if len(items) == 0 {
		return nil
	}
	set := make(map[string]bool, len(items))
	for _, item := range items {
		if v := strings.TrimSpace(item); v != "" {
			set[v] = true
		}
	}
	return set
}

func optionalSet(items []string) map[string]bool {
	if len(items) == 0 {
		return nil
	}
	return toSet(items)
}

func inOptionalSet(set map[string]bool, value string) bool {
	if set == nil {
		return true
	}
	return set[value]
}

func cloneTargetSpec(t TargetSpec) TargetSpec {
	t.HostKeys = slices.Clone(t.HostKeys)
	t.AllowedOperations = slices.Clone(t.AllowedOperations)
	return t
}

func cloneOperationSpec(op OperationSpec) OperationSpec {
	if op.ParamsSchema != nil {
		raw, err := json.Marshal(op.ParamsSchema)
		if err == nil {
			var cloned map[string]any
			if json.Unmarshal(raw, &cloned) == nil {
				op.ParamsSchema = cloned
			}
		} else {
			op.ParamsSchema = maps.Clone(op.ParamsSchema)
		}
	}
	return op
}

func targetSpecsEqual(a, b TargetSpec) bool {
	return a.TargetID == b.TargetID &&
		a.Environment == b.Environment &&
		a.Endpoint == b.Endpoint &&
		a.Port == b.Port &&
		a.User == b.User &&
		a.CredentialRef == b.CredentialRef &&
		slices.Equal(a.HostKeys, b.HostKeys) &&
		slices.Equal(a.AllowedOperations, b.AllowedOperations)
}

func operationSpecsEqual(a, b OperationSpec) bool {
	if a.OperationID != b.OperationID ||
		a.Mode != b.Mode ||
		a.RemoteEntrypoint != b.RemoteEntrypoint ||
		a.TimeoutSeconds != b.TimeoutSeconds {
		return false
	}
	aj, aerr := json.Marshal(a.ParamsSchema)
	bj, berr := json.Marshal(b.ParamsSchema)
	if aerr != nil || berr != nil {
		return false
	}
	return string(aj) == string(bj)
}

func computePolicyVersion(snap *PolicySnapshot) string {
	targetIDs := make([]string, 0, len(snap.Targets))
	for id := range snap.Targets {
		targetIDs = append(targetIDs, id)
	}
	sort.Strings(targetIDs)

	opIDs := make([]string, 0, len(snap.Operations))
	for id := range snap.Operations {
		opIDs = append(opIDs, id)
	}
	sort.Strings(opIDs)

	type targetEntry struct {
		Target         TargetSpec `json:"target"`
		Ops            []string   `json:"ops"`
		CredentialPath string     `json:"credential_path"`
	}
	entries := make([]targetEntry, 0, len(targetIDs))
	for _, id := range targetIDs {
		allowed := make([]string, 0, len(snap.TargetOperations[id]))
		for opID := range snap.TargetOperations[id] {
			allowed = append(allowed, opID)
		}
		sort.Strings(allowed)
		entries = append(entries, targetEntry{Target: snap.Targets[id], Ops: allowed, CredentialPath: snap.CredentialPaths[id]})
	}
	ops := make([]OperationSpec, 0, len(opIDs))
	for _, id := range opIDs {
		ops = append(ops, snap.Operations[id])
	}

	payload := struct {
		InventoryVersion string          `json:"inventory_version"`
		InventoryDigest  string          `json:"inventory_digest"`
		TaskID           string          `json:"task_id"`
		RunID            string          `json:"run_id"`
		MaxTargets       int             `json:"max_targets"`
		AllowMutations   bool            `json:"allow_mutations"`
		Targets          []targetEntry   `json:"targets"`
		Operations       []OperationSpec `json:"operations"`
	}{
		InventoryVersion: snap.InventoryVersion,
		InventoryDigest:  snap.InventoryDigest,
		TaskID:           snap.TaskID,
		RunID:            snap.RunID,
		MaxTargets:       snap.MaxTargets,
		AllowMutations:   snap.AllowMutations,
		Targets:          entries,
		Operations:       ops,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
