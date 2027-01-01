package team

import (
	"bytes"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/config"
	"github.com/kjelly/hufu/internal/cost"
	"github.com/kjelly/hufu/internal/decisionrt/catalog"
	"github.com/kjelly/hufu/internal/decisionrt/control"
	"github.com/kjelly/hufu/internal/decisionrt/settings"
	"github.com/kjelly/hufu/internal/media"
	"github.com/kjelly/hufu/internal/notify"
	"github.com/kjelly/hufu/internal/semantic"
	"github.com/kjelly/hufu/internal/sshpolicy"
	"github.com/kjelly/hufu/internal/yamlutil"
)

// Schema versions a team.yaml/team.yml manifest can declare. See
// docs/archive/implementation-plans/team-schema-versioning.md.
const (
	// SchemaVersionLegacyFlatV0 identifies a manifest with no apiVersion
	// envelope: the original flat top-level shape (§3 principle 3).
	SchemaVersionLegacyFlatV0 = "legacy-flat-v0"
	// SchemaVersionV1Alpha1 is the `apiVersion: hufu.io/v1alpha1` envelope.
	SchemaVersionV1Alpha1 = "hufu.io/v1alpha1"

	manifestKindAgentTeam = "AgentTeam"
)

// UnsupportedSchemaVersionError is returned when a manifest declares an
// apiVersion this build does not recognize. Per §3 principle 4, an unknown
// version fails closed rather than falling back to best-effort parsing.
type UnsupportedSchemaVersionError struct {
	File       string
	APIVersion string
}

func (e *UnsupportedSchemaVersionError) Error() string {
	return fmt.Sprintf("%s: unsupported apiVersion %q (supported: %q, or omit apiVersion for the legacy flat schema)", e.File, e.APIVersion, SchemaVersionV1Alpha1)
}

// UnsupportedManifestKindError is returned when a hufu.io/v1alpha1 manifest
// declares a kind other than AgentTeam.
type UnsupportedManifestKindError struct {
	File string
	Kind string
}

func (e *UnsupportedManifestKindError) Error() string {
	return fmt.Sprintf("%s: unsupported kind %q (expected %q)", e.File, e.Kind, manifestKindAgentTeam)
}

// ManifestMetadataNameMismatchError is returned when a hufu.io/v1alpha1
// manifest declares both metadata.name and spec.name with different,
// non-empty values. v1alpha1 keeps spec.name for now (§7: no field renames
// in this version) but metadata.name is the manifest's canonical identity,
// so the two disagreeing is an authoring error, not a value to silently
// pick a winner for.
type ManifestMetadataNameMismatchError struct {
	File         string
	MetadataName string
	SpecName     string
}

func (e *ManifestMetadataNameMismatchError) Error() string {
	return fmt.Sprintf("%s: metadata.name %q does not match spec.name %q; remove one or make them match", e.File, e.MetadataName, e.SpecName)
}

// TeamMetadata is the hufu.io/v1alpha1 manifest's metadata block.
type TeamMetadata struct {
	Name        string            `yaml:"name"`
	Labels      map[string]string `yaml:"labels,omitempty"`
	Annotations map[string]string `yaml:"annotations,omitempty"`
}

// TeamSpecV1Alpha1 is the `spec:` block of a hufu.io/v1alpha1 AgentTeam
// manifest. It inlines teamManifestSpecFields — the exact same field set
// the legacy flat schema decodes at its top level — because v1alpha1 does
// not rename or restructure the authored contract in this version (§7): it
// only wraps the existing contract in an envelope. Unlike the legacy
// schema, it has no `advanced:` alias namespace; strict decoding rejects
// that key as unknown here (§7).
type TeamSpecV1Alpha1 struct {
	teamManifestSpecFields `yaml:",inline"`
}

// TeamManifest is the raw decoded shape of a hufu.io/v1alpha1 team.yaml.
type TeamManifest struct {
	APIVersion string           `yaml:"apiVersion"`
	Kind       string           `yaml:"kind"`
	Metadata   TeamMetadata     `yaml:"metadata"`
	Spec       TeamSpecV1Alpha1 `yaml:"spec"`
}

