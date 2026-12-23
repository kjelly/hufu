package sshpolicy

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sync"
	"time"
)

// OperationMode classifies whether a trusted SSH operation can mutate remote state.
type OperationMode string

const (
	OperationModeReadOnly OperationMode = "read_only"
	OperationModeMutating OperationMode = "mutating"
)

// DenialCategory is a stable snake_case rejection category used in audit logs,
// structured tool dispositions, and circuit-breaker fingerprints.
type DenialCategory string

const (
	DenialInvalidArguments      DenialCategory = "invalid_arguments"
	DenialUnknownField          DenialCategory = "unknown_field"
	DenialOptionLikeInput       DenialCategory = "option_like_input"
	DenialTargetNotAllowed      DenialCategory = "target_not_allowed"
	DenialOperationNotAllowed   DenialCategory = "operation_not_allowed"
	DenialParamsSchemaViolation DenialCategory = "params_schema_violation"
	DenialMutationUnapproved    DenialCategory = "mutation_unapproved"
	DenialApprovalExpired       DenialCategory = "approval_expired"
	DenialApprovalReplayed      DenialCategory = "approval_replayed"
	DenialPolicyRevoked         DenialCategory = "policy_revoked"
	DenialPolicyDrift           DenialCategory = "policy_drift"
	DenialCredentialInvalid     DenialCategory = "credential_invalid"
	DenialHostKeyMismatch       DenialCategory = "host_key_mismatch"
	DenialToolConflict          DenialCategory = "tool_conflict"
	DenialUnknownAgent          DenialCategory = "unknown_agent"
	DenialNoDowngrade           DenialCategory = "no_downgrade"
	DenialMutationOutcomeUnk    DenialCategory = "mutation_outcome_unknown"
	DenialNetworkBlocked        DenialCategory = "network_blocked"
	DenialForceMCPBlocked       DenialCategory = "force_mcp_blocked"
)

// ExecutionOutcome distinguishes non-executed, executed, and unknown outcomes.
type ExecutionOutcome string

const (
	OutcomeNotExecuted     ExecutionOutcome = "not_executed"
	OutcomeExecutedSuccess ExecutionOutcome = "executed_succeeded"
	OutcomeExecutedFailed  ExecutionOutcome = "executed_failed"
	OutcomeUnknown         ExecutionOutcome = "outcome_unknown"
)

// Inventory is the operator-managed external inventory loaded in restricted SSH mode.
type Inventory struct {
	Version    string          `yaml:"version" json:"version"`
	Targets    []TargetSpec    `yaml:"targets" json:"targets"`
	Operations []OperationSpec `yaml:"operations" json:"operations"`
	Revoked    RevocationSet   `yaml:"revoked,omitempty" json:"revoked,omitempty"`
}

// TargetSpec binds a single logical target_id to fixed connection and trust data.
type TargetSpec struct {
	TargetID          string   `yaml:"target_id" json:"target_id"`
	Environment       string   `yaml:"environment" json:"environment"`
	Endpoint          string   `yaml:"endpoint" json:"endpoint"`
	Port              int      `yaml:"port" json:"port"`
	User              string   `yaml:"user" json:"user"`
	CredentialRef     string   `yaml:"credential_ref" json:"credential_ref"`
	HostKeys          []string `yaml:"host_keys" json:"host_keys"`
	AllowedOperations []string `yaml:"allowed_operations" json:"allowed_operations"`
}

// OperationSpec defines a trusted remote entrypoint and its strict JSON Schema for params.
type OperationSpec struct {
	OperationID      string         `yaml:"operation_id" json:"operation_id"`
	Mode             OperationMode  `yaml:"mode" json:"mode"`
	RemoteEntrypoint string         `yaml:"remote_entrypoint" json:"remote_entrypoint"`
	ParamsSchema     map[string]any `yaml:"params_schema" json:"params_schema"`
	TimeoutSeconds   int            `yaml:"timeout_seconds,omitempty" json:"timeout_seconds,omitempty"`
}

