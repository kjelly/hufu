package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/manifoldco/promptui"

	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/config"
	"github.com/kjelly/hufu/internal/hooks"
	"github.com/kjelly/hufu/internal/mcp"
	"github.com/kjelly/hufu/internal/notify"
	"github.com/kjelly/hufu/internal/readline"
	"github.com/kjelly/hufu/internal/runtimestore"
	"github.com/kjelly/hufu/internal/team"
	"github.com/kjelly/hufu/internal/tools"
)

type teamContext struct {
	teamName    string
	session     *team.TeamSession
	coordinator *team.Coordinator
	sessionData *team.SessionData
	notifier    *notify.Notifier
	// roleSources names the configuration layer behind each role model.
	roleSources []roleModelSource
	// mcpManager is created by loadTeamCommon and owned by this context:
	// Coordinator.Close leaves caller-supplied resources open.
	mcpManager *mcp.MCPToolManager
}

// Close stops the coordinator first, because its workers may still hold MCP
// tools, then closes the MCP manager and releases the workspace lease. Every
// step runs even when an earlier one fails.
func (tc *teamContext) Close() error {
	if tc == nil {
		return nil
	}
	var coordinatorErr error
	if tc.coordinator != nil {
		coordinatorErr = tc.coordinator.Close()
	}
	mcpManager := tc.mcpManager
	tc.mcpManager = nil
	mcpErr := closeTeamMCPManager(mcpManager)
	return errors.Join(coordinatorErr, mcpErr, closeSessionWorkspaceLease(tc.session))
}

func closeTeamContexts(contexts map[string]*teamContext) error {
	var closeErrs []error
	for _, name := range slices.Sorted(maps.Keys(contexts)) {
		if err := contexts[name].Close(); err != nil {
			closeErrs = append(closeErrs, fmt.Errorf("close team %q: %w", name, err))
		}
	}
	return errors.Join(closeErrs...)
}

// applyUnattendedAndBudget configures the coordinator's unattended mode,
// run budgets, and acceptance check from the CLI flags and team config.
// CLI flags take precedence; team.yaml values are the fallback.
func applyUnattendedAndBudget(coordinator *team.Coordinator, session *team.TeamSession) error {
	prof := coordinator.ExecutionProfile()
	coordinator.SetUnattended(opts.unattended || session.Config.Unattended || prof.IsUnattended())
	coordinator.SetAutoApprove(opts.autoApprove || session.Config.AutoApprove)
	coordinator.SetNoJournal(opts.noJournal)

	budgetSeconds := opts.maxDuration
	if budgetSeconds == 0 {
		budgetSeconds = session.Config.MaxWallClock
	}
	budgetTokens := opts.maxTotalTokens
	if budgetTokens == 0 {
		budgetTokens = session.Config.MaxTotalTokens
	}
	coordinator.SetBudget(budgetSeconds, budgetTokens)

	// The run-scoped decision profile is validated here, before any task runs:
	// an unknown profile must fail the run rather than be discovered mid-flight
	// (spec §8, §9).
	coordinator.SetDecisionProfile(opts.decisionProfile)
	if err := coordinator.ValidateDecisionProfiles(session.ContractTasks); err != nil {
		return err
	}
	// NewCoordinator has already validated and installed the acceptance
	// contract from TeamConfig. Do not call the legacy setter again: an empty
	// legacy value is an explicit empty contract in outcome mode and would
	// otherwise create a rejected audit entry on every run. The guard keeps this
	// fallback useful for callers that construct a session without a spec.
	if session.Config.AcceptanceSpec == nil && strings.TrimSpace(session.Config.Acceptance) != "" {
		if err := coordinator.SetAcceptance(session.Config.Acceptance); err != nil {
			return err
		}
	}
	coordinator.SetRollback(session.Config.Rollback)

	goalMode := opts.goalMode
	if goalMode == "" {
		goalMode = session.Config.GoalMode
	}
	if goalMode != "" {
		gm, err := team.ParseGoalMode(goalMode)
		if err != nil {
			return fmt.Errorf("invalid goal mode: %w", err)
		}
		if err := coordinator.SetGoalMode(gm); err != nil {
			return err
		}
	}
	return nil
}