// NormalizedTeamConfig pairs a loaded team's detected schema version with
// its normalized runtime config, for callers that need to report or gate on
// the source format (e.g. a future `hufu team validate` schema line)
// without re-detecting it.
type NormalizedTeamConfig struct {
	Version string
	Config  agent.TeamConfig
}

// teamManifestSpecFields is the shared authoring field set for both the
// legacy flat team.yaml top level and the hufu.io/v1alpha1 `spec:` block.
// Declaring it once and inline-embedding it into both teamConfigYAML
// (parse.go) and TeamSpecV1Alpha1 (above) is what makes
// TestLegacyAndV1Alpha1NormalizeIdentically true by construction — there is
// exactly one field/tag declaration to keep in sync, not two independently
// maintained structs that could silently drift apart.
// Every field carries an explicit `omitempty` (added on top of the same
// tags teamConfigYAML always had): this struct is now also an *encode*
// target for the migrator (team_manifest_migrate.go), and every zero value
// here already means "unset, use the built-in default" throughout
// parseTeamYML's `if x != ""`/`if x > 0`/`if x` mapping below — so omitting
// a zero field on encode is exactly as meaningful as omitting the key was
// on the original authored YAML, and changes nothing about strict decode
// (omitempty only affects marshaling).
type teamManifestSpecFields struct {
	Media                    *media.Policy          `yaml:"media,omitempty"`
	RequestAcceptance        bool                   `yaml:"request-acceptance,omitempty"`
	Agents                   *teamAgentDeclarations `yaml:"agents,omitempty"`
	Preset                   string                 `yaml:"preset,omitempty"`
	Name                     string                 `yaml:"name,omitempty"`
	Description              string                 `yaml:"description,omitempty"`
	MaxRounds                int                    `yaml:"max-rounds,omitempty"`
	MinimumCoordinatorRounds int                    `yaml:"minimum-coordinator-rounds,omitempty"`
	MaxSteps                 int                    `yaml:"max-steps,omitempty"`
	Workspace                string                 `yaml:"workspace,omitempty"`
	Timeout                  int64                  `yaml:"timeout,omitempty"`
	VerifyTimeout            int64                  `yaml:"verify-timeout,omitempty"`
	// MaxRetries is a pointer so an omitted key (built-in default) can be
	// distinguished from an explicit "max-retries: 0" override; the zero
	// value of a plain int is indistinguishable from an explicit 0.
	MaxRetries      *int                        `yaml:"max-retries,omitempty"`
	AutoReport      bool                        `yaml:"auto-report,omitempty"`
	ExecutionReport agent.ExecutionReportConfig `yaml:"execution-report,omitempty"`

	ResultRepairFallbackModel string `yaml:"result-repair-fallback-model,omitempty"`

	AllowFreeTextResults bool                              `yaml:"allow-free-text-results,omitempty"`
	Model                string                            `yaml:"model,omitempty"`
	WorkerModel          string                            `yaml:"worker-model,omitempty"`
	CoordinatorModel     string                            `yaml:"coordinator-model,omitempty"`
	DefaultLLMBackend    string                            `yaml:"default-llm-backend,omitempty"`
	ContextWindow        int                               `yaml:"context-window,omitempty"`
	Temperature          string                            `yaml:"temperature,omitempty"`
	MaxTokens            string                            `yaml:"max-tokens,omitempty"`
	TopP                 string                            `yaml:"top-p,omitempty"`
	TopK                 string                            `yaml:"top-k,omitempty"`
	ReasoningEffort      string                            `yaml:"reasoning-effort,omitempty"`
	Skills               string                            `yaml:"skills,omitempty"`
	SkillsExclude        string                            `yaml:"skills-exclude,omitempty"`
	ProviderURL          string                            `yaml:"provider-url,omitempty"`
	ProviderAPIKey       string                            `yaml:"provider-api-key,omitempty"`
	Providers            map[string]config.ProviderConfig  `yaml:"providers,omitempty"`
	Backends             map[string]config.BackendConfig   `yaml:"backends,omitempty"`
	ModelList            []config.ModelEntry               `yaml:"model-list,omitempty"`
	SidecarModel         string                            `yaml:"sidecar-model,omitempty"`
	OperationPolicy      string                            `yaml:"operation-policy,omitempty"`
	GuardModel           string                            `yaml:"guard-model,omitempty"`
	JudgeModel           string                            `yaml:"judge-model,omitempty"`
	PlanReviewerModel    string                            `yaml:"plan-reviewer-model,omitempty"`
	MaxConcurrent        int                               `yaml:"max-concurrent,omitempty"`
	StallThreshold       string                            `yaml:"stall-threshold,omitempty"`
	MaxCoordinatorTurns  int                               `yaml:"max-coordinator-turns,omitempty"`
	EscalateOnRetry      bool                              `yaml:"escalate-on-retry,omitempty"`
	AutoSkills           bool                              `yaml:"auto-skills,omitempty"`
	Notify               notify.NotifyConfig               `yaml:"notify,omitempty"`
	AllowedPaths         interface{}                       `yaml:"allowed-paths,omitempty"`
	RestrictedPath       string                            `yaml:"restricted-path,omitempty"`
	NoNet                bool                              `yaml:"no-net,omitempty"`
	ForceMCP             bool                              `yaml:"force-mcp,omitempty"`
	RestrictedSSH        *sshpolicy.TeamPolicy             `yaml:"restricted-ssh,omitempty"`
	ProjectContext       bool                              `yaml:"project-context,omitempty"`
	Shell                string                            `yaml:"shell,omitempty"`
	Vars                 map[string]interface{}            `yaml:"vars,omitempty"`
	DeprecatedVars       map[string]string                 `yaml:"deprecated-vars,omitempty"`
	Inputs               map[string]runInputDefinitionYAML `yaml:"inputs,omitempty"`
	// WorkerContextSize is a token budget, not a character count; the YAML
	// key is kept as-is for backward compatibility.
	WorkerContextSize  int                                   `yaml:"worker-context-size,omitempty"`
	ToolsAllowed       interface{}                           `yaml:"tools,omitempty"` // tools.allowed/tools.denied in YAML - string or []string
	Requirements       agent.ContractRequirements            `yaml:"requires,omitempty"`
	Delegation         rawDelegationPolicy                   `yaml:"delegation,omitempty"`
	Preflight          []agent.CapabilityRequirement         `yaml:"preflight,omitempty"`
	RequiredResources  []agent.RequiredResourceSpec          `yaml:"required-resources,omitempty"`
	Workflow           agent.WorkflowConfig                  `yaml:"workflow,omitempty"`
	Policies           agent.WorkflowPolicies                `yaml:"policies,omitempty"`
	Capabilities       agent.CapabilityConfig                `yaml:"capabilities,omitempty"`
	Verification       agent.VerificationConfig              `yaml:"verification,omitempty"`
	Retry              agent.RetryConfig                     `yaml:"retry,omitempty"`
	Decision           DecisionAuthoringConfig               `yaml:"decision,omitempty"`
	DecisionRuntime    settings.Config                       `yaml:"decision-runtime,omitempty"`
	DecisionPrimitives map[string]catalog.Entry              `yaml:"decision-primitives,omitempty"`
	ControlDecisions   control.Config                        `yaml:"control-decisions,omitempty"`
	SemanticRetrieval  semantic.Config                       `yaml:"semantic-retrieval,omitempty"`
	Belief             *agent.BeliefConfig                   `yaml:"belief,omitempty"`
	DiagnosticLoop     *agent.DiagnosticLoopConfig           `yaml:"diagnostic-loop,omitempty"`
	Request            RequestAuthoringConfig                `yaml:"request,omitempty"`
	CapabilityRegistry map[string][]agent.DeclaredCapability `yaml:"capability-registry,omitempty"`
	RoutingPolicy      agent.RoutingPolicyConfig             `yaml:"routing-policy,omitempty"`
	ActionProviders    map[string]agent.ActionProviderConfig `yaml:"action-providers,omitempty"`
	// ActionCatalog stays opaque here so strict decode only checks the
	// top-level key; loadActionCatalog decodes each entry into a finding.
	ActionCatalog           map[string]yaml.Node                    `yaml:"action-catalog,omitempty"`
	SubagentProviderDefault string                                  `yaml:"subagent-provider-default,omitempty"`
	SubagentProviders       map[string]agent.SubagentProviderConfig `yaml:"subagent-providers,omitempty"`
	// Kept as an opaque map here because MCP server loading is owned by the
	// session layer; declaring the key preserves this long-standing manifest
	// field while strict validation still rejects unknown top-level keys.
	MCPServers               map[string]interface{}         `yaml:"mcp-servers,omitempty"`
	Unattended               bool                           `yaml:"unattended,omitempty"`
	AutoApprove              bool                           `yaml:"auto-approve,omitempty"`
	MaxWallClock             int64                          `yaml:"max-duration,omitempty"`
	MaxTotalTokens           int64                          `yaml:"max-total-tokens,omitempty"`
	Cost                     *cost.PolicyConfig             `yaml:"cost,omitempty"`
	Acceptance               interface{}                    `yaml:"acceptance,omitempty"`
	Rollback                 string                         `yaml:"rollback,omitempty"`
	ExecutionProfile         string                         `yaml:"execution-profile,omitempty"`
	GoalMode                 string                         `yaml:"goal-mode,omitempty"`
	Reliability              rawReliabilityConfig           `yaml:"reliability,omitempty"`
	WorkerMemory             rawWorkerMemoryPolicy          `yaml:"worker-memory,omitempty"`
	WorkerWorkspace          *agent.WorkerWorkspaceSpec     `yaml:"worker-workspace,omitempty"`
	ExecutionRoute           string                         `yaml:"execution-route,omitempty"`
	ResultTransport          agent.ResultTransport          `yaml:"result-transport,omitempty"`
	CollectorResponseChannel agent.CollectorResponseChannel `yaml:"collector-response-channel,omitempty"`
	MemoryLearning           rawMemoryLearningPolicy        `yaml:"memory-learning,omitempty"`
	ContextRouting           agent.ContextRoutingPolicy     `yaml:"context-routing,omitempty"`
	Compaction               rawCompactionPolicy            `yaml:"compaction,omitempty"`
	ContextArtifacts         *rawContextArtifactsPolicy     `yaml:"context-artifacts,omitempty"`
	Contracts                []TaskDef                      `yaml:"contracts,omitempty"`
	Tasks                    []TaskDef                      `yaml:"tasks,omitempty"` // Deprecated read alias.
}

