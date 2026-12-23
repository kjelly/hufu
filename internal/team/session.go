package team

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"

	"path/filepath"
	"strings"
	"time"

	"github.com/kjelly/hufu/internal/runtimestore"
	"github.com/kjelly/hufu/internal/utils"
)

// removeFileIfExists removes path and returns nil when the file does not exist.
func removeFileIfExists(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

const historyDirName = "history"
const maxSessionEntries = 40

// DelegationPhase is durable, canonical coordinator state. It deliberately
// does not derive from STM, LTM, conversation text, or a memory retrieval:
// those sources can describe an archived run but cannot prove that a task was
// created in the current session.
type DelegationPhase string

const (
	// DelegationPhaseInitialPending means a configured exact initial batch has
	// not yet been accepted and recorded in this session.
	DelegationPhaseInitialPending DelegationPhase = "initial_pending"
	// DelegationPhaseActive means the initial batch was accepted, or this team
	// has no exact-initial-batch policy to enforce.
	DelegationPhaseActive DelegationPhase = "active"
)

type SessionEntry struct {
	Role      string `json:"role"`
	Content   string `json:"content"`
	Timestamp string `json:"timestamp,omitempty"`
}

// LearningGap records an event-store observation that could not be made
// durable. Replayable gaps are repaired from authoritative evidence without
// rerunning a worker; gaps with no safe event weight require manual review.
type LearningGap struct {
	EventType      string `json:"event_type"`
	TaskID         string `json:"task_id,omitempty"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	Reason         string `json:"reason"`
	ObservedAt     string `json:"observed_at"`
	PendingRepair  bool   `json:"pending_reducer_repair"`
	// ManualReviewRequired marks a skipped credit emission whose safe weight
	// was never computed, so no event can be replayed automatically.
	ManualReviewRequired bool      `json:"manual_review_required,omitzero"`
	RepairEvent          *RunEvent `json:"repair_event,omitempty"`
}

func isManualCreditReviewGap(gap LearningGap) bool {
	return gap.ManualReviewRequired ||
		(gap.PendingRepair && gap.EventType == "memory_outcome_recorded" && gap.RepairEvent == nil && gap.IdempotencyKey == "")
}

// PendingTerminalCommit records the identity of a run_finished append whose
// caller stopped waiting before durability was known. It is deliberately
// limited to the event identity needed for restart reconciliation; the event
// store remains the source of the terminal result.
type PendingTerminalCommit struct {
	RunID          string `json:"run_id"`
	IdempotencyKey string `json:"idempotency_key"`
	BranchID       string `json:"branch_id"`
}

// PendingWrapUp records a run-bound graceful-stop request before the terminal
// result exists. The canonical wrap_up_phase event is authoritative; this
// checkpoint makes an abrupt process exit explicit in the mutable session
// projection so restart and operator views do not mistake it for an ordinary
// in-progress run.
type PendingWrapUp struct {
	RunID        string `json:"run_id"`
	BranchID     string `json:"branch_id"`
	RequestedAt  string `json:"requested_at"`
	Reason       string `json:"reason"`
	EventDurable bool   `json:"event_durable,omitzero"`
}

type SessionData struct {
	MediaInputSnapshots []MediaInputSnapshot `json:"media_input_snapshots,omitempty"`
	CreatedAt           string               `json:"created_at"`
	UpdatedAt           string               `json:"updated_at"`
	Rounds              int                  `json:"rounds"`
	// ExecutionPolicySnapshot is the durable, redacted admission record that
	// freezes scheduler limits, model routing, execution worlds, and inherited
	// environment values before any task or provider call can begin.
	ExecutionPolicySnapshot  *ExecutionPolicySnapshot  `json:"execution_policy_snapshot,omitempty"`
	RunInputSnapshots        []RunInputSnapshot        `json:"run_input_snapshots,omitempty"`
	DecisionPrimitiveResults []DecisionPrimitiveRecord `json:"decision_primitive_results,omitempty"`
	ActiveRunInputSnapshotID string                    `json:"active_run_input_snapshot_id,omitempty"`
	// RuleRevisionSnapshots, ActiveRuleSnapshotID, and
	// RuleRevisionNotifications track the canonical rule revisions pinned to
	// each invocation and any explicit revision mismatch notifications/decisions.
	// They are metadata-only (IDs, ordinals, digests, status); rule content is
	// never persisted in SessionData or event payloads.
	RuleRevisionSnapshots     []InvocationRuleSnapshot   `json:"rule_revision_snapshots,omitempty"`
	ActiveRuleSnapshotID      string                     `json:"active_rule_snapshot_id,omitempty"`
	RuleRevisionNotifications []RuleRevisionNotification `json:"rule_revision_notifications,omitempty"`
	// RequiredResourceLockSet is the durable, metadata-only record of every
	// required resource (skill/prompt/project_rules/schema) resolved and
	// hash-locked before dispatch (spec.md "Generic Required Resource
	// Lock"). Nil for teams that declare no required-resources — runtime
	// invariant 10, zero behavior change.
	RequiredResourceLockSet            *LockedResourceSet        `json:"required_resource_lock_set,omitempty"`
	ConversationHistorySourceOffset    int                       `json:"conversation_history_source_offset"`
	ConversationHistorySourceCounts    []int                     `json:"conversation_history_source_counts"`
	ConversationHistorySourceRanges    [][]CompactionRange       `json:"conversation_history_source_ranges,omitempty"`
	ConversationHistoryNextSourceIndex int                       `json:"conversation_history_next_source_index,omitempty"`
	Entries                            []SessionEntry            `json:"entries"`
	Tasks                              []*TodoItem               `json:"tasks,omitempty"`
	WorksetReceipts                    []WorksetExpansionReceipt `json:"workset_receipts,omitempty"`
	WorksetStates                      []WorksetGroupState       `json:"workset_states,omitempty"`
	// DelegationPhase records whether a strict initial delegation remains due.
	// Older session checkpoints omit it; SetSessionData derives their phase from the
	// restored canonical task list for backward compatibility.
	DelegationPhase DelegationPhase `json:"delegation_phase,omitempty"`
	// RunResult is the canonical outcome of the latest execution. It is
	// persisted with the session so reloads, reports, and notifications retain
	// the same completed/partial/blocked/failed/cancelled semantics.
	RunResult                   *RunResult                   `json:"run_result,omitempty"`
	DiagnosticPackets           []DiagnosticPacket           `json:"diagnostic_packets,omitempty"`
	PlanRevisions               []PlanRevision               `json:"plan_revisions,omitempty"`
	PlanReviews                 []PlanReviewResult           `json:"plan_reviews,omitempty"`
	AcceptanceContractRevisions []AcceptanceContractRevision `json:"acceptance_contract_revisions,omitempty"`
	ContinuationCheckpoint      *ContinuationCheckpoint      `json:"continuation_checkpoint,omitempty"`
	CriterionResults            []CriterionResult            `json:"criterion_results,omitempty"`
	CriterionCheckpoints        []CriterionCheckpoint        `json:"criterion_checkpoints,omitempty"`
	LastCriterionProgressAt     string                       `json:"last_criterion_progress_at,omitempty"`
	// WorkflowState and PhaseResults are the durable, runtime-owned workflow
	// state. They are deliberately separate from task prose and conversation
	// history so a resumed run cannot infer a completed phase from model text.
	WorkflowState   Phase           `json:"workflow_state,omitempty"`
	WorkflowCycleID string          `json:"workflow_cycle_id,omitempty"`
	DerivedFork     *DerivedForkRef `json:"derived_fork,omitempty"`
	// WorkflowTaskIDFloor also reserves task identities retired by maintenance.
	WorkflowTaskIDFloor         int                        `json:"workflow_task_id_floor,omitzero"`
	PhaseResults                map[Phase]PhaseResult      `json:"phase_results,omitempty"`
	RuntimeWorkspace            string                     `json:"runtime_workspace,omitempty"`
	RetryState                  *RetryState                `json:"retry_state,omitempty"`
	LearningGaps                []LearningGap              `json:"learning_gaps,omitempty"`
	RecoveryRequired            bool                       `json:"recovery_required,omitempty"`
	RecoveryReason              string                     `json:"recovery_reason,omitempty"`
	PendingTerminalCommit       *PendingTerminalCommit     `json:"pending_terminal_commit,omitempty"`
	PendingWrapUp               *PendingWrapUp             `json:"pending_wrap_up,omitempty"`
	CoordinatorContextManifests []ContextInjectionManifest `json:"coordinator_context_manifests,omitempty"`
	// HistoricalResultGrants is a disposable reference to the cycle's immutable
	// grant event. Only the canonical event and its index establish authority.
	HistoricalResultGrants *runtimestore.HistoricalGrantCycleRef `json:"historical_result_grants,omitempty"`
	// DecisionProjections is a disposable presentation projection rebuilt from
	// the canonical decision events when needed. It is persisted so a resumed
	// session can surface assumption invalidation before the index is opened.
	DecisionProjections []DecisionIndexEntry `json:"decision_projections,omitempty"`
	// RequestContractProjections are disposable session projections rebuilt
	// from request_contract_committed events. The artifact and event journal
	// remain canonical.
	RequestContractProjections []RequestContractProjection `json:"request_contract_projections,omitempty"`
	// CompactionReferences are event-store attestations only. The canonical
	// state store holds the referenced history and summary contents.
	CompactionReferences           []CompactionReference           `json:"compaction_references,omitempty"`
	CompactionCheckpointReferences []CompactionCheckpointReference `json:"compaction_checkpoint_references,omitempty"`
}

func LoadSession(workspace string) *SessionData {
	session, err := loadSessionQuiet(workspace)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: corrupt session file in %s: %v\n", workspace, err)
	}
	return session
}

// LoadSessionReadOnly reads the mutable checkpoint projection without
// creating, repairing, redacting, or warning about it. The boolean reports
// whether the session document exists so offline inspectors can distinguish
// an absent optional projection from malformed persisted JSON.
func LoadSessionReadOnly(workspace string) (*SessionData, bool, error) {
	if strings.TrimSpace(workspace) == "" {
		return nil, false, fmt.Errorf("load session read-only: empty workspace")
	}
	session, exists, err := loadSessionFrom(workspaceDocs(workspace))
	if err != nil {
		return nil, exists, fmt.Errorf("load session read-only: %w", err)
	}
	return session, exists, nil
}

// loadSessionQuiet is the same load without the operator warning, for callers
// that expect a rejection and treat it as a result rather than a problem — the
// reliability self-check deliberately feeds it a corrupt checkpoint, and its
// warning used to surface in real runs as "corrupt session file in
// /tmp/hufu-reliability-checkpoint-…", which reads like workspace damage.
func loadSessionQuiet(workspace string) (*SessionData, error) {
	session, _, err := loadSessionFrom(workspaceDocs(workspace))
	return session, err
}

// loadSessionFrom decodes the session document. A missing document is a nil
// session; the boolean reports whether one exists.
func loadSessionFrom(docs runtimeDocs) (*SessionData, bool, error) {
	data, exists, err := docs.getDocument(runtimestore.DocumentSession)
	if err != nil || !exists {
		return nil, exists, err
	}
	var session SessionData
	if err := json.Unmarshal(data, &session); err != nil {
		return nil, true, fmt.Errorf("decode session: %w", err)
	}
	return &session, true, nil
}

func SaveSession(workspace string, session *SessionData) error {
	if strings.TrimSpace(workspace) == "" {
		return errors.New("session workspace is empty")
	}
	return saveSessionTo(workspaceDocs(workspace), session)
}

// saveSessionTo redacts and writes session as the session document.
func saveSessionTo(docs runtimeDocs, session *SessionData) error {
	if session == nil {
		return errors.New("session is nil")
	}
	session.UpdatedAt = time.Now().Format(time.RFC3339)
	data, err := json.Marshal(session)
	if err != nil {
		return err
	}
	// Redact the decoded JSON tree rather than applying text substitutions to
	// serialized JSON. Runtime outputs have already crossed their own redaction
	// and hashing boundary, so preserve them byte-for-byte while redacting the
	// surrounding mutable projection. Re-redacting those values after the
	// learned-secret set grows would invalidate their execution receipts.
	data, err = redactJSONPreservingRuntimeOutputs(data)
	if err != nil {
		return fmt.Errorf("redact session JSON: %w", err)
	}
	if !json.Valid(data) {
		return errors.New("redacted session is invalid JSON")
	}
	return docs.putDocument(runtimestore.DocumentSession, data)
}

// DeleteSession removes the session checkpoint. A missing one is not an
// error.
func DeleteSession(workspace string) error {
	return workspaceDocs(workspace).deleteDocument(runtimestore.DocumentSession)
}

func NewSession() *SessionData {
	return newSessionAt(time.Now().Format(time.RFC3339))
}

func newSessionAt(timestamp string) *SessionData {
	return &SessionData{
		CreatedAt:       timestamp,
		UpdatedAt:       timestamp,
		Rounds:          0,
		Entries:         []SessionEntry{},
		DelegationPhase: DelegationPhaseInitialPending,
	}
}

func (s *SessionData) AddEntry(role, content string) {
	s.addEntryAt(role, content, time.Now().Format(time.RFC3339))
}

// addEntryAt applies a session-message projection after the event boundary.
// The durable event timestamp is retained so replay and live projection agree.
func (s *SessionData) addEntryAt(role, content, timestamp string) {
	// Skip empty entries (e.g. a wrap-up continuation with no prompt) and
	// exact repeats of the previous entry: a failed turn leaves a dangling
	// user entry with no assistant reply, so redispatching the same prompt
	// would otherwise record the user message twice in chat history.
	content = utils.RedactSecrets(content)
	if strings.TrimSpace(content) == "" {
		return
	}
	if n := len(s.Entries); n > 0 && s.Entries[n-1].Role == role && s.Entries[n-1].Content == content {
		return
	}
	s.Entries = append(s.Entries, SessionEntry{
		Role:      role,
		Content:   content,
		Timestamp: timestamp,
	})
}

// cloneSession returns a copy of TeamSession with Workspace replaced.
// Mutable slice backing arrays are cloned even for load-time immutable policy,
// so isolated coordinators cannot accidentally alias catalog state.
func cloneSession(orig *TeamSession, newWorkspace string) *TeamSession {
	clone := *orig
	if orig.LaunchOptions != nil {
		clone.LaunchOptions = new(*orig.LaunchOptions)
		clone.LaunchOptions.ForcedSkills = slices.Clone(orig.LaunchOptions.ForcedSkills)
	}
	clone.Workspace = newWorkspace
	clone.InvariantCatalog = cloneInvariantCatalog(orig.InvariantCatalog)
	clone.RunInputDefinitions = cloneRunInputDefinitions(orig.RunInputDefinitions)
	clone.ActionCatalog = orig.ActionCatalog.clone()
	clone.GlobalDecisionRuntime = orig.GlobalDecisionRuntime.Clone()
	clone.Config.DecisionRuntime = orig.Config.DecisionRuntime.Clone()
	clone.MediaPolicy = orig.MediaPolicy.Clone()
	clone.Config.Media = orig.Config.Media.Clone()
	clone.GlobalControlDecisions = orig.GlobalControlDecisions.Clone()
	clone.Config.ControlDecisions = orig.Config.ControlDecisions.Clone()
	clone.GlobalSemanticRetrieval = orig.GlobalSemanticRetrieval.Clone()
	clone.Config.SemanticRetrieval = orig.Config.SemanticRetrieval.Clone()
	clone.actionCatalogFindings = append([]ContractFinding(nil), orig.actionCatalogFindings...)
	return &clone
}

func (s *SessionData) ContextSummary() string {
	if len(s.Entries) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Previous session context (%d exchanges, %d rounds, since %s):\n\n",
		len(s.Entries), s.Rounds, s.CreatedAt)
	start := 0
	if len(s.Entries) > maxSessionEntries {
		start = len(s.Entries) - maxSessionEntries
		fmt.Fprintf(&b, "... (%d older exchanges omitted)\n\n", start)
	}
	for _, entry := range s.Entries[start:] {
		content := utils.TruncateRunes(utils.RedactSecrets(entry.Content), 500)
		fmt.Fprintf(&b, "[%s] %s\n", entry.Role, content)
		b.WriteString("\n")
	}
	return b.String()
}

func ArchiveSession(workspace string, summary string) error {
	summary = utils.RedactSecrets(summary)
	histDir := filepath.Join(workspace, historyDirName)
	if err := os.MkdirAll(histDir, 0o755); err != nil {
		return fmt.Errorf("failed to create history directory: %w", err)
	}

	ts := time.Now().Format("2006-01-02")
	shortDesc := "session"
	lines := strings.SplitN(summary, "\n", 2)
	if len(lines) > 0 {
		firstLine := strings.TrimSpace(lines[0])
		if strings.HasPrefix(firstLine, "# ") {
			first := strings.TrimSpace(strings.TrimPrefix(firstLine, "# "))
			if first != "" {
				// Slugify: lowercase, replace spaces and special chars with hyphens
				slug := strings.ToLower(first)
				var b strings.Builder
				for _, r := range slug {
					if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
						b.WriteRune(r)
					} else {
						b.WriteRune('-')
					}
				}
				slug = b.String()
				// Replace multiple hyphens with single hyphen
				for strings.Contains(slug, "--") {
					slug = strings.ReplaceAll(slug, "--", "-")
				}
				if len(slug) > 40 {
					slug = slug[:40]
				}
				slug = strings.Trim(slug, "-.")
				if slug != "" {
					shortDesc = slug
				}
			}
		}
	}

	filename := fmt.Sprintf("%s-%s.md", ts, shortDesc)
	path := filepath.Join(histDir, filename)

	if err := os.WriteFile(path, []byte(summary), 0o644); err != nil {
		return fmt.Errorf("failed to write history file: %w", err)
	}

	if err := DeleteSession(workspace); err != nil {
		return fmt.Errorf("failed to remove old session: %w", err)
	}

	return nil
}

func HasSession(workspace string) bool {
	_, exists, err := workspaceDocs(workspace).getDocument(runtimestore.DocumentSession)
	return err == nil && exists
}
