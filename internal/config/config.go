package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/kjelly/hufu/internal/decisionrt/control"
	"github.com/kjelly/hufu/internal/decisionrt/settings"
	"github.com/kjelly/hufu/internal/llmtimeout"
	hulog "github.com/kjelly/hufu/internal/log"
	"github.com/kjelly/hufu/internal/media"
	"github.com/kjelly/hufu/internal/notify"
	"github.com/kjelly/hufu/internal/semantic"
	"github.com/kjelly/hufu/internal/sshpolicy"
	"github.com/kjelly/hufu/internal/yamlutil"
)

// DefaultLocalProviderURL is the literal loopback endpoint used by the local
// provider. A literal address is required so no-net validation never needs
// DNS resolution to determine whether the endpoint is local.
const DefaultLocalProviderURL = "http://127.0.0.1:11434/v1"

// DefaultProviderURL is retained for compatibility with existing callers.
const DefaultProviderURL = DefaultLocalProviderURL

// DefaultEmbeddingModel is the legacy long-term memory store model; it shares
// the semantic-retrieval default so the two never drift apart.
const DefaultEmbeddingModel = semantic.DefaultModel
const DefaultOllamaAPIURL = "http://127.0.0.1:11434/api"

type ModelEntry struct {
	ID      string `yaml:"id"`
	Details string `yaml:"details"`
}

type ProviderConfig struct {
	ProviderURL    string `yaml:"provider-url"`
	ProviderAPIKey string `yaml:"provider-api-key"`
	// APIProtocol is independent of metadata introspection. Empty preserves
	// the legacy chat-completions transport and its durable identity.
	APIProtocol string `yaml:"api-protocol,omitempty" json:"api_protocol,omitempty"`
	// IntrospectionType selects the provider-owned runtime metadata adapter.
	// Named providers default to openai-compatible when omitted; the local
	// provider retains its historical Ollama adapter compatibility.
	IntrospectionType string `yaml:"introspection-type"`
	Insecure          bool   `yaml:"insecure"`
	// MaxConcurrent bounds how many tasks may run concurrently against this
	// specific provider, independent of the team-wide max-concurrent. A local
	// model dispatched by many workers is not the same as many workers able to
	// usefully run concurrent inference. Zero (the default) means "no
	// additional limit beyond the team-wide one".
	MaxConcurrent int `yaml:"max-concurrent"`
}

// BackendConfig is the canonical target-backend configuration. Legacy
// providers and subagent-providers are mapped into this runtime shape by the
// command setup layer while remaining readable during migration.
type BackendConfig struct {
	Kind           string   `yaml:"kind"`
	Type           string   `yaml:"type"`
	BaseURL        string   `yaml:"base-url"`
	ProviderAPIKey string   `yaml:"provider-api-key"`
	Command        []string `yaml:"command"`
	Protocol       string   `yaml:"protocol"`
	APIProtocol    string   `yaml:"api-protocol,omitempty" json:"api_protocol,omitempty"`
	StartupTimeout string   `yaml:"startup-timeout"`
	InterruptGrace string   `yaml:"interrupt-grace"`
	ShutdownGrace  string   `yaml:"shutdown-grace"`
	ExecutionWorld string   `yaml:"execution-world"`
	InheritEnv     []string `yaml:"inherit-env"`
	MaxConcurrent  int      `yaml:"max-concurrent"`
	present        map[string]bool
}

// UnmarshalYAML records field presence in addition to values. Canonical
// backend overlays must distinguish an omitted setting (inherit a built-in
// default) from an explicitly empty scalar or empty atomic list (replace it).
func (b *BackendConfig) UnmarshalYAML(value *yaml.Node) error {
	type plain BackendConfig
	var decoded plain
	if err := value.Decode(&decoded); err != nil {
		return err
	}
	*b = BackendConfig(decoded)
	b.present = make(map[string]bool)
	if value.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(value.Content); i += 2 {
		b.present[value.Content[i].Value] = true
	}
	return nil
}