// RevocationSet lists revoked targets, operations, or mutation approvals.
type RevocationSet struct {
	TargetIDs    []string `yaml:"target_ids,omitempty" json:"target_ids,omitempty"`
	OperationIDs []string `yaml:"operation_ids,omitempty" json:"operation_ids,omitempty"`
	ApprovalIDs  []string `yaml:"approval_ids,omitempty" json:"approval_ids,omitempty"`
}

// OperatorPolicy is the operator-level restricted SSH configuration (from hufu.yaml).
type OperatorPolicy struct {
	Enabled             bool              `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	InventoryPath       string            `yaml:"inventory_path,omitempty" json:"inventory_path,omitempty"`
	Credentials         map[string]string `yaml:"credentials,omitempty" json:"credentials,omitempty"`
	AllowedTargets      []string          `yaml:"allowed_targets,omitempty" json:"allowed_targets,omitempty"`
	AllowedEnvironments []string          `yaml:"allowed_environments,omitempty" json:"allowed_environments,omitempty"`
	AllowedOperations   []string          `yaml:"allowed_operations,omitempty" json:"allowed_operations,omitempty"`
	MaxTargets          int               `yaml:"max_targets,omitempty" json:"max_targets,omitempty"`
	DeniedTools         []string          `yaml:"denied_tools,omitempty" json:"denied_tools,omitempty"`
}

// TeamPolicy is the team-level restricted SSH configuration (from team.yaml).
type TeamPolicy struct {
	Enabled             bool     `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	InventoryPath       string   `yaml:"inventory_path,omitempty" json:"inventory_path,omitempty"`
	AllowedTargets      []string `yaml:"allowed_targets,omitempty" json:"allowed_targets,omitempty"`
	AllowedEnvironments []string `yaml:"allowed_environments,omitempty" json:"allowed_environments,omitempty"`
	AllowedOperations   []string `yaml:"allowed_operations,omitempty" json:"allowed_operations,omitempty"`
	MaxTargets          int      `yaml:"max_targets,omitempty" json:"max_targets,omitempty"`
	AllowMutations      bool     `yaml:"allow_mutations,omitempty" json:"allow_mutations,omitempty"`
}

// RolePolicy is the per-agent restricted SSH configuration (from agent frontmatter).
type RolePolicy struct {
	AllowedTargets      []string `yaml:"allowed_targets,omitempty" json:"allowed_targets,omitempty"`
	AllowedEnvironments []string `yaml:"allowed_environments,omitempty" json:"allowed_environments,omitempty"`
	AllowedOperations   []string `yaml:"allowed_operations,omitempty" json:"allowed_operations,omitempty"`
	MaxTargets          int      `yaml:"max_targets,omitempty" json:"max_targets,omitempty"`
	AllowMutations      *bool    `yaml:"allow_mutations,omitempty" json:"allow_mutations,omitempty"`
}

// ApprovedScope is the per-task or per-invocation target and operation authorization.
type ApprovedScope struct {
	TaskID            string   `yaml:"task_id,omitempty" json:"task_id,omitempty"`
	RunID             string   `yaml:"run_id,omitempty" json:"run_id,omitempty"`
	ApprovedTargets   []string `yaml:"approved_targets,omitempty" json:"approved_targets,omitempty"`
	AllowedOperations []string `yaml:"allowed_operations,omitempty" json:"allowed_operations,omitempty"`
	MaxTargets        int      `yaml:"max_targets,omitempty" json:"max_targets,omitempty"`
}