// modelsInUse collects the distinct model IDs this run may dispatch to: every
// agent's own model, the team default, and each named role model. Used to
// scope the provider context-length metadata probe
// to models actually in play instead of guessing.
func modelsInUse(session *team.TeamSession, sidecarModel, guardModel, judgeModel, planReviewerModel string, modelList []config.ModelEntry) []string {
	seen := map[string]bool{}
	var models []string
	add := func(m string) {
		if m != "" && !seen[m] {
			seen[m] = true
			models = append(models, m)
		}
	}
	add(session.Config.WorkerModel)
	add(session.Config.CoordinatorModel)
	add(session.Config.Generation.Model) // legacy compatibility target
	add(sidecarModel)
	add(guardModel)
	add(judgeModel)
	add(planReviewerModel)
	for _, def := range session.Agents {
		if def != nil {
			add(def.Generation.Model)
			for _, extra := range def.ExtraModels {
				add(extra)
			}
			if route, ok := session.ExecutionRouteConfigs[def.ExecutionRoute]; ok {
				for _, candidate := range route.Candidates {
					add(candidate)
				}
			}
		}
	}
	if route, ok := session.ExecutionRouteConfigs[session.Config.ExecutionRoute]; ok {
		for _, candidate := range route.Candidates {
			add(candidate)
		}
	}
	for _, model := range session.DecisionSidecarModels() {
		add(model)
	}
	for _, entry := range modelList {
		add(entry.ID)
	}
	return models
}

type teamLoadReadSessionsKey struct{}

func withTeamLoadReadSessions(ctx context.Context, sessions *[]*runtimestore.ReadSession) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, teamLoadReadSessionsKey{}, sessions)
}

func attachTeamLoadReadSession(ctx context.Context, rs *runtimestore.ReadSession) bool {
	if ctx == nil || rs == nil {
		return false
	}
	sessions, ok := ctx.Value(teamLoadReadSessionsKey{}).(*[]*runtimestore.ReadSession)
	if !ok || sessions == nil {
		return false
	}
	*sessions = append(*sessions, rs)
	return true
}

func beginTeamLoadReadSession(ctx context.Context, workspace string) func() {
	rs, err := runtimestore.OpenReadSession(workspace)
	if err != nil || attachTeamLoadReadSession(ctx, rs) {
		return func() {}
	}
	return func() { _ = rs.Close() }
}