// manifestEnvelope is a minimal, non-strict probe used only to detect
// apiVersion/kind before committing to a full decode (§5: "不得先 decode
// current struct 再猜版本" — detect the envelope first, then dispatch to the
// matching strict decoder, never the other way around). A legacy-flat
// manifest simply has neither key, which is not an error.
type manifestEnvelope struct {
	APIVersion string `yaml:"apiVersion"`
	Kind       string `yaml:"kind"`
}

const (
	maxManifestTemplateVars      = 256
	maxManifestTemplateVarKeyLen = 256
	maxManifestTemplateVarValue  = 64 << 10
	maxManifestTemplateVarsBytes = 256 << 10
	manifestTemplateProbeMarker  = "__HUFU_BOOTSTRAP_TEMPLATE_PLACEHOLDER__"
)

type manifestVarsEnvelope struct {
	APIVersion string         `yaml:"apiVersion"`
	Vars       map[string]any `yaml:"vars"`
	Spec       struct {
		Vars map[string]any `yaml:"vars"`
	} `yaml:"spec"`
}

func manifestTemplateVars(data []byte, filename string, overrides map[string]string) (map[string]string, error) {
	var envelope manifestVarsEnvelope
	probeData := placeholderRegex.ReplaceAll(data, []byte(manifestTemplateProbeMarker))
	if err := yaml.Unmarshal(probeData, &envelope); err != nil {
		return nil, fmt.Errorf("bootstrap template vars from %s: %w", filename, err)
	}
	raw := envelope.Vars
	if strings.TrimSpace(envelope.APIVersion) != "" {
		raw = envelope.Spec.Vars
	}
	teamVars := make(map[string]string)
	if err := yamlutil.FlattenYAML(raw, "", teamVars); err != nil {
		return nil, fmt.Errorf("bootstrap template vars from %s: %w", filename, err)
	}
	effective := maps.Clone(teamVars)
	if effective == nil {
		effective = make(map[string]string)
	}
	maps.Copy(effective, overrides)
	if err := validateManifestTemplateVars(effective, filename); err != nil {
		return nil, err
	}
	return effective, nil
}

