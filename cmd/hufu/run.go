package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/manifoldco/promptui"
	"github.com/spf13/cobra"

	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/config"
	"github.com/kjelly/hufu/internal/readline"
	"github.com/kjelly/hufu/internal/team"
	"github.com/kjelly/hufu/internal/tools"
	tuipkg "github.com/kjelly/hufu/internal/tui"
	workspacepkg "github.com/kjelly/hufu/internal/workspace"
)

func runTeam(cmd *cobra.Command, args []string) (runErr error) {
	var loadedTeams map[string]*teamContext
	finishIdentity := beginCLIInvocation(os.Stderr, func() map[string]*teamContext { return loadedTeams })
	defer finishIdentity()
	if opts.intent == "decision" && opts.eventFormat == "jsonl" {
		decisionJSONLSequence.Store(0)
	}
	// Push current quiet/JSON/TUI state into internal/log so internal/* packages
	// that log through it stay in sync with the CLI.
	syncLogState()

	// Apply a named profile first so its values feed the checks below; explicit
	// CLI flags still win (applyProfile respects flag.Changed).
	if !opts.canonicalRun {
		if err := applyProfile(cmd); err != nil {
			return err
		}
	}
	opts.requestAcceptanceSet = cmd.Flags().Changed("request-acceptance")
	if opts.eventFormat == "jsonl" {
		cmd.Root().SilenceErrors = true
		defer func() { emitJSONLCommandError(cmd.ErrOrStderr(), opts.invocationID, runErr) }()
	}
	if err := validateAndCaptureRunScope(); err != nil {
		return err
	}
	// Profiles and validation may change output suppression after the initial
	// command-boundary sync (for example event-format or JSON output).
	syncLogState()
	// Keep the user spelling before --temp synthesizes an internal workspace.
	// Warnings may show an explicit argument verbatim but must never expose the
	// default or resolved absolute path.
	compatibilityWarnings := newExecutionCompatibilityWarningState(opts.workspace)
	configureRunPresentation()
	activeCoord := new(atomic.Pointer[team.Coordinator])
	stopIdentityHeartbeat := startInvocationIdentityHeartbeat(os.Stderr, opts.invocationID, invocationIdentityHeartbeatInterval, func() bool {
		return activeCoord.Load().ProviderQuotaWaiting()
	})
	defer stopIdentityHeartbeat()

	pr := newRunPromptReader()
	globalPromptReader.Store(pr)
	if opts.tempWorkspace {
		tmpDir, err := os.MkdirTemp("", "hufu-*")
		if err != nil {
			return fmt.Errorf("failed to create temp directory: %w", err)
		}
		defer func() { _ = os.RemoveAll(tmpDir) }()
		opts.workspace = filepath.Join(tmpDir, "workspace")
		stderrLog("%s Temp workspace: %s\n", stepStyle.Render("⟳"), opts.workspace)
	}

	vars, err := team.ResolveVars(opts.varFiles, opts.varFlags, opts.profilePathNames["var-file"])
	if err != nil {
		return fmt.Errorf("failed to resolve template variables: %w", err)
	}
	cfgVars := config.LoadConfig().GetVars()
	if len(cfgVars) > 0 || len(vars) > 0 {
		merged := team.MergeVars(cfgVars, vars)
		vars = merged
	}

	// Capture the first positional argument as the initial prompt.
	prompt := ""
	if len(args) > 0 {
		prompt = args[0]
	}

	if opts.archiveMemory && prompt == "" && opts.templateName == "" {
		registry := team.NewTeamRegistry(resolveSearchPaths())
		if err := registry.Discover(); err != nil {
			return fmt.Errorf("failed to discover teams: %w", err)
		}
		return runArchiveMemory(context.Background(), registry, vars)
	}

	prompt, resumeInfo, err := resolveRunPrompt(prompt, pr, vars)
	if err != nil {
		return err
	}
	originalPrompt := prompt

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	injector := newPromptInjector(pr)
	defer setupPromptSignals(injector)()

	// loadedTeams is assigned below; the SIGINT handler reads it via
	// the pointer to print session paths during the watchdog step.
	// Declared as a top-level var so the closure captures the
	// pointer, not the value.
	defer func() {
		runErr = errors.Join(runErr, closeTeamContexts(loadedTeams))
	}()
	defer setupInterruptHandler(injector, activeCoord, &loadedTeams, cancel)()

	searchPaths := resolveSearchPaths()
	registry := team.NewTeamRegistry(searchPaths)
	if !opts.defaultTeam {
		if err := registry.Discover(); err != nil {
			return fmt.Errorf("failed to discover teams: %w", err)
		}

		if registry.TeamCount() == 0 {
			return offerFirstTimeWizard(searchPaths)
		}

		stderrLog("%s Available teams: %s\n", boldStyle.Render("Teams:"), strings.Join(registry.ListTeams(), ", "))
	}

	if opts.archiveMemory && prompt == "" && !opts.newSession {
		return runArchiveMemory(context.Background(), registry, vars)
	}

	if opts.fixQuestion != "" {
		fixPC := newPathConsent()
		return runFixMode(ctx, prompt, opts.fixQuestion, registry, opts.providerURL, opts.providerAPIKey, fixPC, vars, opts.forcedSkills, opts.planMode, opts.autoSkills)
	}

	initialTeam := strings.ToLower(opts.agentTeamName)
	if opts.defaultTeam {
		initialTeam = "default"
	}

	routeDecision, err := maybeAutoSelectTeam(ctx, prompt, initialTeam, registry)
	if err != nil {
		return err
	}
	initialTeam = routeDecision.Team

	ctx, initialSegments, err := prepareRunSegments(ctx, prompt, initialTeam, registry, pr)
	if err != nil {
		return err
	}

	pathConsent := newPathConsent()

	loadedTeams, vars, err = loadTeamsForSegments(ctx, initialSegments, registry, pathConsent, pr, vars, compatibilityWarnings)
	if err != nil {
		return err
	}
	bindInvocationIdentity(loadedTeams, opts.invocationID)
	if opts.intent == "decision" {
		if err := resolveLoadedPrimaryDecisionProfile(loadedTeams, resumeInfo != nil); err != nil {
			return err
		}
	}
	if err := configureRunInputAssignments(loadedTeams); err != nil {
		return err
	}

	segments, err := expandSegmentsWithAgents(initialSegments, loadedTeams, registry)
	if err != nil {
		return err
	}
	ctx, err = bindRunSegmentInputs(ctx, segments)
	if err != nil {
		return err
	}

	if opts.dryRun {
		return executeDryRun(ctx, dryRunOutputWriter(cmd), segments, prompt, loadedTeams)
	}
	if opts.intent == "decision" {
		if err := configureDecisionIntent(loadedTeams, prompt, resumeInfo); err != nil {
			return err
		}
		if resumeInfo != nil && resumeInfo.ExistingBinding != nil {
			return renderResumedDecision(ctx, loadedTeams)
		}
	}

	return executeAndReport(ctx, cancel, prompt, originalPrompt, segments, registry, loadedTeams, injector, activeCoord, pathConsent, vars, routeDecision)
}

