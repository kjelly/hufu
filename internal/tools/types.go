package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/sshpolicy"
)

var StdinMu PromptMutex

type agentToolsAllowedKeyType struct{}

var AgentToolsAllowedKey = agentToolsAllowedKeyType{}

type agentToolsSessionPermissionsKeyType struct{}

var AgentToolsSessionPermissionsKey = agentToolsSessionPermissionsKeyType{}

type toolPermissionCallbackKeyType struct{}

var ToolPermissionCallbackKey = toolPermissionCallbackKeyType{}

type ToolPermissionCallback func(toolName string, allowed bool)

func SetToolsAllowed(ctx context.Context, allowed []string) context.Context {
	return context.WithValue(ctx, AgentToolsAllowedKey, allowed)
}

func GetToolsAllowed(ctx context.Context) []string {
	if v, ok := ctx.Value(AgentToolsAllowedKey).([]string); ok {
		return v
	}
	return nil
}

type agentNameKeyType struct{}

var AgentNameKey = agentNameKeyType{}

type guardRulesKeyType struct{}

var GuardRulesKey = guardRulesKeyType{}

type agentAllowedPathsKeyType struct{}

var AgentAllowedPathsKey = agentAllowedPathsKeyType{}

type agentAllowedWritePathsKeyType struct{}

var AgentAllowedWritePathsKey = agentAllowedWritePathsKeyType{}

type artifactPathPolicyKeyType struct{}

var ArtifactPathPolicyKey = artifactPathPolicyKeyType{}

// workflowBoundedBashKey carries the one canonical bash command admitted by a
// statically bound workflow task. It is set only by the coordinator after it
// validates the task contract; a workflow write scope alone never enables the
// broad bash tool.
type workflowBoundedBashKeyType struct{}

type WorkflowBoundedBash struct {
	Command        string
	SkipProjectEnv bool
}

var WorkflowBoundedBashKey = workflowBoundedBashKeyType{}

// agentReadOnlyExecutionKey marks a task whose declared side-effect contract
// is none. Tools with broad execution capability must enforce this at runtime;
// a frontmatter label alone is not an authorization boundary.
type agentReadOnlyExecutionKeyType struct{}

var AgentReadOnlyExecutionKey = agentReadOnlyExecutionKeyType{}

// ReadOnlyMutationDenied is a defense-in-depth check for mutation-capable
// handlers. The coordinator policy gate performs the same check before tool
// dispatch, but handlers also enforce it so direct/internal invocation cannot
// bypass the side_effect:none contract.
func ReadOnlyMutationDenied(ctx context.Context, toolName string) (fantasy.ToolResponse, bool) {
	readOnly, _ := ctx.Value(AgentReadOnlyExecutionKey).(bool)
	if !readOnly {
		return fantasy.ToolResponse{}, false
	}
	switch strings.ToLower(strings.TrimSpace(toolName)) {
	case "sudo", "ssh", "scp", "write", "edit", "multiedit", "golang", "download", "fetch", "agentic_fetch", "create_skill", "terminal", "terminal_start", "terminal_write", "terminal_wait", "terminal_close", "terminal_reconcile":
		identity, _ := ctx.Value(toolExecutionIdentityKey{}).(toolExecutionIdentity)
		ReportToolExecutionDisposition(ctx, ToolExecutionDisposition{Kind: "policy_denied", ReasonCode: "read_only_tool_denied", ToolName: toolName, ToolCallID: identity.callID})
		return fantasy.NewTextErrorResponse(fmt.Sprintf("tool %q is denied for side_effect:none tasks; no mutation-capable tool may run", toolName)), true
	default:
		return fantasy.ToolResponse{}, false
	}
}

// IsReadOnlyObservationTool is the closed runtime taxonomy for tools that can
// observe state without changing it. Unknown names are deliberately denied.
// Bash is included only as a capability name: callers must additionally use
// IsReadOnlyBashCommand to validate its input against the strict grammar.
func IsReadOnlyObservationTool(toolName string) bool {
	switch strings.ToLower(strings.TrimSpace(toolName)) {
	case "bash", "view", ArtifactViewToolName, "grep", "glob", "ls", "math", "random", "web_search", "web_fetch", "team_info", "context_query", "recall_observation", "team_action_list", "team_action_get", "decision_primitive":
		return true
	default:
		return false
	}
}