func validateManifestTemplateVars(vars map[string]string, filename string) error {
	if len(vars) > maxManifestTemplateVars {
		return fmt.Errorf("bootstrap template vars from %s: %d variables exceeds limit %d", filename, len(vars), maxManifestTemplateVars)
	}
	total := 0
	for key, value := range vars {
		if strings.Contains(key, manifestTemplateProbeMarker) || strings.Contains(value, manifestTemplateProbeMarker) || strings.Contains(key, "{@") || strings.Contains(key, "@}") || strings.Contains(value, "{@") || strings.Contains(value, "@}") {
			return fmt.Errorf("bootstrap template vars from %s: variable %q contains a recursive template delimiter", filename, key)
		}
		if len(key) == 0 || len(key) > maxManifestTemplateVarKeyLen {
			return fmt.Errorf("bootstrap template vars from %s: variable key length must be between 1 and %d bytes", filename, maxManifestTemplateVarKeyLen)
		}
		if len(value) > maxManifestTemplateVarValue {
			return fmt.Errorf("bootstrap template vars from %s: variable %q exceeds %d bytes", filename, key, maxManifestTemplateVarValue)
		}
		total += len(key) + len(value)
		if total > maxManifestTemplateVarsBytes {
			return fmt.Errorf("bootstrap template vars from %s: variables exceed %d bytes", filename, maxManifestTemplateVarsBytes)
		}
	}
	return nil
}