func configureRunPresentation() {
	configureOutputRendering()
	if opts.canonicalRun {
		configureLLMTimeouts()
	}
}

func prepareRunSegments(ctx context.Context, prompt, initialTeam string, registry *team.TeamRegistry, pr *readline.PromptReader) (context.Context, []team.PromptSegment, error) {
	segments, err := resolveInitialSegments(prompt, initialTeam, registry, pr)
	if err != nil {
		return nil, nil, err
	}
	if opts.canonicalRun {
		if err := validateCanonicalRunSegments(segments, initialTeam, opts.workspaceMode, opts.intent); err != nil {
			return nil, nil, err
		}
	}
	ctx = derivedRunContext(ctx, segments, registry)
	ctx, err = historicalRunContext(ctx, segments, registry)
	return ctx, segments, err
}

func validateAndCaptureRunScope() error {
	if err := validateNativeImageRunFlags(opts); err != nil {
		return err
	}
	if len(opts.imagePaths) > 0 {
		opts.routeMode = "team"
	}
	if err := validateRunFlags(); err != nil {
		return err
	}
	return captureRuntimeRoots()
}

func captureRuntimeRoots() error {
	startDir, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("read current directory: %w", err)
	}
	subjectRoot, err := workspacepkg.DiscoverSubjectRoot(startDir)
	if err != nil {
		return err
	}
	opts.startDir = canonicalRuntimePath(startDir)
	opts.subjectRoot = subjectRoot
	return nil
}