// loadTeamCommon is the shared post-load setup for both named and default
// teams. It handles workspace creation, session lifecycle, model/provider
// resolution, coordinator construction, and notification setup.
// The session must already be loaded (via team.LoadTeam or team.LoadDefaultTeam)
// and have its Workspace set.
func loadTeamCommon(ctx context.Context, teamName string, session *team.TeamSession, defaultProviderURL, defaultProviderAPIKey string, pathConsent *tools.PathConsent, registry *team.TeamRegistry, forcedSkills []string, planMode bool, autoSkillsMode bool, buildMCP bool) (_ *teamContext, err error) {
	if err := ensureSessionWorkspaceScope(session); err != nil {
		return nil, err
	}
	defer beginTeamLoadReadSession(ctx, session.Workspace)()
	if err := restoreResumeLaunchSettings(ctx, session); err != nil {
		return nil, fmt.Errorf("restore saved launch settings: %w", err)
	}
	if resumeSetupSource(ctx) != nil && opts.newSession {
		return nil, fmt.Errorf("resume cannot start a replacement session")
	}
	// Apply CLI model overrides as the highest-priority model config layer.
	cliModelOverrides, err := applyCLIRuntimeOverrides(session)
	if err != nil {
		return nil, err
	}

	execProfile, err := team.ResolveExecutionProfile(opts.executionProfile, session.Config.ExecutionProfile)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve execution profile: %w", err)
	}
	if session.Config.GoalMode == "" && execProfile.DefaultGoalMode != "" {
		// NewCoordinator is constructed below, so carry the already-resolved
		// profile fallback into it. An omitted mode must not be interpreted as
		// outcome before the execution profile is known.
		session.Config.GoalMode = string(execProfile.DefaultGoalMode)
	}

	// Validate workspace isolation early BEFORE any workspace directory creation,
	// file initialization (InitLTM/InitSTM), or session lifecycle I/O so rejected
	// strict workspaces leave no side effects on disk.
	if err := team.ValidateWorkspaceIsolationPaths(session.Scope.ControlRoot, session.Scope.SubjectRoot, session.Dir, session.Config.Name, execProfile); err != nil {
		return nil, err
	}

	resolvedProviderURL := config.ResolveProviderURL(defaultProviderURL, session.Config.ProviderURL, "")
	resolvedProviderAPIKey := config.ResolveProviderAPIKey(defaultProviderAPIKey, session.Config.ProviderAPIKey)
	team.RegisterProviderSecretsGlobally(session, resolvedProviderAPIKey)

	if !opts.dryRun && !contractRecoverySetup(ctx) {
		displayTeamHeader(session, cliModelOverrides.WorkerModels)
	}

	cfg := config.LoadConfig()
	costCatalog, err := cfg.Cost.Catalog()
	if err != nil {
		return nil, fmt.Errorf("resolve cost catalog: %w", err)
	}
	session.CostCatalog = costCatalog
	operatorMedia, err := cfg.ResolveMediaPolicy()
	if err != nil {
		return nil, fmt.Errorf("resolve media policy: %w", err)
	}
	session.MediaPolicy = operatorMedia
	if err := applyConfiguredBackends(session, cfg); err != nil {
		return nil, err
	}
	session.ExecutionRouteConfigs = cfg.ExecutionRoutes
	session.GlobalDecisionRuntime, err = cfg.ResolveDecisionRuntime()
	if err != nil {
		return nil, err
	}
	session.GlobalControlDecisions = cfg.ControlDecisions.Clone()
	session.GlobalSemanticRetrieval = cfg.SemanticRetrieval.Clone()
	resolvedModelList := cfg.ResolveModelList(session.Config.ModelList)
	// Provenance must be read before resolution overwrites the team's
	// worker/coordinator fields with their resolved values.
	roleSources := resolveRoleModelSources(session.Config, teamSourceLabel(session), cfg, cliModelOverrides)
	// The read-only setup gate runs before workspace versioning binding
	// (which takes the project lock and may run workspace recovery), MCP
	// loading, legacy-draft migration, workspace initialization, lifecycle
	// archive/checkpoint, and coordinator construction.
	gate, err := runStartupStaticGate(session, registry, cfg, execProfile, planMode)
	if err != nil {
		return nil, err
	}
	roleModels, allowedPaths := gate.RoleModels, gate.AllowedPaths
	resolvedForceMCP, resolvedNoNet := gate.ForceMCP, gate.NoNet
	resolvedSidecarModel := roleModels.Sidecar
	resolvedGuardModel := roleModels.Guard
	resolvedJudgeModel := roleModels.Judge
	resolvedPlanReviewerModel := roleModels.PlanReviewer
	startsFresh := opts.newSession || (execProfile.DisableHistoricalTaskReuse && resumeSetupSource(ctx) == nil)
	if err := validateDerivedRunEntry(ctx, session, startsFresh); err != nil {
		return nil, err
	}
	resolvedMaxConcurrent := cfg.ResolveMaxConcurrent(session.Config.MaxConcurrent)
	if resolvedMaxConcurrent <= 0 {
		resolvedMaxConcurrent = 8
	}
	session.LaunchOptions = captureLaunchOptions(session, execProfile, gate, planMode, autoSkillsMode)
	if opts.dryRun || contractRecoverySetup(ctx) {
		coordinator, err := team.NewDryRunCoordinator(team.DryRunCoordinatorParams{
			Session: session, Profile: execProfile,
			DefaultProviderURL: resolvedProviderURL, DefaultProviderAPIKey: resolvedProviderAPIKey,
			ModelList: resolvedModelList, RoleModels: roleModels,
			MaxConcurrent: resolvedMaxConcurrent, NoNet: resolvedNoNet,
		})
		if err != nil {
			return nil, err
		}
		if source := resumeSetupSource(ctx); source != nil {
			if err := coordinator.AuthorizeSessionRestore(source); err != nil {
				_ = coordinator.Close()
				return nil, err
			}
		}
		return &teamContext{teamName: teamName, session: session, coordinator: coordinator, roleSources: roleSources}, nil
	}
	if err := bindRunWorkspaceVersioning(ctx, session, cfg); err != nil {
		return nil, err
	}
	if err := activateResumeSession(ctx, session); err != nil {
		return nil, err
	}
	// Read the durable checkpoint before any lifecycle mutation. A resumed
	// occurrence owns its frozen canonical target, so a changed CLI/config
	// worker target must never bypass executable/kind preflight for that work.
	if err := preflightHistoricalExecutionTargets(session, cfg, startsFresh); err != nil {
		return nil, err
	}
	migrateLegacyDrafts(teamSkillDirs(session, registry))

	var mcpManager *mcp.MCPToolManager
	if buildMCP {
		mcpManager = buildTeamMCPManager(ctx, session, cfg)
	}
	// This function owns the manager until the returned teamContext does. A
	// failure path has already closed any coordinator it built, so the
	// manager is closed after its last user stopped.
	defer func() {
		if err != nil {
			err = errors.Join(err, closeTeamMCPManager(mcpManager))
		}
	}()
	reportMemoryLearning(session)

	models := modelsInUse(session, resolvedSidecarModel, resolvedGuardModel, resolvedJudgeModel, resolvedPlanReviewerModel, resolvedModelList)

	initializeTeamWorkspaceFiles(session)
	// Resolve this once so lifecycle reset, historical extraction, pruning, and
	// coordinator visibility all agree on what "fresh" means.
	// A profile that forbids historical task reuse must start from an empty
	// checkpoint and a new event-store root as well. Otherwise the event-store
	// projection checker compares this run against an unrelated prior run.
	sessionData, oldSessionEntries, err := prepareSessionLifecycle(session, startsFresh)
	if err != nil {
		return nil, err
	}
	// Archive first, then extract from the archived history, and only then
	// prune old archives. This preserves the just-archived source for LTM.
	if startsFresh {
		team.ExtractLTMFromHistory(session.Workspace, session.Config.Name)
		team.PruneSessionHistory(session.Workspace, team.MaxSessionHistoryFiles)
	}

	hookRegistry := registerHooks(cfg)
	if hookRegistry != nil {
		hookRegistry.SetFailureMode(hooks.PolicyFailureMode(execProfile.HookFailureMode))
	}

	resolvedRestrictedPath := resolveRestrictedPath(session, cfg)
	// Each team receives its own consent store. The store persists explicit
	// "always" decisions in the team directory and prevents one team's policy
	// from granting access to another team in a multi-team prompt.
	teamPathConsent := pathConsent
	if pathConsent != nil {
		teamPathConsent, err = tools.NewTeamPathConsent(session.Dir)
		if err != nil {
			return nil, fmt.Errorf("failed to load path consent policy: %w", err)
		}
	}

	modelRouteInputs, err := runInputModelRouteAssignments(teamName, session)
	if err != nil {
		return nil, err
	}
	coordinator, err := team.NewCoordinator(session, resolvedProviderURL, resolvedProviderAPIKey, mcpManager, resolvedModelList, roleModels, resolvedMaxConcurrent, opts.verbose, opts.think, opts.direnv, allowedPaths, teamPathConsent, hookRegistry, opts.rbashMode, resolvedRestrictedPath, resolvedNoNet, resolvedForceMCP, forcedSkills, planMode, autoSkillsMode, team.WithDeferredSemanticRetrieval(), team.WithRunInputModelAssignments(modelRouteInputs))
	if err != nil {
		return nil, fmt.Errorf("failed to create coordinator: %w", err)
	}
	coordinator.SetRunInputInvocationDir(runtimeStartDir())
	coordinator.SetHistoricalTaskReader(canonicalHistoricalTaskReader{})
	if err := startTeamCoordinator(ctx, coordinator, session, cfg, execProfile, startsFresh, sessionData, models); err != nil {
		return nil, errors.Join(err, coordinator.Close())
	}
	archiveToMemory(ctx, coordinator, oldSessionEntries)
	displayResolvedConfig(session, resolvedModelList, roleSources, resolvedMaxConcurrent, execProfile)
	notifierInst := buildNotifier(cfg, session)

	return &teamContext{
		teamName:    teamName,
		session:     session,
		coordinator: coordinator,
		sessionData: sessionData,
		notifier:    notifierInst,
		roleSources: roleSources,
		mcpManager:  mcpManager,
	}, nil
}