// Has reports whether the backend field occurred in YAML. Programmatic
// configurations have no syntax-presence record; for those, non-zero values
// are considered supplied to preserve the established Go construction API.
func (b BackendConfig) Has(field string) bool {
	if b.present != nil {
		return b.present[field]
	}
	switch field {
	case "kind":
		return b.Kind != ""
	case "type":
		return b.Type != ""
	case "base-url":
		return b.BaseURL != ""
	case "provider-api-key":
		return b.ProviderAPIKey != ""
	case "command":
		return b.Command != nil
	case "protocol":
		return b.Protocol != ""
	case "api-protocol":
		return b.APIProtocol != ""
	case "startup-timeout":
		return b.StartupTimeout != ""
	case "interrupt-grace":
		return b.InterruptGrace != ""
	case "shutdown-grace":
		return b.ShutdownGrace != ""
	case "execution-world":
		return b.ExecutionWorld != ""
	case "inherit-env":
		return b.InheritEnv != nil
	case "max-concurrent":
		return b.MaxConcurrent != 0
	default:
		return false
	}
}

// Validate checks provider configuration values that affect runtime adapter
// selection. An omitted type is valid because named providers have an
// explicit openai-compatible default.
func (p ProviderConfig) Validate() error {
	if _, err := NormalizeAPIProtocol(p.APIProtocol); err != nil {
		return err
	}
	switch strings.ToLower(strings.TrimSpace(p.IntrospectionType)) {
	case "", "ollama", "openai-compatible":
		return nil
	default:
		return fmt.Errorf("unsupported introspection-type %q (want ollama or openai-compatible)", p.IntrospectionType)
	}
}

type Config struct {
	Media                 *media.Policy `yaml:"media"`
	mediaPolicies         []*media.Policy
	decisionRuntimeError  error
	mediaPolicyError      error
	ProviderURL           string                    `yaml:"provider-url"`
	ProviderAPIKey        string                    `yaml:"provider-api-key"`
	Providers             map[string]ProviderConfig `yaml:"providers"`
	Backends              map[string]BackendConfig  `yaml:"backends"`
	Model                 string                    `yaml:"model"`
	WorkerModel           string                    `yaml:"worker-model"`
	CoordinatorModel      string                    `yaml:"coordinator-model"`
	DefaultLLMBackend     string                    `yaml:"default-llm-backend"`
	EmbeddingModel        string                    `yaml:"embedding-model"`
	ModelList             []ModelEntry              `yaml:"model-list"`
	SidecarModel          string                    `yaml:"sidecar-model"`
	GuardModel            string                    `yaml:"guard-model"`
	JudgeModel            string                    `yaml:"judge-model"`
	PlanReviewerModel     string                    `yaml:"plan-reviewer-model"`
	MaxConcurrent         int                       `yaml:"max-concurrent"`
	StallThreshold        string                    `yaml:"stall-threshold"`
	GracefulWrapUpTimeout string                    `yaml:"graceful-wrap-up-timeout"`
	AllowedPaths          []string                  `yaml:"allowed-paths"`
	RestrictedPath        string                    `yaml:"restricted-path"`
	NoNet                 bool                      `yaml:"no-net"`
	ForceMCP              bool                      `yaml:"force-mcp"`
	RestrictedSSH         *sshpolicy.OperatorPolicy `yaml:"restricted-ssh,omitempty"`
	ProjectContext        bool                      `yaml:"project-context"`
	Presentation          PresentationConfig        `yaml:"presentation"`
	Cost                  CostConfig                `yaml:"cost"`
	Shell                 string                    `yaml:"shell"`
	RawVars               interface{}               `yaml:"vars"`
	Hooks                 map[string]string         `yaml:"hooks"`
	Notify                notify.NotifyConfig       `yaml:"notify"`
	// ExecutionRoutes are named, ordered worker target lists that team.yaml
	// and agent frontmatter reference with execution-route. A file's routes
	// replace the earlier file's routes as a whole, like model-list.
	ExecutionRoutes map[string]ExecutionRouteConfig `yaml:"execution-routes"`
	// WorkspaceVersioning configures subject-root versioning for managed
	// workspaces (docs/archive/implementation-plans/workspace-versioning.md §31).
	WorkspaceVersioning WorkspaceVersioningConfig `yaml:"workspace-versioning"`
	// ControlDecisions selects how hufu's runtime control decisions use the
	// systemone decision model (docs/architecture/decision-primitive.md §59).
	// Each field resolves ./hufu.yaml, then ~/.config/hufu/hufu.yaml; a team's
	// own block overrides both, field by field.
	DecisionRuntime  settings.Config `yaml:"decision-runtime"`
	ControlDecisions control.Config  `yaml:"control-decisions"`
	// SemanticRetrieval controls canonical semantic memory retrieval
	// (default off). It resolves like ControlDecisions: ./hufu.yaml over
	// ~/.config/hufu/hufu.yaml, and a team's own block overrides both.
	SemanticRetrieval semantic.Config `yaml:"semantic-retrieval"`
	// Timeouts groups model-call timeouts into decision, sidecar, review and
	// provider categories; each field resolves like ControlDecisions.
	Timeouts llmtimeout.Settings `yaml:"timeouts"`
	// sources records which file last supplied each model-related key, so
	// callers can show where an effective value came from.
	sources map[string]string
	// profileSources records which file last supplied each named profile.
	profileSources map[string]string
	// Profiles are named bundles of CLI flag values, selectable with --profile.
	// Each value maps a flag name to a scalar string (or list for allowlisted
	// repeatable flags) the flag knows how to parse, e.g.
	//   profiles:
	//     batch: {unattended: "true", max-duration: "600"}
	Profiles map[string]map[string]ProfileValue `yaml:"profiles"`
	// DefaultProfile applies to hufu run when no --profile is supplied. Only
	// the project-local hufu.yaml may set it; user config defaults are ignored.
	DefaultProfile string `yaml:"default-profile,omitempty" json:"default-profile,omitempty"`
}