func resolveRunPrompt(prompt string, pr *readline.PromptReader, vars map[string]string) (string, *team.DecisionResumeInfo, error) {
	if opts.resumeDecision == "" {
		// resolveInitialPrompt handles stdin/template/file/project/interactive
		// sources and returns a fully-resolved prompt.
		resolved, err := resolveInitialPrompt(prompt, pr, vars)
		return resolved, nil, err
	}
	if opts.workspaceMode != "exact" || strings.TrimSpace(opts.workspace) == "" {
		return "", nil, fmt.Errorf("--resume-decision requires an exact --workspace")
	}
	resolved, err := team.InspectDecisionResume(context.Background(), opts.workspace, opts.resumeDecision)
	if err != nil {
		return "", nil, err
	}
	if opts.agentTeamName != "" && !strings.EqualFold(opts.agentTeamName, resolved.TeamName) {
		return "", nil, fmt.Errorf("--team %q does not own logical decision %s", opts.agentTeamName, opts.resumeDecision)
	}
	opts.agentTeamName = strings.ToLower(resolved.TeamName)
	opts.primaryDecisionProfile = resolved.ProfileRef
	return resolved.Question, &resolved, nil
}

func resolveLoadedPrimaryDecisionProfile(loadedTeams map[string]*teamContext, resumed bool) error {
	if len(loadedTeams) != 1 {
		return fmt.Errorf("a decision run requires exactly one loaded owner team")
	}
	for _, tc := range loadedTeams {
		if tc == nil || tc.session == nil {
			return fmt.Errorf("decision owner team is unavailable")
		}
		requested := strings.TrimSpace(opts.primaryDecisionProfile)
		if resumed {
			opts.primaryDecisionProfileRequested = requested
			opts.primaryDecisionProfileOrigin = agent.DecisionProfileOriginBuiltin
			return nil
		}
		if requested == "" {
			requested = strings.TrimSpace(tc.session.Config.Decision.PrimaryProfile)
		}
		if requested == "" {
			requested = agent.DecisionProfileBuiltinStandardV2
		}
		resolved, origin, err := agent.ResolvePrimaryDecisionProfileRef(tc.session.Config.Decision, requested)
		if err != nil {
			return fmt.Errorf("resolve primary decision profile %q: %w", requested, err)
		}
		opts.primaryDecisionProfileRequested = requested
		opts.primaryDecisionProfile = resolved
		opts.primaryDecisionProfileOrigin = origin
		return nil
	}
	return fmt.Errorf("decision owner team is unavailable")
}

func configureDecisionIntent(loadedTeams map[string]*teamContext, question string, resumeInfo *team.DecisionResumeInfo) error {
	if len(loadedTeams) != 1 {
		return fmt.Errorf("a decision run requires exactly one loaded owner team")
	}
	for _, tc := range loadedTeams {
		if tc == nil || tc.coordinator == nil {
			return fmt.Errorf("decision owner team is unavailable")
		}
		logicalRunID := strings.TrimSpace(opts.resumeDecision)
		if logicalRunID == "" {
			var err error
			logicalRunID, err = team.NewLogicalRunID()
			if err != nil {
				return err
			}
		}
		preparer, err := team.NewPrimaryDecisionPreparer(tc.coordinator, question, opts.primaryDecisionProfile)
		if err != nil {
			return err
		}
		config := team.DecisionTerminalConfig{LogicalRunID: logicalRunID, BranchID: tc.coordinator.ActiveBranchID(), Generation: 1, Preparer: preparer}
		if resumeInfo != nil {
			config.BranchID = resumeInfo.BranchID
			config.Generation = resumeInfo.Generation
			config.ExistingBinding = resumeInfo.ExistingBinding
			config.ExistingBindingEventID = resumeInfo.ExistingBindingEvent
		}
		return tc.coordinator.ConfigureDecisionTerminal(config)
	}
	return fmt.Errorf("decision owner team is unavailable")
}

func validateCanonicalRunSegments(segments []team.PromptSegment, explicitTeam, workspaceMode, intent string) error {
	explicitTeam = strings.ToLower(strings.TrimSpace(explicitTeam))
	teams := make(map[string]struct{})
	for _, segment := range segments {
		if segment.Type != team.SegmentSwitchTeam {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(segment.Name))
		if name == "" {
			continue
		}
		teams[name] = struct{}{}
		if explicitTeam != "" && name != explicitTeam {
			return fmt.Errorf("canonical run selected team %q but prompt switches to %q; remove the switch or omit --team", explicitTeam, name)
		}
	}
	if workspaceMode == "exact" && len(teams) > 1 {
		return fmt.Errorf("an exact --workspace cannot be shared by multiple teams; use --workspace-root or run each team separately")
	}
	if intent == "decision" && len(teams) > 1 {
		return fmt.Errorf("a decision run must have exactly one owner team; run each team decision separately")
	}
	return nil
}