func initializeTeamWorkspaceFiles(session *team.TeamSession) {
	if err := team.EnsureWorkspaceDirs(session.Workspace); err != nil {
		stderrLog("%s Failed to ensure workspace dirs: %v\n", errStyle.Render("⚠"), err)
	}
	if err := team.InitLTM(session.Workspace, session.Config.Name); err != nil {
		stderrLog("%s Failed to init ltm.md: %v\n", errStyle.Render("⚠"), err)
	}
	if err := team.InitSTM(session.Workspace); err != nil {
		stderrLog("%s Failed to init stm.md: %v\n", errStyle.Render("⚠"), err)
	}
}

// applyCLIRuntimeOverrides applies every CLI (and profile-supplied) runtime
// overlay to a freshly loaded session. It runs before execution-profile
// resolution, target preflight, the --dry-run short-circuit, and any workspace
// side effect, so an invalid override fails before anything is touched.
func applyCLIRuntimeOverrides(session *team.TeamSession) (ModelCLIOverrides, error) {
	cliModelOverrides, err := currentModelOverrides()
	if err != nil {
		return ModelCLIOverrides{}, err
	}
	if opts.requestAcceptanceSet || opts.requestAcceptance {
		session.Config.RequestAcceptance = opts.requestAcceptance
	}
	applyCLIModelOverrides(&session.Config, cliModelOverrides)
	applyCLITimeoutOverrides(session, currentTimeoutOverrides())
	applyCLIVerifyTimeoutOverrides(session, currentVerifyTimeoutOverrides())
	applyCLITuningOverrides(session, currentTuningOverrides())
	if err := applyCLICompactionOverrides(session); err != nil {
		return ModelCLIOverrides{}, err
	}
	if opts.goalMode != "" {
		session.Config.GoalMode = opts.goalMode
	}
	if err := applyCLIGenerationOverridesToAgents(session, cliModelOverrides); err != nil {
		return ModelCLIOverrides{}, err
	}
	return cliModelOverrides, nil
}