// PresentationConfig contains user-interface preferences only. These values
// never participate in runtime policy or session binding.
type PresentationConfig struct {
	Theme         string `yaml:"theme"`
	DisplayPreset string `yaml:"display-preset"`
}

func (c *Config) GetVars() map[string]string {
	if c.RawVars == nil {
		return nil
	}
	result := make(map[string]string)
	switch vars := c.RawVars.(type) {
	case map[string]interface{}:
		if err := yamlutil.FlattenYAML(vars, "", result); err != nil {
			hulog.Printf("warning: failed to flatten config vars: %v\n", err)
		}
	case map[interface{}]interface{}:
		stringMap := make(map[string]interface{}, len(vars))
		for k, v := range vars {
			stringMap[fmt.Sprintf("%v", k)] = v
		}
		if err := yamlutil.FlattenYAML(stringMap, "", result); err != nil {
			hulog.Printf("warning: failed to flatten config vars: %v\n", err)
		}
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

func LoadConfig() *Config {
	return LoadConfigWithDiagnostics(configDiagnosticWriter())
}

// LoadConfigWithDiagnostics sends configuration warnings to the supplied
// writer so a command can choose their format after resolving its profile.
func LoadConfigWithDiagnostics(diagnostics io.Writer) *Config {
	cfg := &Config{}
	homeDir, _ := os.UserHomeDir()
	homeConfigPath := filepath.Join(homeDir, ".config", "hufu", "hufu.yaml")

	cfg.mergeFromFileWithDiagnostics(homeConfigPath, diagnostics)
	// The default run profile belongs to the current project, not the user
	// config, even though named profiles themselves merge across both files.
	cfg.DefaultProfile = ""
	cfg.mergeFromFileWithDiagnostics("hufu.yaml", diagnostics)

	return cfg
}

func (c *Config) mergeFromFile(path string) {
	c.mergeFromFileWithDiagnostics(path, configDiagnosticWriter())
}

func configDiagnosticWriter() io.Writer {
	if hulog.IsQuiet() {
		return io.Discard
	}
	return os.Stderr
}

func (c *Config) mergeFromFileWithDiagnostics(path string, diagnostics io.Writer) {
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			c.decisionRuntimeError = fmt.Errorf("read configuration %s: %w", path, err)
		}
		return
	}
	var fileCfg Config
	if err := yaml.Unmarshal(data, &fileCfg); err != nil {
		if c.Media != nil || fileCfg.Media != nil {
			c.mediaPolicyError = err
		}
		// A malformed layer cannot prove which transport the operator intended.
		// Keep optional missing files valid, but refuse inference from an
		// unreadable or unparseable file instead of silently using defaults.
		c.decisionRuntimeError = fmt.Errorf("%s: invalid configuration", path)
		_, _ = fmt.Fprintf(diagnostics, "warning: failed to parse %s: %v\n", path, err)
		return
	}
	if diagnostics != io.Discard {
		warnUnknownConfigKeys(diagnostics, path, data)
	}
	c.mergeScalarFields(&fileCfg)
	c.recordSources(&fileCfg, path)
	c.WorkspaceVersioning.merge(fileCfg.WorkspaceVersioning)
	normalized, decisionErr := control.NormalizeTransport(fileCfg.DecisionRuntime.WithSource(path), fileCfg.ControlDecisions, path)
	if decisionErr != nil {
		c.decisionRuntimeError = decisionErr
	} else {
		c.DecisionRuntime = settings.Merge(c.DecisionRuntime, normalized)
	}
	if fileCfg.ControlDecisions.HasTransport() {
		_, _ = fmt.Fprintf(diagnostics, "warning: %s: control-decisions transport is deprecated; use decision-runtime\n", path)
	}
	c.ControlDecisions = control.Merge(c.ControlDecisions, fileCfg.ControlDecisions.PolicyOnly().WithSource(path))
	c.SemanticRetrieval = semantic.Merge(c.SemanticRetrieval, fileCfg.SemanticRetrieval)
	c.Timeouts = c.Timeouts.Merge(fileCfg.Timeouts)
	c.Cost.merge(fileCfg.Cost)
	c.mergeHooks(fileCfg.Hooks)
	if fileCfg.Notify.Enabled() {
		c.mergeNotify(fileCfg.Notify)
	}
	if len(fileCfg.Profiles) > 0 {
		if c.Profiles == nil {
			c.Profiles = make(map[string]map[string]ProfileValue)
		}
		if c.profileSources == nil {
			c.profileSources = make(map[string]string)
		}
		// Later files (./hufu.yaml) override earlier ones (~/.config) per profile name.
		for name, flags := range fileCfg.Profiles {
			c.Profiles[name] = flags
			c.profileSources[name] = path
		}
	}
	c.mergeProviders(fileCfg.Providers)
	if len(fileCfg.Backends) > 0 {
		if c.Backends == nil {
			c.Backends = make(map[string]BackendConfig)
		}
		for name, backend := range fileCfg.Backends {
			c.Backends[name] = backend
		}
	}
	fileVars := fileCfg.GetVars()
	if len(fileVars) > 0 {
		curVars := c.GetVars()
		if curVars == nil {
			curVars = make(map[string]string)
		}
		for k, v := range fileVars {
			curVars[k] = v
		}
		merged := make(map[string]interface{}, len(curVars))
		for k, v := range curVars {
			merged[k] = v
		}
		c.RawVars = merged
	}
}