// PolicySnapshot is an immutable, non-expandable authorization snapshot bound to a task.
type PolicySnapshot struct {
	Targets          map[string]TargetSpec
	Operations       map[string]OperationSpec
	TargetOperations map[string]map[string]bool
	// CredentialPaths freezes the configured non-secret credential file path
	// per admitted target so remapping a shared credential after admission is
	// detected as policy drift instead of silently reusing the task grant.
	CredentialPaths  map[string]string
	MaxTargets       int
	AllowMutations   bool
	TaskID           string
	RunID            string
	PolicyVersion    string
	InventoryPath    string
	InventoryDigest  string
	InventoryVersion string
}

// MutationApproval binds a runtime-verifiable approval to one task, target, operation, and params hash.
type MutationApproval struct {
	ApprovalID  string    `json:"approval_id"`
	TaskID      string    `json:"task_id"`
	TargetID    string    `json:"target_id"`
	OperationID string    `json:"operation_id"`
	ParamsHash  string    `json:"params_hash"`
	ExpiresAt   time.Time `json:"expires_at"`
	Revoked     bool      `json:"revoked,omitempty"`
	Reserved    bool      `json:"reserved,omitempty"`
	// Reservation fences a Release to the Reserve call that created it; it never
	// leaves the process.
	Reservation string `json:"-"`
}

// ApprovalStore is a thread-safe in-memory store for task-bound mutation approvals.
type ApprovalStore struct {
	mu        sync.Mutex
	approvals map[string]*MutationApproval
}

// NewApprovalStore creates an empty ApprovalStore.
func NewApprovalStore() *ApprovalStore {
	return &ApprovalStore{
		approvals: make(map[string]*MutationApproval),
	}
}

func approvalKey(taskID, targetID, operationID, paramsHash string) string {
	return taskID + "\x00" + targetID + "\x00" + operationID + "\x00" + paramsHash
}

// Grant records a mutation approval bound to its task, target, operation, and params hash.
func (s *ApprovalStore) Grant(a MutationApproval) error {
	if s == nil {
		return fmt.Errorf("approval store is nil")
	}
	if a.ApprovalID == "" {
		return fmt.Errorf("approval_id is required")
	}
	if a.TaskID == "" || a.TargetID == "" || a.OperationID == "" || a.ParamsHash == "" {
		return fmt.Errorf("approval must bind task_id, target_id, operation_id, and params_hash")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	copied := a
	s.approvals[a.ApprovalID] = &copied
	return nil
}

// Revoke marks an approval ID as revoked.
func (s *ApprovalStore) Revoke(approvalID string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.approvals[approvalID]
	if !ok {
		return false
	}
	a.Revoked = true
	return true
}

// Reserve atomically validates and reserves the approval for the exact
// (taskID, targetID, operationID, paramsHash) tuple. Two concurrent calls can
// never both succeed: the first reservation spends the approval before any
// remote process starts, so the loser is denied instead of executing twice.
func (s *ApprovalStore) Reserve(taskID, targetID, operationID, paramsHash string, now time.Time, revokedApprovalIDs map[string]bool) (MutationApproval, string, DenialCategory, error) {
	if s == nil {
		return MutationApproval{}, "", DenialMutationUnapproved, fmt.Errorf("mutating operation requires runtime-verifiable approval, but no approval store is configured")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var matchedTaskMismatch bool
	var matchedRevoked bool
	var matchedExpired bool
	var matchedReserved bool

	for _, a := range s.approvals {
		targetMatch := a.TargetID == targetID && a.OperationID == operationID && a.ParamsHash == paramsHash
		if !targetMatch {
			continue
		}
		if a.TaskID != taskID {
			matchedTaskMismatch = true
			continue
		}
		if a.Revoked || revokedApprovalIDs[a.ApprovalID] {
			matchedRevoked = true
			continue
		}
		if !a.ExpiresAt.IsZero() && now.After(a.ExpiresAt) {
			matchedExpired = true
			continue
		}
		if a.Reserved {
			matchedReserved = true
			continue
		}
		token, err := newReservationToken()
		if err != nil {
			return MutationApproval{}, "", DenialMutationUnapproved, err
		}
		a.Reserved = true
		a.Reservation = token
		return *a, token, "", nil
	}

	switch {
	case matchedRevoked:
		return MutationApproval{}, "", DenialPolicyRevoked, fmt.Errorf("mutation approval for target %q operation %q has been revoked", targetID, operationID)
	case matchedExpired:
		return MutationApproval{}, "", DenialApprovalExpired, fmt.Errorf("mutation approval for target %q operation %q has expired", targetID, operationID)
	case matchedReserved:
		return MutationApproval{}, "", DenialApprovalReplayed, fmt.Errorf("mutation approval for target %q operation %q is already reserved by an in-flight execution", targetID, operationID)
	case matchedTaskMismatch:
		return MutationApproval{}, "", DenialApprovalReplayed, fmt.Errorf("mutation approval for target %q operation %q belongs to a different task and cannot be replayed", targetID, operationID)
	default:
		return MutationApproval{}, "", DenialMutationUnapproved, fmt.Errorf("mutating operation %q on target %q requires valid task-bound approval for these exact parameters", operationID, targetID)
	}
}

// Release gives back a reservation when the remote process never started. The
// token fences a stale release so it cannot clear a later reservation of the
// same approval.
func (s *ApprovalStore) Release(approvalID, token string) {
	if s == nil || approvalID == "" || token == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if a, ok := s.approvals[approvalID]; ok && a.Reserved && a.Reservation == token {
		a.Reserved = false
		a.Reservation = ""
	}
}

func newReservationToken() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("generate mutation approval reservation token: %w", err)
	}
	return hex.EncodeToString(buf[:]), nil
}