func ensureSessionWorkspaceScope(session *team.TeamSession) error {
	if session.Scope.ControlRoot != "" {
		return nil
	}
	if err := session.SetCompatibilityWorkspaceScope(currentWorkingDir()); err != nil {
		return fmt.Errorf("bind compatibility workspace scope: %w", err)
	}
	return nil
}

func preflightHistoricalExecutionTargets(session *team.TeamSession, cfg *config.Config, startsFresh bool) error {
	if startsFresh {
		return nil
	}
	// Read the checked active event lineage once so both checkpoint and
	// event-first legacy occurrences can use the same historical evidence
	// before any lifecycle mutation. This read is strictly read-only; the
	// migration event is still appended only at dispatch.
	eventTasks, eventEvidence, err := team.ReadCheckedActiveExecutionTaskEvidence(session.Workspace)
	if err != nil {
		return fmt.Errorf("restored event lineage preflight failed: %w", err)
	}
	if restored := team.LoadSession(session.Workspace); restored != nil {
		if err := preflightRestoredExecutionTargetsWithEvidence(session, cfg, restored.Tasks, eventEvidence, eventTasks, nil); err != nil {
			return err
		}
	}
	// Event-first transitions are durable before the checkpoint write. The
	// checked replay above is performed before workspace/session initialization
	// so a crash-window task cannot bypass target preflight.
	return preflightRestoredExecutionTargetsWithEvidence(session, cfg, eventTasks, eventEvidence, nil, nil)
}

