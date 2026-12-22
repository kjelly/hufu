// Shared type definitions used by all platforms (linux, darwin, windows).
package tools

import (
	"context"
	"io"
	"sync"

	"charm.land/fantasy"

	"github.com/kjelly/hufu/internal/hooks"
	"github.com/kjelly/hufu/internal/ollamaweb"
	"github.com/kjelly/hufu/internal/sshpolicy"
)

// ArtifactViewToolName is the explicit grant for opaque artifact reads.
const ArtifactViewToolName = "view_artifact"

type PathScopeBehavior string

const (
	PathScopeEnforced    PathScopeBehavior = "enforced"
	PathScopeDenied      PathScopeBehavior = "denied_when_scoped"
	PathScopeUnsupported PathScopeBehavior = "unsupported"
)

type ToolWorkspaceScopeDescriptor struct {
	MayReadWorkspace  bool
	ReadBehavior      PathScopeBehavior
	MayWriteWorkspace bool
	WriteBehavior     PathScopeBehavior
}

type ToolWorkspaceScopeDescriber interface {
	DescribeWorkspaceScope() ToolWorkspaceScopeDescriptor
}

func DescribeToolWorkspaceScope(tool fantasy.AgentTool) ToolWorkspaceScopeDescriptor {
	if describer, ok := tool.(ToolWorkspaceScopeDescriber); ok {
		return describer.DescribeWorkspaceScope()
	}
	return ToolWorkspaceScopeDescriptor{
		MayReadWorkspace: true, ReadBehavior: PathScopeUnsupported,
		MayWriteWorkspace: true, WriteBehavior: PathScopeUnsupported,
	}
}

func noWorkspaceScope() ToolWorkspaceScopeDescriptor { return ToolWorkspaceScopeDescriptor{} }

func workspaceReadEnforcedScope() ToolWorkspaceScopeDescriptor {
	return ToolWorkspaceScopeDescriptor{MayReadWorkspace: true, ReadBehavior: PathScopeEnforced}
}

func workspaceReadUnsupportedScope() ToolWorkspaceScopeDescriptor {
	return ToolWorkspaceScopeDescriptor{MayReadWorkspace: true, ReadBehavior: PathScopeUnsupported}
}

func workspaceReadWriteEnforcedScope() ToolWorkspaceScopeDescriptor {
	return ToolWorkspaceScopeDescriptor{
		MayReadWorkspace: true, ReadBehavior: PathScopeEnforced,
		MayWriteWorkspace: true, WriteBehavior: PathScopeEnforced,
	}
}

func workspaceReadWriteUnsupportedScope() ToolWorkspaceScopeDescriptor {
	return ToolWorkspaceScopeDescriptor{
		MayReadWorkspace: true, ReadBehavior: PathScopeUnsupported,
		MayWriteWorkspace: true, WriteBehavior: PathScopeUnsupported,
	}
}

func workspaceWriteUnsupportedScope() ToolWorkspaceScopeDescriptor {
	return ToolWorkspaceScopeDescriptor{MayWriteWorkspace: true, WriteBehavior: PathScopeUnsupported}
}

type AgentTaskPathScope struct {
	ReadPaths    []string
	WritePaths   []string
	ReadBounded  bool
	WriteBounded bool
	Digest       string
}

type agentTaskPathScopeKeyType struct{}

var AgentTaskPathScopeKey = agentTaskPathScopeKeyType{}

type ToolOption func(*ToolConfig)

type PathReviewer func(ctx context.Context, command string, path string) (bool, error)

// ConsentResult records the user's path-access decision.
type ConsentResult int

const (
	ConsentDenied ConsentResult = iota
	ConsentOnce
	ConsentAlways
)

// AgentInfo identifies the active agent while a path-consent decision is made.
type AgentInfo struct {
	Name string
	Task string
}

// PathConsent is shared by the platform-specific implementations. Keeping the
// state type platform-neutral lets the non-interactive Windows stub compile
// while Linux and macOS retain the full consent workflow.
type PathConsent struct {
	mu           sync.Mutex
	remembered   []string
	denied       []string
	currentAgent func() AgentInfo
	persistPath  string
}

// ArtifactOpener resolves a runtime-issued opaque artifact reference. The
// caller owns authorization and integrity checks; filesystem tools must never
// reinterpret the reference as a path or send it through path consent.
type ArtifactOpener func(ctx context.Context, ref string) (io.ReadCloser, error)

// ArtifactPathPolicy is installed by the coordinator for an attempt that has
// runtime-managed artifacts in scope. BlockedPaths are checked after a tool
// argument has been resolved to its canonical filesystem path and before the
// ordinary allowlist or consent policy. A path is never an alternate way to
// authorize an artifact; only ArtifactOpener handles opaque artifact_ref IDs.
type ArtifactPathPolicy struct {
	BlockedPaths             []string
	FailClosedForUnsupported bool
	// MatchBlockedPathAliases also protects case and Unicode spelling
	// variants of blocked roots when the task may span aliased filesystems.
	MatchBlockedPathAliases bool
	// DenyUnsupportedDeclaredTools rejects external and MCP adapters that do
	// not participate in the artifact-path policy while preserving the normal
	// built-in tool surface for unbound workers.
	DenyUnsupportedDeclaredTools bool
	// DeclaredShellTools lists the shell-class built-ins (bash, sudo, ssh,
	// golang, ...) that the agent's own tool grant names explicitly. An unbound
	// task may run these even though they cannot enforce BlockedPaths; an
	// agent that only inherits them from an all-tools grant may not.
	DeclaredShellTools []string
}

type ToolConfig struct {
	reportPathDenial   func()
	WorkDir            string
	AllowedPaths       []string
	AllowedWritePaths  []string
	PathConsent        *PathConsent
	PathReviewer       PathReviewer
	ArtifactOpener     ArtifactOpener
	ToolName           string
	WorkspaceName      string
	Hooks              *hooks.HookRegistry
	RestrictedBash     bool
	RestrictedPath     string
	NetworkBlock       bool
	Direnv             bool
	ForceMCP           bool
	ArtifactPathPolicy *ArtifactPathPolicy
	TaskPathScope      *AgentTaskPathScope
	TaskPathScopeError error
	OllamaWebClient    ollamaweb.Client
	RestrictedSSH      *sshpolicy.Runtime
	// ExecutionRoot and DeniedWriteRoots come from AgentExecutionRootKey;
	// see applyExecutionRoot.
	ExecutionRoot    string
	DeniedWriteRoots []string
}

// WithOllamaWebClient supplies the coordinator-owned hosted web client.
func WithOllamaWebClient(client ollamaweb.Client) ToolOption {
	return func(c *ToolConfig) { c.OllamaWebClient = client }
}