// RenderTeamManifest renders captured manifest bytes with the loader's variable
// binding rules. It does not read files, compile contracts or start services.
func RenderTeamManifest(data []byte, filename string, overrides map[string]string) ([]byte, map[string]string, error) {
	return renderTeamManifest(data, filename, overrides)
}

func renderTeamManifest(data []byte, filename string, overrides map[string]string) ([]byte, map[string]string, error) {
	vars, err := manifestTemplateVars(data, filename, overrides)
	if err != nil {
		return nil, nil, err
	}
	rendered, err := applyTemplate(string(data), filename, vars)
	if err != nil {
		return nil, nil, fmt.Errorf("template error in team config: %w", err)
	}
	if strings.Contains(rendered, "{@") || strings.Contains(rendered, "@}") {
		return nil, nil, fmt.Errorf("template error in team config: unresolved template placeholder remains in %s", filename)
	}
	return []byte(rendered), vars, nil
}

func resolveTeamManifestTemplateVars(teamDir string, overrides map[string]string) (map[string]string, error) {
	data, filename, found, err := findTeamManifestFile(teamDir)
	if err != nil {
		return nil, err
	}
	if !found {
		vars := maps.Clone(overrides)
		if vars == nil {
			vars = make(map[string]string)
		}
		return vars, nil
	}
	return manifestTemplateVars(data, filename, overrides)
}

// readTeamManifestSource finds team.yml/team.yaml under teamDir, applies
// templating, and returns its bytes. found is false only when neither file
// exists — that is not an error; a team.yaml is optional and callers fall
// back to defaults.
func readTeamManifestSource(teamDir string, vars map[string]string) (data []byte, filename string, found bool, err error) {
	data, filename, found, err = findTeamManifestFile(teamDir)
	if err != nil || !found {
		return data, filename, found, err
	}
	templated, _, err := renderTeamManifest(data, filename, vars)
	if err != nil {
		return nil, filename, true, err
	}
	return templated, filename, true, nil
}