func applyCLICompactionOverrides(session *team.TeamSession) error {
	if session == nil {
		return fmt.Errorf("cannot apply compaction policy without a team session")
	}
	policy := session.Config.Compaction
	if policy.Validate() != nil {
		policy = agent.DefaultCompactionPolicy()
	}
	if opts.compactionMaxHistoryMessages > 0 {
		policy.MaxHistoryMessages = opts.compactionMaxHistoryMessages
	}
	if opts.compactionRetainHistoryMessages > 0 {
		policy.RetainHistoryMessages = opts.compactionRetainHistoryMessages
	}
	if opts.compactionVerifiedHistoryTargetTokens > 0 {
		policy.VerifiedHistoryTargetTokens = opts.compactionVerifiedHistoryTargetTokens
	}
	if opts.compactionToolOutputMaxBytes > 0 {
		policy.ToolOutputMaxBytes = opts.compactionToolOutputMaxBytes
	}
	if opts.compactionToolOutputMaxRunes > 0 {
		policy.ToolOutputMaxRunes = opts.compactionToolOutputMaxRunes
	}
	if opts.compactionToolOutputMaxTokens > 0 {
		policy.ToolOutputMaxTokens = opts.compactionToolOutputMaxTokens
	}
	if opts.compactionDiagnosticMaxLines > 0 {
		policy.DiagnosticMaxLines = opts.compactionDiagnosticMaxLines
	}
	if opts.compactionDiagnosticMaxTokens > 0 {
		policy.DiagnosticMaxTokens = opts.compactionDiagnosticMaxTokens
	}
	if err := policy.Validate(); err != nil {
		return fmt.Errorf("invalid compaction policy: %w", err)
	}
	session.Config.Compaction = policy
	return nil
}

func loadTeamByName(ctx context.Context, teamName string, registry *team.TeamRegistry, defaultProviderURL, defaultProviderAPIKey string, pathConsent *tools.PathConsent, vars map[string]string, forcedSkills []string, planMode bool, autoSkillsMode bool) (*teamContext, error) {
	return loadTeamByNameWithWorkspaceBinding(ctx, teamName, nil, registry, defaultProviderURL, defaultProviderAPIKey, pathConsent, vars, forcedSkills, planMode, autoSkillsMode)
}

// loadTeamByNameWithWorkspaceBinding is the recovery-command seam: unlike
// ordinary prompt execution, resume/recovery pass a resolution whose exact
// workspace identity and lock were acquired before any session I/O.
func loadTeamByNameWithWorkspaceBinding(ctx context.Context, teamName string, binding *commandWorkspaceBinding, registry *team.TeamRegistry, defaultProviderURL, defaultProviderAPIKey string, pathConsent *tools.PathConsent, vars map[string]string, forcedSkills []string, planMode bool, autoSkillsMode bool) (*teamContext, error) {
	teamDir, err := registry.Resolve(teamName)
	if err != nil {
		return nil, err
	}

	session, err := team.LoadTeam(teamDir, vars, forcedSkills, team.DefaultProviderRegistry)
	if err != nil {
		return nil, err
	}

	if binding == nil {
		if err := resolveTeamWorkspacePath(teamName, session); err != nil {
			return nil, err
		}
	} else {
		if err = applyWorkspaceResolution(session, binding.Resolution, binding.Lease); err != nil {
			return nil, fmt.Errorf("bind recovery workspace scope: %w", err)
		}
		binding.Lease = nil
	}

	loaded, err := loadTeamCommon(ctx, teamName, session, defaultProviderURL, defaultProviderAPIKey, pathConsent, registry, forcedSkills, planMode, autoSkillsMode, true)
	if err != nil {
		return nil, errors.Join(err, closeSessionWorkspaceLease(session))
	}
	return loaded, nil
}