func (c *Config) mergeScalarFields(fileCfg *Config) {
	if fileCfg.Media != nil {
		c.Media = fileCfg.Media.Clone()
		c.mediaPolicies = append(c.mediaPolicies, fileCfg.Media.Clone())
	}
	for _, field := range []struct{ dst, src *string }{
		{&c.ProviderURL, &fileCfg.ProviderURL}, {&c.ProviderAPIKey, &fileCfg.ProviderAPIKey},
		{&c.Model, &fileCfg.Model},
		{&c.WorkerModel, &fileCfg.WorkerModel}, {&c.CoordinatorModel, &fileCfg.CoordinatorModel},
		{&c.DefaultLLMBackend, &fileCfg.DefaultLLMBackend}, {&c.EmbeddingModel, &fileCfg.EmbeddingModel},
		{&c.SidecarModel, &fileCfg.SidecarModel}, {&c.PlanReviewerModel, &fileCfg.PlanReviewerModel},
		{&c.GuardModel, &fileCfg.GuardModel}, {&c.JudgeModel, &fileCfg.JudgeModel},
		{&c.StallThreshold, &fileCfg.StallThreshold},
		{&c.GracefulWrapUpTimeout, &fileCfg.GracefulWrapUpTimeout},
		{&c.DefaultProfile, &fileCfg.DefaultProfile},
		{&c.RestrictedPath, &fileCfg.RestrictedPath},
		{&c.Presentation.Theme, &fileCfg.Presentation.Theme},
		{&c.Presentation.DisplayPreset, &fileCfg.Presentation.DisplayPreset},
	} {
		if *field.src != "" {
			*field.dst = *field.src
		}
	}
	if len(fileCfg.ModelList) > 0 {
		c.ModelList = fileCfg.ModelList
	}
	if len(fileCfg.ExecutionRoutes) > 0 {
		c.ExecutionRoutes = fileCfg.ExecutionRoutes
	}
	if fileCfg.MaxConcurrent > 0 {
		c.MaxConcurrent = fileCfg.MaxConcurrent
	}
	if len(fileCfg.AllowedPaths) > 0 {
		c.AllowedPaths = fileCfg.AllowedPaths
	}
	c.NoNet = c.NoNet || fileCfg.NoNet
	c.ForceMCP = c.ForceMCP || fileCfg.ForceMCP
	c.ProjectContext = c.ProjectContext || fileCfg.ProjectContext
	if fileCfg.RestrictedSSH != nil {
		if c.RestrictedSSH == nil {
			cp := *fileCfg.RestrictedSSH
			c.RestrictedSSH = &cp
		} else {
			c.RestrictedSSH.Enabled = c.RestrictedSSH.Enabled || fileCfg.RestrictedSSH.Enabled
			if fileCfg.RestrictedSSH.InventoryPath != "" {
				c.RestrictedSSH.InventoryPath = fileCfg.RestrictedSSH.InventoryPath
			}
			if len(fileCfg.RestrictedSSH.Credentials) > 0 {
				if c.RestrictedSSH.Credentials == nil {
					c.RestrictedSSH.Credentials = make(map[string]string, len(fileCfg.RestrictedSSH.Credentials))
				}
				for k, v := range fileCfg.RestrictedSSH.Credentials {
					c.RestrictedSSH.Credentials[k] = v
				}
			}
			if len(fileCfg.RestrictedSSH.AllowedTargets) > 0 {
				c.RestrictedSSH.AllowedTargets = fileCfg.RestrictedSSH.AllowedTargets
			}
			if len(fileCfg.RestrictedSSH.AllowedEnvironments) > 0 {
				c.RestrictedSSH.AllowedEnvironments = fileCfg.RestrictedSSH.AllowedEnvironments
			}
			if len(fileCfg.RestrictedSSH.AllowedOperations) > 0 {
				c.RestrictedSSH.AllowedOperations = fileCfg.RestrictedSSH.AllowedOperations
			}
			if fileCfg.RestrictedSSH.MaxTargets > 0 {
				c.RestrictedSSH.MaxTargets = fileCfg.RestrictedSSH.MaxTargets
			}
			if len(fileCfg.RestrictedSSH.DeniedTools) > 0 {
				c.RestrictedSSH.DeniedTools = fileCfg.RestrictedSSH.DeniedTools
			}
		}
	}
}