// findTeamManifestFile locates team.yml/team.yaml under teamDir and returns
// its raw bytes, without applying templating. Most callers want
// readTeamManifestSource instead; this exists for the migrator
// (team_manifest_migrate.go), which must not bake a rendered `{{.Var}}`
// substitution into the migrated output — it operates on the literal
// source text.
func findTeamManifestFile(teamDir string) (data []byte, filename string, found bool, err error) {
	for _, name := range []string{"team.yml", "team.yaml"} {
		d, readErr := os.ReadFile(filepath.Join(teamDir, name))
		if readErr == nil {
			return d, name, true, nil
		}
	}
	return nil, "", false, nil
}

// DetectTeamSchemaVersion reports which schema a team.yaml/team.yml
// declares, without fully decoding or validating it: SchemaVersionLegacyFlatV0
// (no team.yaml, or no apiVersion key), or the exact apiVersion string
// otherwise. Intended for `hufu team validate`/`team explain`-style
// schema/source-format reporting (§9); it does not itself validate that the
// version is supported.
func DetectTeamSchemaVersion(teamDir string, vars map[string]string) (string, error) {
	data, _, found, err := readTeamManifestSource(teamDir, vars)
	if err != nil {
		return "", err
	}
	if !found {
		return SchemaVersionLegacyFlatV0, nil
	}
	var envelope manifestEnvelope
	if err := yaml.Unmarshal(data, &envelope); err != nil {
		return "", fmt.Errorf("detect team manifest envelope: %w", err)
	}
	if envelope.APIVersion == "" {
		return SchemaVersionLegacyFlatV0, nil
	}
	return envelope.APIVersion, nil
}

// decodeTeamManifestYAML is the schema-version dispatch point every
// team.yaml/team.yml decode goes through (§5/§6 loader pipeline: detect
// envelope → strict decoder for version → normalize). It returns the same
// teamConfigYAML shape regardless of source schema, so every line of
// parseTeamYML downstream of this call is identical for both
// legacy-flat-v0 and hufu.io/v1alpha1 sources — the mechanism that makes
// TestLegacyAndV1Alpha1NormalizeIdentically hold by construction rather
// than by two independently maintained code paths agreeing by luck.
func decodeTeamManifestYAML(file string, data []byte) (teamConfigYAML, string, error) {
	if bytes.Contains(data, []byte("result-transport")) || bytes.Contains(data, []byte("collector-response-channel")) {
		if err := validateResultTransportAuthoring(data, true); err != nil {
			return teamConfigYAML{}, "", fmt.Errorf("team manifest %s: %w", file, err)
		}
	}
	var envelope manifestEnvelope
	if err := yaml.Unmarshal(data, &envelope); err != nil {
		return teamConfigYAML{}, "", fmt.Errorf("detect team manifest envelope: %w", err)
	}

	switch envelope.APIVersion {
	case "":
		var yc teamConfigYAML
		decoder := yaml.NewDecoder(bytes.NewReader(data))
		decoder.KnownFields(true)
		if err := decoder.Decode(&yc); err != nil {
			return teamConfigYAML{}, "", teamManifestDecodeError(file, "", err)
		}
		if err := annotateManifestAuthoringPresence(data, SchemaVersionLegacyFlatV0, &yc); err != nil {
			return teamConfigYAML{}, "", teamManifestInlineError(file, "", err)
		}
		if err := normalizeManifestContracts(data, SchemaVersionLegacyFlatV0, &yc); err != nil {
			return teamConfigYAML{}, "", err
		}
		if err := mergeAdvancedNamespace(&yc); err != nil {
			return teamConfigYAML{}, "", fmt.Errorf("invalid team config: %w", err)
		}
		return yc, SchemaVersionLegacyFlatV0, nil

	case SchemaVersionV1Alpha1:
		if envelope.Kind != manifestKindAgentTeam {
			return teamConfigYAML{}, "", &UnsupportedManifestKindError{File: file, Kind: envelope.Kind}
		}
		var manifest TeamManifest
		decoder := yaml.NewDecoder(bytes.NewReader(data))
		decoder.KnownFields(true)
		if err := decoder.Decode(&manifest); err != nil {
			return teamConfigYAML{}, "", teamManifestDecodeError(file, "spec.", err)
		}
		metadataName := strings.TrimSpace(manifest.Metadata.Name)
		if metadataName == "" {
			return teamConfigYAML{}, "", fmt.Errorf("%s: metadata.name is required for apiVersion %s", file, SchemaVersionV1Alpha1)
		}
		if specName := strings.TrimSpace(manifest.Spec.Name); specName != "" && specName != metadataName {
			return teamConfigYAML{}, "", &ManifestMetadataNameMismatchError{File: file, MetadataName: metadataName, SpecName: specName}
		}
		yc := teamConfigYAML{teamManifestSpecFields: manifest.Spec.teamManifestSpecFields}
		yc.Name = metadataName
		if err := annotateManifestAuthoringPresence(data, SchemaVersionV1Alpha1, &yc); err != nil {
			return teamConfigYAML{}, "", teamManifestInlineError(file, "spec.", err)
		}
		if err := normalizeManifestContracts(data, SchemaVersionV1Alpha1, &yc); err != nil {
			return teamConfigYAML{}, "", err
		}
		return yc, SchemaVersionV1Alpha1, nil

	default:
		return teamConfigYAML{}, "", &UnsupportedSchemaVersionError{File: file, APIVersion: envelope.APIVersion}
	}
}