// loadDefaultTeam builds an in-memory default team (coordinator + Helper)
// without consulting the .agent-teams/ registry.
func loadDefaultTeam(ctx context.Context, defaultProviderURL, defaultProviderAPIKey string, pathConsent *tools.PathConsent, vars map[string]string, forcedSkills []string, planMode bool, autoSkillsMode bool) (*teamContext, error) {
	teamName := "default"

	dummySession := &team.TeamSession{}
	if err := resolveTeamWorkspacePath(teamName, dummySession); err != nil {
		return nil, err
	}
	teamWorkspace := dummySession.Workspace

	session, err := team.LoadDefaultTeam(teamWorkspace, forcedSkills, opts.helperTools)
	if err != nil {
		_ = closeSessionWorkspaceLease(dummySession)
		return nil, err
	}
	if dummySession.Scope.Managed && dummySession.Scope.ProjectID == "" {
		err = session.SetWorkspacePreviewScope(dummySession.Scope)
	} else {
		err = session.SetWorkspaceScope(dummySession.Scope)
	}
	if err != nil {
		_ = closeSessionWorkspaceLease(dummySession)
		return nil, err
	}
	session.WorkspaceLease = dummySession.WorkspaceLease
	dummySession.WorkspaceLease = nil

	loaded, err := loadTeamCommon(ctx, teamName, session, defaultProviderURL, defaultProviderAPIKey, pathConsent, nil, forcedSkills, planMode, autoSkillsMode, false)
	if err != nil {
		return nil, errors.Join(err, closeSessionWorkspaceLease(session))
	}
	return loaded, nil
}

func buildAllowedPaths(session *team.TeamSession, registry *team.TeamRegistry, cfg *config.Config) []string {
	seen := make(map[string]bool)
	var paths []string

	if projectDir := sessionSubjectRoot(session); projectDir != "" && !seen[projectDir] {
		seen[projectDir] = true
		paths = append(paths, projectDir)
	}

	if session.Dir != "" && !seen[session.Dir] {
		seen[session.Dir] = true
		paths = append(paths, session.Dir)
	}

	if session.Workspace != "" && !seen[session.Workspace] {
		seen[session.Workspace] = true
		paths = append(paths, session.Workspace)
	}

	if registry != nil {
		for _, searchPath := range registry.SearchPaths() {
			if !seen[searchPath] {
				seen[searchPath] = true
				paths = append(paths, searchPath)
			}
		}

		for _, teamDir := range registry.TeamDirs() {
			if !seen[teamDir] {
				seen[teamDir] = true
				paths = append(paths, teamDir)
			}
		}
	}

	for _, dir := range teamSkillDirs(session, registry) {
		abs, err := filepath.Abs(dir)
		if err == nil && !seen[abs] {
			seen[abs] = true
			paths = append(paths, abs)
		}
	}

	for _, p := range normalizeAllowedPaths(cfg.AllowedPaths) {
		if !seen[p] {
			seen[p] = true
			paths = append(paths, p)
		}
	}

	for _, p := range normalizeAllowedPaths(session.Config.AllowedPaths) {
		if !seen[p] {
			seen[p] = true
			paths = append(paths, p)
		}
	}

	for _, p := range normalizeAllowedPaths(opts.allowPaths) {
		if !seen[p] {
			seen[p] = true
			paths = append(paths, p)
		}
	}

	return paths
}

func teamSkillDirs(session *team.TeamSession, registry *team.TeamRegistry) []string {
	skillDirs := []string{
		filepath.Join(session.Dir, "skills"),
		filepath.Join(sessionSubjectRoot(session), ".agents", "skills"),
		filepath.Join(os.Getenv("HOME"), ".agents", "skills"),
	}
	if registry != nil {
		for _, teamDir := range registry.TeamDirs() {
			skillDirs = append(skillDirs, filepath.Join(teamDir, "skills"))
		}
	}
	return skillDirs
}

func sessionSubjectRoot(session *team.TeamSession) string {
	if session != nil && session.Scope.SubjectRoot != "" {
		return session.Scope.SubjectRoot
	}
	return currentWorkingDir()
}