func makeStepConfirmFn() func(context.Context, []team.TaskDef) (bool, error) {
	return func(ctx context.Context, tasks []team.TaskDef) (bool, error) {
		tools.StdinMu.Lock()
		defer tools.StdinMu.Unlock()

		tools.SetAskUserActive(true)
		defer tools.SetAskUserActive(false)

		fmt.Fprintf(os.Stderr, "\n%s %d worker task(s) ready to execute:\n",
			boldStyle.Render("─── STEPS ───"), len(tasks))
		for i, t := range tasks {
			fmt.Fprintf(os.Stderr, "  %s %s: %s\n",
				dimStyle.Render(fmt.Sprintf("%d.", i+1)),
				agentStyle.Render(strings.ToLower(t.Agent)),
				t.Goal)
			if t.CatalogAction != nil {
				fmt.Fprintf(os.Stderr, "     %s\n", dimStyle.Render(catalogStepLabel(t.CatalogAction)))
			}
		}
		fmt.Fprintf(os.Stderr, "\n")

		pr := globalPromptReader.Load()
		var answer string
		if pr != nil {
			line, err := pr.ReadLine(boldStyle.Render("Execute? [Y/n]: "))
			if err != nil {
				if errors.Is(err, io.EOF) {
					return false, nil
				}
				return false, err
			}
			answer = strings.TrimSpace(line)
		} else {
			prompt := promptui.Prompt{
				Label: "Execute? [Y/n]",
			}
			var err error
			answer, err = prompt.Run()
			if err != nil {
				if err == promptui.ErrInterrupt || err == io.EOF {
					return false, nil
				}
				return false, err
			}
		}

		answer = strings.ToLower(strings.TrimSpace(answer))
		return answer == "" || answer == "y" || answer == "yes", nil
	}
}

func runWithInjection(ctx context.Context, tc *teamContext, initialResult string, injector *promptInjector) (string, error) {
	result := initialResult
	turn := 0
	for {
		var prompt string
		var ok bool
		var wrapUp bool

		if opts.isChatTUI {
			select {
			case <-ctx.Done():
				return result, nil
			case <-injector.wrapUpCh:
				wrapUp = true
			case prompt, ok = <-injector.ch:
				if !ok {
					return result, nil
				}
			}
		} else {
			select {
			case <-injector.wrapUpCh:
				wrapUp = true
			case prompt, ok = <-injector.ch:
				if !ok {
					return result, nil
				}
			default:
				return result, nil
			}
		}

		if wrapUp {
			stderrLog("\n%s Wrapping up — coordinator will summarize and finish.\n\n", boldStyle.Render("⏹"))
			contResult, err := tc.coordinator.ContinueWithPrompt(ctx, "")
			contResult, err = presentExploratoryDelivery(tc, contResult, err)
			if err != nil {
				if ctx.Err() == context.Canceled {
					return result, nil
				}
				return result, err
			}
			result += "\n\n---\n\n" + contResult
			return result, nil
		}

		if command, _ := splitChatCommand(prompt); command == "/image" {
			stderrLog("Image controls require chat --ui plain or chat --ui chat; this dashboard did not submit an image turn.\n")
			continue
		}
		stderrLog("\n%s Injecting additional prompt...\n\n", boldStyle.Render("↩"))

		var contResult string
		var err error
		if opts.isChatTUI && turn == 0 {
			contResult, err = tc.coordinator.Run(ctx, prompt)
		} else {
			contResult, err = tc.coordinator.ContinueWithPrompt(ctx, prompt)
		}
		contResult, err = presentExploratoryDelivery(tc, contResult, err)
		if err != nil {
			return result, err
		}
		result += "\n\n---\n\n" + contResult
		turn++
	}
}