type agentRestrictedPathKeyType struct{}

var AgentRestrictedPathKey = agentRestrictedPathKeyType{}

type agentNetworkBlockKeyType struct{}

var AgentNetworkBlockKey = agentNetworkBlockKeyType{}

type agentForceMCPKeyType struct{}

var AgentForceMCPKey = agentForceMCPKeyType{}

// AutoApproveKey carries whether ask_user should auto-select clearly safe
// options when they exist.
type autoApproveKeyType struct{}

var AutoApproveKey = autoApproveKeyType{}

// UnattendedKey carries whether the run is unattended (no human available).
// When true, ask_user returns a safe default instead of blocking on stdin and
// tool permission falls back to deny-by-default for non-allowlisted tools.
type unattendedKeyType struct{}

var UnattendedKey = unattendedKeyType{}

type taskIDKeyType struct{}

var TaskIDKey = taskIDKeyType{}

// SSH session context key
type sshSessionKey struct{}

var SSHSessionKey = sshSessionKey{}

// SSHSession represents an active SSH connection context
type SSHSession struct {
	Host           string    // Remote host in [user@]hostname format
	User           string    // Username (extracted from host)
	Port           int       // SSH port (default 22)
	TaskID         string    // Task ID where this session was created
	CreatedAt      time.Time // Session creation timestamp
	LastUsedAt     time.Time // Last activity timestamp (for idle timeout)
	Password       string    // Cached password (if provided via ask_user)
	PasswordExpiry time.Time // Password expiration timestamp
}

type AskUserTUIOption struct {
	Label string
	Value string
}

// AskUserResponse is the normalized response shape used by ask_user in
// interactive, TUI, and unattended modes.
type AskUserResponse struct {
	Answers   []string `json:"answers"`
	Free      string   `json:"free_text,omitempty"`
	Cancelled bool     `json:"cancelled,omitzero"`
	Declined  bool     `json:"declined,omitzero"`
}

// ErrAskUserAbstained is returned by an AskUserChoiceSelector that declines
// to pick an option. ask_user then notifies a human and tells the agent to
// proceed on its own judgement instead of guessing the first option.
var ErrAskUserAbstained = errors.New("ask_user selector abstained")

// AskUserChoiceSelector chooses an unattended answer for ask_user when the
// prompt includes options. It should return a normalized response.
type AskUserChoiceSelector func(ctx context.Context, question, qtype string, opts []AskUserTUIOption, allowAny bool) (AskUserResponse, error)

type askUserChoiceSelectorKeyType struct{}

var AskUserChoiceSelectorKey = askUserChoiceSelectorKeyType{}

type GuardReviewFn func(ctx context.Context, toolName string, args string, rules []string) (approved bool, reason string, err error)

type pathReviewerKeyType struct{}

var PathReviewerKey = pathReviewerKeyType{}

func GetPathReviewerFromContext(ctx context.Context) PathReviewer {
	if v, ok := ctx.Value(PathReviewerKey).(PathReviewer); ok {
		return v
	}
	return nil
}

// BrowserInteractionAllowedKey is runtime-owned authority for native browser
// controls. It never confers filesystem write or arbitrary MCP authority.
var BrowserInteractionAllowedKey = browserInteractionAllowedKeyType{}

type browserInteractionAllowedKeyType struct{}

// RestrictedSSHContext carries the runtime-bound restricted SSH policy and
// immutable per-task snapshot into tool handlers.
type RestrictedSSHContext struct {
	Runtime    *sshpolicy.Runtime
	Snapshot   *sshpolicy.PolicySnapshot
	RolePolicy sshpolicy.RolePolicy
	TaskID     string
	Attempt    int
}

type restrictedSSHContextKeyType struct{}

var RestrictedSSHContextKey = restrictedSSHContextKeyType{}

// SetRestrictedSSHContext installs the restricted SSH execution context.
func SetRestrictedSSHContext(ctx context.Context, rctx RestrictedSSHContext) context.Context {
	return context.WithValue(ctx, RestrictedSSHContextKey, rctx)
}

// GetRestrictedSSHContext retrieves the restricted SSH execution context if present.
func GetRestrictedSSHContext(ctx context.Context) (RestrictedSSHContext, bool) {
	v, ok := ctx.Value(RestrictedSSHContextKey).(RestrictedSSHContext)
	return v, ok
}