// recordSources remembers path as the origin of every model-related key the
// file sets. Later files overwrite earlier entries, matching the merge.
func (c *Config) recordSources(fileCfg *Config, path string) {
	for key, set := range map[string]bool{
		"allowed-paths": len(fileCfg.AllowedPaths) > 0, "restricted-path": fileCfg.RestrictedPath != "",
		"model": fileCfg.Model != "", "worker-model": fileCfg.WorkerModel != "",
		"coordinator-model": fileCfg.CoordinatorModel != "", "sidecar-model": fileCfg.SidecarModel != "",
		"guard-model": fileCfg.GuardModel != "", "judge-model": fileCfg.JudgeModel != "",
		"plan-reviewer-model": fileCfg.PlanReviewerModel != "", "execution-routes": len(fileCfg.ExecutionRoutes) > 0,
	} {
		if !set {
			continue
		}
		if c.sources == nil {
			c.sources = make(map[string]string)
		}
		c.sources[key] = path
	}
}

// Source returns the file that supplied key (a hufu.yaml key such as
// "sidecar-model"), or "" when no loaded file set it.
func (c *Config) Source(key string) string {
	if c == nil {
		return ""
	}
	return c.sources[key]
}

// ProfileSource returns the file that supplied the named profile, or "" when
// no loaded file defined it.
func (c *Config) ProfileSource(name string) string {
	if c == nil {
		return ""
	}
	return c.profileSources[name]
}

func (c *Config) mergeHooks(hooks map[string]string) {
	if len(hooks) == 0 {
		return
	}
	if c.Hooks == nil {
		c.Hooks = make(map[string]string)
	}
	for k, v := range hooks {
		c.Hooks[k] = v
	}
}