// maybeAutoSelectTeam implements execution route selection and --auto-team.
// It uses ExecutionRouter (explicit syntax plus a structured sidecar resolver)
// to pick the route (fast vs team) and appropriate team, and returns the full
// RouteDecision so the caller can thread the chosen route into execution. A
// decision runtime that cannot be resolved fails route or team selection
// before any selection model is constructed instead of falling back to manual
// choice, since every team run would reject the same configuration.
func maybeAutoSelectTeam(ctx context.Context, prompt, initialTeam string, registry *team.TeamRegistry) (RouteDecision, error) {
	router := NewExecutionRouter(registry, nil)
	router.sidecarBuilder = selectionSidecarBuilder
	decision, err := router.Route(ctx, prompt, initialTeam)
	if err != nil {
		return RouteDecision{}, selectionError(err)
	}

	if decision.Team != "" && (opts.autoTeam || opts.routeMode != "auto" || opts.defaultTeam || initialTeam != "") {
		if opts.verbose || opts.autoTeam || opts.routeMode != "auto" {
			reasonsStr := strings.Join(decision.Reasons, "; ")
			stderrLog("%s Route decision: %s (team: %s, confidence: %.2f) [%s]\n",
				boldStyle.Render("→"), teamStyle.Render(string(decision.Route)), teamStyle.Render(decision.Team), decision.Confidence, reasonsStr)
		}
		return RouteDecision{Route: decision.Route, Team: strings.ToLower(decision.Team), Confidence: decision.Confidence, Reasons: decision.Reasons}, nil
	}

	if !autoTeamSelectionNeeded(prompt, initialTeam, registry) {
		return RouteDecision{Route: decision.Route, Team: initialTeam, Confidence: decision.Confidence, Reasons: decision.Reasons}, nil
	}

	if decision.Team != "" {
		stderrLog("%s Auto-selected route %s (team: %s) [%s]\n",
			boldStyle.Render("→"), teamStyle.Render(string(decision.Route)), teamStyle.Render(decision.Team), strings.Join(decision.Reasons, "; "))
		return RouteDecision{Route: decision.Route, Team: strings.ToLower(decision.Team), Confidence: decision.Confidence, Reasons: decision.Reasons}, nil
	}

	picked, method, err := autoSelectTeam(ctx, prompt, registry)
	if err != nil {
		return RouteDecision{}, selectionError(err)
	}
	if picked == "" {
		stderrLog("%s --auto-team could not confidently pick a team; falling back to selection.\n", dimStyle.Render("·"))
		return RouteDecision{Route: RouteTeam, Team: initialTeam, Confidence: 0, Reasons: []string{"auto-team fallback to manual selection"}}, nil
	}
	stderrLog("%s Auto-selected team %s (%s)\n", boldStyle.Render("→"), teamStyle.Render(picked), method)
	return RouteDecision{Route: RouteTeam, Team: strings.ToLower(picked), Confidence: 0.6, Reasons: []string{"auto-team structured match: " + method}}, nil
}

// selectionError attributes a selection configuration error to the option that
// asked for selection.
func selectionError(err error) error {
	if opts.autoTeam {
		return fmt.Errorf("--auto-team cannot select a team: %w", err)
	}
	return fmt.Errorf("selecting an execution route: %w", err)
}

// autoTeamSelectionNeeded reports whether --auto-team must choose a team
// because neither a flag nor the prompt named one and teams are available.
func autoTeamSelectionNeeded(prompt, initialTeam string, registry *team.TeamRegistry) bool {
	return opts.autoTeam && initialTeam == "" && !team.HasAtName(prompt) && (registry == nil || registry.TeamCount() > 0)
}

// resolveInitialSegments parses the prompt into team/agent segments. When the
// parse fails only because no team was named or found, it asks the user to
// pick one and retries once.
func resolveInitialSegments(prompt, initialTeam string, registry *team.TeamRegistry, pr *readline.PromptReader) ([]team.PromptSegment, error) {
	segments, err := team.ParsePromptWithLazyAgents(prompt, registry, initialTeam)
	if err == nil {
		return segments, nil
	}

	teamNotFound := initialTeam == "" && !team.HasAtName(prompt)
	if !teamNotFound {
		for _, prefix := range []string{"no team found", "no team specified"} {
			if strings.HasPrefix(err.Error(), prefix) {
				teamNotFound = true
				break
			}
		}
	}
	if !teamNotFound {
		return nil, err
	}

	var chosen string
	if pr != nil {
		chosen, err = askUserForTeam(registry.ListTeams(), pr)
		if err != nil {
			return nil, err
		}
	} else {
		chosen, err = askUserForTeamWithPromptUI(registry.ListTeams())
		if err != nil {
			return nil, err
		}
	}
	if chosen == "" {
		stderrLog("%s No team selected. Pass --agent-team <name>, use @<team> in the prompt, or run 'hufu init <name>' to create one.\n", errStyle.Render("✗"))
		return nil, fmt.Errorf("no team selected")
	}
	return team.ParsePromptWithLazyAgents(prompt, registry, chosen)
}