// DecisionRecord captures structured authorization and execution telemetry for restricted SSH.
type DecisionRecord struct {
	Decision       string           `json:"decision"`
	TaskID         string           `json:"task_id,omitempty"`
	Attempt        int              `json:"attempt,omitempty"`
	TargetID       string           `json:"target_id,omitempty"`
	OperationID    string           `json:"operation_id,omitempty"`
	PolicyVersion  string           `json:"policy_version,omitempty"`
	DenialCategory DenialCategory   `json:"denial_category,omitempty"`
	DurationMs     int64            `json:"duration_ms"`
	Outcome        ExecutionOutcome `json:"outcome"`
	ExitCode       int              `json:"exit_code,omitempty"`
	Error          string           `json:"error,omitempty"`
}

// Runtime holds the active restricted SSH policy configuration, approval store,
// inventory loader, decision observer, and unknown-mutation latch.
type Runtime struct {
	OperatorPolicy OperatorPolicy
	TeamPolicy     TeamPolicy
	Approvals      *ApprovalStore
	Now            func() time.Time
	LoadInventory  func(path string) (*Inventory, string, error)
	Observer       func(DecisionRecord)

	mu               sync.Mutex
	unknownMutations map[string]bool
}

// EffectiveNow returns the current clock time using Runtime.Now when configured.
func (r *Runtime) EffectiveNow() time.Time {
	if r != nil && r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// MarkMutationOutcomeUnknown records that a mutating operation entered an unknown
// execution state so automatic retries are blocked until explicitly reconciled.
func (r *Runtime) MarkMutationOutcomeUnknown(taskID, targetID, operationID, paramsHash string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.unknownMutations == nil {
		r.unknownMutations = make(map[string]bool)
	}
	r.unknownMutations[approvalKey(taskID, targetID, operationID, paramsHash)] = true
}

// IsMutationOutcomeUnknown reports whether the exact mutating invocation is latched
// in an unknown execution state.
func (r *Runtime) IsMutationOutcomeUnknown(taskID, targetID, operationID, paramsHash string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.unknownMutations[approvalKey(taskID, targetID, operationID, paramsHash)]
}

// Emit forwards a DecisionRecord to the configured Observer, if any.
func (r *Runtime) Emit(rec DecisionRecord) {
	if r != nil && r.Observer != nil {
		r.Observer(rec)
	}
}