// annotateManifestAuthoringPresence records manifest keys whose zero value is
// semantically different from absence. YAML unmarshalling into a value field
// cannot distinguish request: {} from an omitted request key, so this scan is
// intentionally performed on the already version-dispatched mapping node.
func annotateManifestAuthoringPresence(data []byte, version string, yc *teamConfigYAML) error {
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return fmt.Errorf("scan manifest authoring presence: %w", err)
	}
	if len(document.Content) == 0 || document.Content[0].Kind != yaml.MappingNode {
		return fmt.Errorf("scan manifest authoring presence: manifest must be a mapping")
	}
	mapping := document.Content[0]
	if version == SchemaVersionV1Alpha1 {
		for i := 0; i < len(mapping.Content); i += 2 {
			if mapping.Content[i].Value != "spec" {
				continue
			}
			mapping = mapping.Content[i+1]
			break
		}
	}
	if mapping.Kind != yaml.MappingNode {
		return fmt.Errorf("scan manifest authoring presence: spec must be a mapping")
	}
	fields, err := manifestMapping(mapping, make(map[*yaml.Node]bool))
	if err != nil {
		return err
	}
	if pair, exists := fields["preset"]; exists {
		node, err := compositionScalar(pair[1])
		if err != nil || node.Tag != "!!str" || strings.TrimSpace(node.Value) == "" {
			return fmt.Errorf("preset must be a non-empty string (line %d, column %d)", pair[0].Line, pair[0].Column)
		}
	}
	if pair, exists := fields["agents"]; exists {
		if scalar, err := compositionScalar(pair[1]); err == nil && scalar.Tag == "!!null" {
			return &inlineAgentDecodeError{field: "agents", line: pair[0].Line, column: pair[0].Column, cause: fmt.Errorf("agents must be a non-null mapping")}
		}
	}
	seen := make(map[string]struct{}, len(mapping.Content)/2)
	for i := 0; i < len(mapping.Content); i += 2 {
		key, value := mapping.Content[i], mapping.Content[i+1]
		if _, ok := seen[key.Value]; ok {
			return fmt.Errorf("manifest field %q is duplicated", key.Value)
		}
		seen[key.Value] = struct{}{}
		if key.Value != "request" {
			continue
		}
		if value.Tag == "!!null" {
			return fmt.Errorf("request must be a non-null mapping")
		}
		yc.requestSet = true
	}
	return nil
}