// validateRunFlags checks for invalid flag combinations and adjusts
// flags that conflict with --unattended. Returns an error if the
// command cannot run, otherwise nil (with side effects on stepsMode
// and tuiMode as needed).
func validateRunFlags() error {
	if _, err := resolvedGracefulWrapUpTimeout(opts.gracefulWrapUpTimeout, opts.timeoutOverride, config.LoadConfig().GracefulWrapUpTimeout); err != nil {
		return err
	}
	switch opts.outputFormat {
	case "", "text", "json":
	default:
		return fmt.Errorf("invalid --output %q: use 'text' or 'json'", opts.outputFormat)
	}
	switch opts.displayMode {
	case "auto", "terminal", "plain":
	default:
		return fmt.Errorf("invalid --display-mode %q: use 'auto', 'terminal', or 'plain'", opts.displayMode)
	}
	presentationConfig := config.LoadConfig().Presentation
	themeValue := opts.themeMode
	if themeValue == "" {
		themeValue = presentationConfig.Theme
	}
	if themeValue != "" {
		if _, err := tuipkg.ParseThemeMode(themeValue); err != nil {
			return err
		}
	}
	presetValue := opts.displayPreset
	if presetValue == "" {
		presetValue = presentationConfig.DisplayPreset
	}
	if presetValue != "" {
		if _, err := tuipkg.ParseDisplayPreset(presetValue); err != nil {
			return err
		}
	}
	if opts.eventFormat != "text" && opts.eventFormat != "jsonl" {
		return fmt.Errorf("invalid --event-format %q: use 'text' or 'jsonl'", opts.eventFormat)
	}
	// JSON output implies quiet: stdout must carry only the JSON document.
	if opts.outputFormat == "json" {
		opts.quietMode = true
	}
	// Unattended mode is inherently non-interactive: silently disable the
	// human-in-the-loop features rather than erroring, so the same command
	// line works whether or not a human is present.
	if opts.unattended {
		if opts.stepsMode {
			stderrLog("note: --unattended disables --steps (no human to confirm)\n")
			opts.stepsMode = false
		}
		if opts.tuiMode {
			stderrLog("note: --unattended disables --tui (no human to watch)\n")
			opts.tuiMode = false
		}
	}
	if opts.stepsMode && opts.tuiMode {
		return fmt.Errorf("cannot use --steps (step confirmation) with --tui (TUI mode); remove one flag")
	}
	if opts.tuiMode && opts.displayMode == "plain" {
		return fmt.Errorf("cannot use --tui with --display-mode plain; plain mode never emits alternate-screen or cursor controls")
	}
	if opts.tuiMode && opts.outputFormat == "json" {
		return fmt.Errorf("cannot use --tui with --output json; machine output never emits alternate-screen or cursor controls")
	}
	if opts.defaultTeam && opts.agentTeamName != "" {
		return fmt.Errorf("cannot use --default with --agent-team; pick one")
	}
	return nil
}

// resolveInitialPrompt determines the prompt to use by combining CLI
// args, stdin, the --template flag, and (if still empty) an
// interactive prompt. The returned prompt is fully resolved including
// any template expansion and file/project context injection.
func resolveInitialPrompt(initialPrompt string, pr *readline.PromptReader, vars map[string]string) (string, error) {
	prompt := initialPrompt
	if prompt == "" && opts.templateName == "" {
		prompt = readStdin()
	}
	if opts.templateName != "" {
		templated, err := loadPromptTemplate(opts.templateName, vars)
		if err != nil {
			return "", err
		}
		if prompt != "" {
			prompt = templated + "\n\n" + prompt
		} else {
			prompt = templated
		}
	}
	if prompt == "" {
		var err error
		if pr != nil {
			prompt, err = askUserForPrompt(pr)
		} else {
			prompt, err = askUserForPromptFallback()
		}
		if err != nil {
			return "", err
		}
	}
	prompt, _ = injectFileContexts(prompt)
	cfg := config.LoadConfig()
	if opts.projectContext || cfg.ProjectContext {
		prompt = injectProjectContext(prompt)
	}
	return prompt, nil
}
