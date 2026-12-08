package team

import (
	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/team/discovery"
)

// TeamRegistry discovers and resolves agent teams from configured search paths.
type TeamRegistry = discovery.TeamRegistry

// PromptSegmentType identifies one parsed segment of a user prompt.
type PromptSegmentType = discovery.PromptSegmentType

// PromptSegment represents one unit of prompt execution.
type PromptSegment = discovery.PromptSegment

const (
	SegmentSwitchTeam  = discovery.SegmentSwitchTeam
	SegmentInvokeAgent = discovery.SegmentInvokeAgent
	SegmentText        = discovery.SegmentText
)

// NewTeamRegistry constructs a TeamRegistry for the given search paths.
func NewTeamRegistry(searchPaths []string) *TeamRegistry {
	return discovery.NewTeamRegistry(searchPaths)
}

// DefaultSearchPaths returns the default search paths for agent teams.
func DefaultSearchPaths() []string { return discovery.DefaultSearchPaths() }

// DefaultProjectTeamRoot returns the project-local team directory path.
func DefaultProjectTeamRoot() (string, error) { return discovery.DefaultProjectTeamRoot() }

// DefaultUserTeamRoot returns the user-global team directory path.
func DefaultUserTeamRoot() (string, error) { return discovery.DefaultUserTeamRoot() }

// HasAtName reports whether s contains an @mention token.
func HasAtName(s string) bool { return discovery.HasAtName(s) }

// ParsePromptWithLazyAgents parses team @mentions from a raw prompt.
func ParsePromptWithLazyAgents(rawPrompt string, registry *TeamRegistry, defaultTeam string) ([]PromptSegment, error) {
	return discovery.ParsePromptWithLazyAgents(rawPrompt, registry, defaultTeam)
}

// SplitSegmentByAgents splits a text segment on @agent mentions.
func SplitSegmentByAgents(segment PromptSegment, registry *TeamRegistry, currentAgents []*agent.AgentDef) ([]PromptSegment, error) {
	return discovery.SplitSegmentByAgents(segment, registry, currentAgents)
}

// SplitSegmentsByPipe splits segments on chain pipe delimiters.
func SplitSegmentsByPipe(segments []PromptSegment) []PromptSegment {
	return discovery.SplitSegmentsByPipe(segments)
}
