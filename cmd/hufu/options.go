package main

import "time"

// runOptions holds every CLI flag for the root `hufu` command, replacing the
// former sprawl of package-level globals. Flags are bound to fields of the
// single package-level instance `opts` in newRootCommand; tests that need a
// clean slate can save/restore the whole struct in one assignment.
type runOptions struct {
	// Provider / model selection
	providerURL               string
	providerAPIKey            string
	modelOverride             string
	coordinatorModelOverride  string
	contextWindowOverride     int
	temperatureOverride       string
	maxTokensOverride         string
	topPOverride              string
	topKOverride              string
	reasoningEffortOverride   string
	sidecarModelOverride      string
	guardModelOverride        string
	judgeModelOverride        string
	planReviewerModelOverride string
	// workerModelOverrides holds --worker-model agent=target entries. The
	// profile merge in applyNamedProfile may replace it with the keyed union
	// of profile and explicit CLI entries before team loading reads it.
	workerModelOverrides []string
	inheritResults       []string
	imagePaths           []string

	// Team selection / discovery
	agentTeamName       string
	agentTeamSearchPath string
	defaultTeam         bool
	helperTools         string
	autoTeam            bool
	routeMode           string

	// Workspace / session lifecycle
	workspace string
	// workspaceMode is runtime-only. Empty preserves the legacy root command;
	// canonical facades set exact, root, or default explicitly.
	workspaceMode string
	canonicalRun  bool
	startDir      string
	subjectRoot   string
	intent        string
	// invocationID identifies one top-level CLI execution and groups every
	// durable coordinator run allocated while servicing it.
	invocationID string
	// decisionProfile is the run-scoped --decision-profile override, the top
	// layer of the decision profile precedence chain
	// (docs/architecture/decision-runtime.md §8).
	decisionProfile string
	// primaryDecisionProfile is exclusively the one runtime-owned primary
	// decision. It never changes the auxiliary per-task decisionProfile above.
	primaryDecisionProfile          string
	primaryDecisionProfileRequested string
	primaryDecisionProfileOrigin    string
	decisionRigor                   string
	resumeDecision                  string
	newSession                      bool
	tempWorkspace                   bool
	showHistory                     bool

	// Memory
	memoryEnabled bool
	memoryModel   string
	archiveMemory bool

	// Execution behavior
	executionProfile                      string
	goalMode                              string
	stepsMode                             bool
	dryRun                                bool
	planMode                              bool
	requestAcceptance                     bool
	requestAcceptanceSet                  bool
	autoSkills                            bool
	forcedSkills                          []string
	fixQuestion                           string
	reportMode                            bool
	think                                 bool
	direnv                                bool
	timeoutOverride                       int64
	gracefulWrapUpTimeout                 time.Duration
	verifyTimeoutOverride                 int64
	maxRoundsOverride                     int
	maxConcurrentOverride                 int
	maxStepsOverride                      int
	compactionMaxHistoryMessages          int
	compactionRetainHistoryMessages       int
	compactionVerifiedHistoryTargetTokens int
	compactionToolOutputMaxBytes          int
	compactionToolOutputMaxRunes          int
	compactionToolOutputMaxTokens         int
	compactionDiagnosticMaxLines          int
	compactionDiagnosticMaxTokens         int

	// Security / sandboxing
	rbashMode   bool
	noNet       bool
	noJournal   bool
	forceMCP    bool
	allowPaths  []string
	unattended  bool
	autoApprove bool

	// Budgets
	maxDuration    int64
	maxTotalTokens int64

	// Prompt sources / template variables
	varFlags   []string
	varFiles   []string
	inputFlags []string
	inputFiles []string
	// Profile file names follow flag order, including literal paths. Different
	// flags or occurrences can expand to the same file.
	profilePathNames map[string][]string

	// parsedInputs holds this invocation's single parse of inputFlags and
	// inputFiles; see invocationRunInputAssignments.
	parsedInputs     *parsedRunInputs
	templateName     string
	initTemplateName string
	profileName      string
	projectContext   bool

	// Output / display
	verbose           bool
	quietMode         bool
	outputFormat      string
	displayMode       string
	themeMode         string
	displayPreset     string
	noColorMode       bool
	noSummary         bool
	noSpinner         bool
	tuiMode           bool
	enablePTYTerminal bool
	tuiCompact        bool
	eventFormat       string

	// Runtime state (not a flag): set by the chat command so the injection
	// loop knows it drives a TUI conversation instead of a one-shot run.
	isChatTUI bool
	chatUI    string
}

// opts is the process-wide flag state for the root command and its helpers.
var opts runOptions