func (c *Config) mergeProviders(providers map[string]ProviderConfig) {
	if len(providers) == 0 {
		return
	}
	if c.Providers == nil {
		c.Providers = make(map[string]ProviderConfig)
	}
	for k, v := range providers {
		existing, exists := c.Providers[k]
		if !exists {
			c.Providers[k] = v
			continue
		}
		if v.ProviderURL != "" {
			existing.ProviderURL = v.ProviderURL
		}
		if v.ProviderAPIKey != "" {
			existing.ProviderAPIKey = v.ProviderAPIKey
		}
		if v.Insecure {
			existing.Insecure = true
		}
		if v.IntrospectionType != "" {
			existing.IntrospectionType = v.IntrospectionType
		}
		if strings.TrimSpace(v.APIProtocol) != "" {
			existing.APIProtocol = v.APIProtocol
		}
		c.Providers[k] = existing
	}
}

// ResolveProviderURL resolves provider URL following priority order:
// 1. CLI flag
// 2. team config (passed as parameter)
// 3. agent.ProviderURL (passed as parameter)
// 4. hufu.yaml in current directory
// 5. ~/.config/hufu/hufu.yaml
// 6. default
func ResolveProviderURL(cliFlag string, teamCfgProviderURL string, agentProviderURL string) string {
	if cliFlag != "" {
		return cliFlag
	}
	if teamCfgProviderURL != "" {
		return teamCfgProviderURL
	}
	if agentProviderURL != "" {
		return agentProviderURL
	}
	cfg := LoadConfig()
	if cfg.ProviderURL != "" {
		return cfg.ProviderURL
	}
	return DefaultProviderURL
}

// ResolveProviderAPIKey resolves provider API key following priority order:
// 1. CLI flag
// 2. team config (passed as parameter)
// 3. hufu.yaml in current directory or ~/.config/hufu/hufu.yaml
// 4. HUFU_PROVIDER_API_KEY environment variable
// 5. default (empty string; the OpenAI-compatible local provider decides
// whether an Authorization header is needed)
func ResolveProviderAPIKey(cliFlag string, teamCfgAPIKey string) string {
	if cliFlag != "" {
		return cliFlag
	}
	if teamCfgAPIKey != "" {
		return teamCfgAPIKey
	}
	cfg := LoadConfig()
	if cfg.ProviderAPIKey != "" {
		return cfg.ProviderAPIKey
	}
	if envKey := os.Getenv("HUFU_PROVIDER_API_KEY"); envKey != "" {
		return envKey
	}
	return ""
}

func (c *Config) ResolveModelList(teamList []ModelEntry) []ModelEntry {
	if len(teamList) > 0 {
		return teamList
	}
	return c.ModelList
}

func (c *Config) ResolveSidecarModel(teamSidecar string) string {
	if teamSidecar != "" {
		return teamSidecar
	}
	return c.SidecarModel
}

func (c *Config) ResolveMaxConcurrent(teamMax int) int {
	if teamMax > 0 {
		return teamMax
	}
	if c.MaxConcurrent > 0 {
		return c.MaxConcurrent
	}
	return 0
}

// ResolveStallThreshold parses the stall-threshold duration string (e.g. "30m", "1800s", "1800")
// following priority: team.yaml stall-threshold > hufu.yaml stall-threshold.
// Returns 0 if none is configured or if parsing fails.
func (c *Config) ResolveStallThreshold(teamStall string) time.Duration {
	val := strings.TrimSpace(teamStall)
	if val == "" {
		val = strings.TrimSpace(c.StallThreshold)
	}
	if val == "" {
		return 0
	}
	if d, err := time.ParseDuration(val); err == nil && d > 0 {
		return d
	}
	if secs, err := strconv.Atoi(val); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	return 0
}

func (c *Config) ResolveGuardModel(teamGuard, teamSidecar string) string {
	if teamGuard != "" {
		return teamGuard
	}
	if c.GuardModel != "" {
		return c.GuardModel
	}
	if teamSidecar != "" {
		return teamSidecar
	}
	return c.SidecarModel
}