func normalizeAllowedPaths(paths []string) []string {
	var result []string
	seen := make(map[string]bool)
	for _, p := range paths {
		expanded := os.ExpandEnv(strings.TrimSpace(p))
		if expanded == "" {
			continue
		}
		if strings.HasPrefix(expanded, "~") {
			if home, err := os.UserHomeDir(); err == nil {
				expanded = filepath.Join(home, expanded[1:])
			}
		}
		abs, err := filepath.Abs(expanded)
		if err != nil {
			continue
		}
		abs = filepath.Clean(abs)
		if seen[abs] {
			continue
		}
		seen[abs] = true
		result = append(result, abs)
	}
	return result
}

func currentWorkingDir() string {
	cwd, err := os.Getwd()
	if err != nil || cwd == "" {
		return ""
	}
	if eval, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = eval
	}
	return filepath.Clean(cwd)
}

// migrateLegacyDrafts moves any skills/draft-* to skills/drafts/draft-*
// to support the new draft directory layout. Idempotent.
func migrateLegacyDrafts(skillDirs []string) {
	for _, dir := range skillDirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "draft-") {
				continue
			}
			src := filepath.Join(dir, entry.Name())
			dst := filepath.Join(dir, "drafts", entry.Name())
			// Skip if dst already exists
			if _, err := os.Stat(dst); err == nil {
				continue
			}
			if err := os.MkdirAll(filepath.Join(dir, "drafts"), 0o755); err != nil {
				log.Printf("[WARN] failed to create drafts/ in %s: %v", dir, err)
				continue
			}
			if err := os.Rename(src, dst); err != nil {
				log.Printf("[WARN] failed to migrate %s -> %s: %v", src, dst, err)
				continue
			}
			log.Printf("[INFO] migrated legacy draft: %s -> %s", src, dst)
		}
	}
}

func newPathConsent() *tools.PathConsent {
	return tools.NewPathConsent()
}

// promptForMissingTemplateVars detects required template variables
// (e.g. {{PROJECT_NAME}}) in the team's config files and prompts the
// user to fill them in when --unattended is not set. The updated vars
// map is returned (or unchanged if there are no missing vars).
func promptForMissingTemplateVars(ctx context.Context, segName string, registry *team.TeamRegistry, pr *readline.PromptReader, vars map[string]string) (map[string]string, error) {
	if opts.unattended {
		return vars, nil
	}
	teamDir, err := registry.Resolve(segName)
	if err != nil {
		return vars, nil // unknown team — loadTeamByName will surface the error
	}
	missingVars, err := team.FindMissingVars(teamDir, vars)
	if err != nil || len(missingVars) == 0 {
		return vars, nil
	}
	if opts.dryRun && opts.eventFormat == "jsonl" {
		return vars, fmt.Errorf("team %q requires template variables %s; provide them with --var or --var-file", segName, strings.Join(missingVars, ", "))
	}
	fmt.Fprintf(os.Stderr, "\n%s Some template variables are required for team %s:\n", boldStyle.Render("📋"), teamStyle.Render(segName))
	for _, mv := range missingVars {
		var val string
		if pr != nil {
			promptStr := fmt.Sprintf("  Enter value for %s: ", teamStyle.Render(mv))
			val, err = pr.ReadLine(boldStyle.Render(promptStr))
		} else {
			prompt := promptui.Prompt{
				Label: fmt.Sprintf("Enter value for %s", mv),
			}
			val, err = prompt.Run()
		}
		if err != nil {
			return vars, fmt.Errorf("failed to read variable input: %w", err)
		}
		if vars == nil {
			vars = make(map[string]string)
		}
		vars[mv] = val
	}
	return vars, nil
}

func agentNamesFromSession(session *team.TeamSession) []*agent.AgentDef {
	seen := make(map[string]bool)
	var agents []*agent.AgentDef
	for _, def := range session.Agents {
		if def.Role == "orchestrator" || def.Role == "coordinator" {
			continue
		}
		if seen[def.Name] {
			continue
		}
		seen[def.Name] = true
		agents = append(agents, def)
	}
	return agents
}

func sortedAgents(agents map[string]*agent.AgentDef) []*agent.AgentDef {
	seen := make(map[string]bool)
	var result []*agent.AgentDef
	for _, def := range agents {
		if seen[def.Name] {
			continue
		}
		seen[def.Name] = true
		result = append(result, def)
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].Name < result[j].Name
	})
	return result
}