// ResolveJudgeModel falls back to the sidecar model (not the main model):
// judging is a cheap classification task, and defaulting to the sidecar
// avoids silently doubling main-model cost. An empty result disables the
// judge, and multi-model results use the concatenation merge.
func (c *Config) ResolveJudgeModel(teamJudge, teamSidecar string) string {
	if teamJudge != "" {
		return teamJudge
	}
	if c.JudgeModel != "" {
		return c.JudgeModel
	}
	if teamSidecar != "" {
		return teamSidecar
	}
	return c.SidecarModel
}

func (c *Config) ResolvePlanReviewerModel(teamPlanReviewer, teamModel string) string {
	if teamPlanReviewer != "" {
		return teamPlanReviewer
	}
	if c.PlanReviewerModel != "" {
		return c.PlanReviewerModel
	}
	if teamModel != "" {
		return teamModel
	}
	return c.Model
}

// ResolveModel returns the effective default model following priority:
// team.yaml model > hufu.yaml model.
func (c *Config) ResolveModel(teamModel string) string {
	if teamModel != "" {
		return teamModel
	}
	return c.Model
}

// ResolveWorkerModel applies the canonical worker-model hierarchy while
// retaining legacy model values as the final compatibility fallback.
func (c *Config) ResolveWorkerModel(teamWorkerModel, legacyTeamModel string) string {
	if teamWorkerModel != "" {
		return teamWorkerModel
	}
	if c.WorkerModel != "" {
		return c.WorkerModel
	}
	return c.ResolveModel(legacyTeamModel)
}

// ResolveCoordinatorModel applies the independent coordinator target
// hierarchy. Legacy model remains a read-only fallback for existing configs.
func (c *Config) ResolveCoordinatorModel(teamCoordinatorModel, legacyTeamModel string) string {
	if teamCoordinatorModel != "" {
		return teamCoordinatorModel
	}
	if c.CoordinatorModel != "" {
		return c.CoordinatorModel
	}
	return c.ResolveModel(legacyTeamModel)
}

func (c *Config) GetHooks() map[string]string {
	if c.Hooks == nil {
		return nil
	}
	return c.Hooks
}

func (c *Config) mergeNotify(other notify.NotifyConfig) {
	if other.OSC {
		c.Notify.OSC = true
	}
	if other.Command != "" {
		c.Notify.Command = other.Command
	}
	if len(other.Events) > 0 {
		c.Notify.Events = other.Events
	}
}

func (c *Config) ResolveNotify(teamNotify notify.NotifyConfig) notify.NotifyConfig {
	result := notify.NotifyConfig{
		OSC:     c.Notify.OSC,
		Command: c.Notify.Command,
		Events:  c.Notify.Events,
	}
	if teamNotify.OSC {
		result.OSC = true
	}
	if teamNotify.Command != "" {
		result.Command = teamNotify.Command
	}
	if len(teamNotify.Events) > 0 {
		result.Events = teamNotify.Events
	}
	return result
}

// ProviderURLToOllamaAPI converts a provider URL (e.g. http://localhost:11434/v1)
// to the Ollama API URL (e.g. http://localhost:11434/api).
func ProviderURLToOllamaAPI(providerURL string) string {
	u := strings.TrimRight(providerURL, "/")
	u = strings.TrimSuffix(u, "/v1")
	return u + "/api"
}

// MergeProviderConfigs merges team-level provider configs on top of hufu-level configs.
// Team values take precedence for each field.
func MergeProviderConfigs(hufuProviders, teamProviders map[string]ProviderConfig) map[string]ProviderConfig {
	result := make(map[string]ProviderConfig)
	for k, v := range hufuProviders {
		result[k] = v
	}
	for k, v := range teamProviders {
		existing, exists := result[k]
		if !exists {
			result[k] = v
			continue
		}
		if v.ProviderURL != "" {
			existing.ProviderURL = v.ProviderURL
		}
		if v.ProviderAPIKey != "" {
			existing.ProviderAPIKey = v.ProviderAPIKey
		}
		if v.Insecure {
			existing.Insecure = true
		}
		if v.IntrospectionType != "" {
			existing.IntrospectionType = v.IntrospectionType
		}
		if strings.TrimSpace(v.APIProtocol) != "" {
			existing.APIProtocol = v.APIProtocol
		}
		result[k] = existing
	}
	return result
}
