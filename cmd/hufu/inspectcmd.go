package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/kjelly/hufu/internal/buildinfo"
	"github.com/kjelly/hufu/internal/cost"
	inspectpkg "github.com/kjelly/hufu/internal/inspect"
	operatorpkg "github.com/kjelly/hufu/internal/operator"
	"github.com/kjelly/hufu/internal/team"
)

type inspectCLIOptions struct {
	workspace string
	branch    string
	session   string
	format    string
	output    string
}

type inspectExitError struct {
	code int
	err  error
}

func (e *inspectExitError) Error() string        { return e.err.Error() }
func (e *inspectExitError) Unwrap() error        { return e.err }
func (e *inspectExitError) ProcessExitCode() int { return e.code }

func newInspectCommand() *cobra.Command {
	options := &inspectCLIOptions{}
	command := &cobra.Command{
		Use:   "inspect",
		Short: "Inspect persisted run facts without executing runtime behavior",
		Long: `Inspect is a read-only facade over Hufu's canonical event, evidence,
context, decision, and terminal projections. It never executes agents,
providers, verifiers, migrations, or recovery actions, and it does not replace
the detailed audit, context, or decision maintenance commands.`,
		Example: `  hufu inspect run run-123 --workspace ./workspace
  hufu inspect overview --workspace ./workspace --output json
  hufu inspect task task-7 --run run-123 --output json
  hufu inspect trace run-123 --branch incident-fix
  hufu inspect cost run-123 --task task-7 --output json
  hufu inspect economics-compare --manifest comparison.json --output json
  hufu inspect replay run-123 --output json
  hufu inspect control-decisions --workspace ./workspace
  hufu inspect semantic-retrieval run-123 --workspace ./workspace
  hufu inspect storage --workspace ./workspace --output json`,
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
	}
	command.PersistentFlags().StringVarP(&options.workspace, "workspace", "w", "", "Workspace directory (default: active managed workspace)")
	command.PersistentFlags().StringVar(&options.branch, "branch", "", "Exact branch ID, name, or branch label (default: active branch)")
	command.PersistentFlags().StringVar(&options.session, "session", "", "Optional exact session ID filter")
	command.PersistentFlags().StringVar(&options.output, "output", string(inspectpkg.FormatText), "Output format: text or json")
	command.PersistentFlags().StringVar(&options.format, "format", "", "Alias for --output")
	registerStaticFlagCompletion(command, "format", []string{string(inspectpkg.FormatText), string(inspectpkg.FormatJSON)})
	registerStaticFlagCompletion(command, "output", []string{string(inspectpkg.FormatText), string(inspectpkg.FormatJSON)})
	command.AddCommand(
		newInspectOverviewCommand(options),
		newInspectRunCommand(options),
		newInspectTaskCommand(options),
		newInspectEvidenceCommand(options),
		newInspectContextCommand(options),
		newInspectTraceCommand(options),
		newInspectCostCommand(options),
		newInspectRoutesCommand(options),
		newInspectEconomicsCommand(options),
		newInspectEconomicsCompareCommand(options),
		newInspectBeliefsCommand(options),
		newInspectControlDecisionsCommand(options),
		newInspectSemanticRetrievalCommand(options),
		newInspectReplayCommand(options),
		newInspectStorageCommand(options),
	)
	return command
}

func newInspectCostCommand(options *inspectCLIOptions) *cobra.Command {
	var taskID string
	command := &cobra.Command{
		Use:               "cost [run-id]",
		Short:             "Show generation-cost totals from canonical cost events",
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(command *cobra.Command, args []string) error {
			format, err := options.resolveFormat(command)
			if err != nil {
				return err
			}
			query, err := options.query()
			if err != nil {
				return err
			}
			if len(args) == 1 {
				query.RunID = args[0]
			}
			query.TaskID = taskID
			envelope, inspectErr := inspectpkg.InspectCost(command.Context(), query)
			return finishInspect(command, format, envelope, inspectErr)
		},
	}
	command.Flags().StringVar(&taskID, "task", "", "Optional exact task ID filter")
	return command
}

func newInspectOverviewCommand(options *inspectCLIOptions) *cobra.Command {
	var runID string
	command := &cobra.Command{
		Use:               "overview",
		Short:             "Show a read-only operator overview for one exact workspace",
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(command *cobra.Command, _ []string) error {
			format, err := options.resolveFormat(command)
			if err != nil {
				return err
			}
			query, err := options.query()
			if err != nil {
				return finishInspectOverview(command, format, query, nil, inspectpkg.ErrWorkspaceNotFound)
			}
			query.RunID = runID
			envelope, inspectErr := inspectpkg.InspectOverview(command.Context(), query)
			return finishInspectOverview(command, format, query, envelope, inspectErr)
		},
	}
	command.Flags().StringVar(&runID, "run", "", "Optional exact run ID (default: active binding or sole candidate)")
	return command
}

func newInspectStorageCommand(options *inspectCLIOptions) *cobra.Command {
	return &cobra.Command{
		Use:               "storage",
		Short:             "Show read-only SQLite storage diagnostics",
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(command *cobra.Command, _ []string) error {
			format, err := options.resolveFormat(command)
			if err != nil {
				return err
			}
			query, err := options.query()
			if err != nil {
				return err
			}
			envelope, inspectErr := inspectpkg.InspectStorage(command.Context(), query)
			return finishInspect(command, format, envelope, inspectErr)
		},
	}
}

func newInspectReplayCommand(options *inspectCLIOptions) *cobra.Command {
	return &cobra.Command{
		Use:               "replay <run-id>",
		Short:             "Compare canonical in-memory replay with stored projections",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(command *cobra.Command, args []string) error {
			format, err := options.resolveFormat(command)
			if err != nil {
				return err
			}
			query, err := options.query()
			if err != nil {
				return err
			}
			query.RunID = args[0]
			envelope, inspectErr := inspectpkg.InspectReplay(command.Context(), query)
			return finishInspect(command, format, envelope, inspectErr)
		},
	}
}

func newInspectTraceCommand(options *inspectCLIOptions) *cobra.Command {
	return &cobra.Command{
		Use:               "trace <run-id>",
		Short:             "Show a unified event-anchored timeline of persisted run facts",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(command *cobra.Command, args []string) error {
			format, err := options.resolveFormat(command)
			if err != nil {
				return err
			}
			query, err := options.query()
			if err != nil {
				return err
			}
			query.RunID = args[0]
			envelope, inspectErr := inspectpkg.InspectTrace(command.Context(), query)
			return finishInspect(command, format, envelope, inspectErr)
		},
	}
}

func newInspectEvidenceCommand(options *inspectCLIOptions) *cobra.Command {
	return &cobra.Command{
		Use:               "evidence <run-id>",
		Short:             "Show audit-verified evidence metadata without artifact content",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(command *cobra.Command, args []string) error {
			format, err := options.resolveFormat(command)
			if err != nil {
				return err
			}
			query, err := options.query()
			if err != nil {
				return err
			}
			query.RunID = args[0]
			envelope, inspectErr := inspectpkg.InspectEvidence(command.Context(), query)
			return finishInspect(command, format, envelope, inspectErr)
		},
	}
}

func newInspectContextCommand(options *inspectCLIOptions) *cobra.Command {
	var runID, projectID, teamID, agentID string
	var attempt int
	var showContent, allAgents bool
	command := &cobra.Command{
		Use:               "context <task-id>",
		Short:             "Show context and memory injection metadata for one task",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(command *cobra.Command, args []string) error {
			format, err := options.resolveFormat(command)
			if err != nil {
				return err
			}
			query, err := options.query()
			if err != nil {
				return err
			}
			query.RunID = runID
			query.TaskID = args[0]
			query.Attempt = attempt
			query.ProjectID = projectID
			query.TeamID = teamID
			query.AgentID = agentID
			envelope, inspectErr := inspectpkg.InspectContext(command.Context(), query, inspectpkg.ContextOptions{ShowContent: showContent, AllAgents: allAgents})
			return finishInspect(command, format, envelope, inspectErr)
		},
	}
	command.Flags().StringVar(&runID, "run", "", "Run ID containing the task (required)")
	command.Flags().IntVar(&attempt, "attempt", 0, "Optional positive attempt number")
	command.Flags().StringVar(&projectID, "project", "", "Canonical context project ID (required)")
	command.Flags().StringVar(&teamID, "team", "", "Optional exact context team scope")
	command.Flags().StringVar(&agentID, "agent", "", "Worker identity authorized to inspect private context")
	command.Flags().BoolVar(&allAgents, "all-agents", false, "Explicit maintenance view of private context for all workers")
	command.Flags().BoolVar(&showContent, "show-content", false, "Include authorized, safely redacted context content")
	return command
}

func newInspectRunCommand(options *inspectCLIOptions) *cobra.Command {
	return &cobra.Command{
		Use:               "run <run-id>",
		Short:             "Show a canonical run outcome and task summary",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(command *cobra.Command, args []string) error {
			format, err := options.resolveFormat(command)
			if err != nil {
				return err
			}
			query, err := options.query()
			if err != nil {
				return err
			}
			query.RunID = args[0]
			envelope, inspectErr := inspectpkg.InspectRun(command.Context(), query)
			return finishInspect(command, format, envelope, inspectErr)
		},
	}
}

func newInspectTaskCommand(options *inspectCLIOptions) *cobra.Command {
	var runID string
	var attempt int
	command := &cobra.Command{
		Use:               "task <task-id>",
		Short:             "Show a canonical task and its persisted attempts",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(command *cobra.Command, args []string) error {
			format, err := options.resolveFormat(command)
			if err != nil {
				return err
			}
			query, err := options.query()
			if err != nil {
				return err
			}
			query.RunID = runID
			query.TaskID = args[0]
			query.Attempt = attempt
			envelope, inspectErr := inspectpkg.InspectTask(command.Context(), query)
			return finishInspect(command, format, envelope, inspectErr)
		},
	}
	command.Flags().StringVar(&runID, "run", "", "Run ID containing the task (required)")
	command.Flags().IntVar(&attempt, "attempt", 0, "Optional positive attempt number")
	return command
}

func (options *inspectCLIOptions) resolveFormat(command *cobra.Command) (string, error) {
	format, err := resolveOutputAlias("output", options.output, flagChanged(command, "output"), "format", options.format, flagChanged(command, "format"), string(inspectpkg.FormatText), []string{string(inspectpkg.FormatText), string(inspectpkg.FormatJSON)})
	if err != nil {
		if strings.HasPrefix(err.Error(), "invalid --output") {
			err = fmt.Errorf("invalid format: %w", err)
		}
		return "", &inspectExitError{code: inspectpkg.ExitUsage, err: fmt.Errorf("hufu inspect: %w", err)}
	}
	return format, nil
}

func flagChanged(command *cobra.Command, name string) bool {
	flag := command.Flag(name)
	return flag != nil && flag.Changed
}

func (options *inspectCLIOptions) query() (inspectpkg.InspectQuery, error) {
	workspace := options.workspace
	if strings.TrimSpace(workspace) == "" {
		workspace = getWorkspace()
	}
	workspace, err := requireResolvedWorkspace(workspace)
	if err != nil {
		return inspectpkg.InspectQuery{}, &inspectExitError{code: inspectpkg.ExitUsage, err: fmt.Errorf("hufu inspect: %w", err)}
	}
	return inspectpkg.InspectQuery{
		Workspace: workspace,
		BranchID:  options.branch,
		SessionID: options.session,
	}, nil
}

func finishInspect(command *cobra.Command, format string, envelope *inspectpkg.Envelope, err error) error {
	if err != nil {
		return &inspectExitError{code: inspectpkg.ExitCodeFor(err), err: fmt.Errorf("hufu inspect: %w", err)}
	}
	switch inspectpkg.Format(strings.ToLower(strings.TrimSpace(format))) {
	case inspectpkg.FormatJSON:
		encoder := json.NewEncoder(command.OutOrStdout())
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode(envelope); err != nil {
			return &inspectExitError{code: inspectpkg.ExitIntegrity, err: fmt.Errorf("hufu inspect: encode JSON: %w", err)}
		}
		return inspectProjectionExit(command, envelope)
	case inspectpkg.FormatText:
		if err := renderInspectText(command.OutOrStdout(), envelope); err != nil {
			return &inspectExitError{code: inspectpkg.ExitIntegrity, err: fmt.Errorf("hufu inspect: render text: %w", err)}
		}
		return inspectProjectionExit(command, envelope)
	default:
		return &inspectExitError{code: inspectpkg.ExitUsage, err: fmt.Errorf("hufu inspect: invalid format %q (must be text or json)", format)}
	}
}

func finishInspectOverview(command *cobra.Command, format string, query inspectpkg.InspectQuery, envelope *inspectpkg.Envelope, inspectErr error) error {
	if inspectErr == nil {
		return finishInspect(command, format, envelope, nil)
	}
	command.Root().SilenceErrors = true
	command.Root().SilenceUsage = true
	exitErr := &inspectExitError{code: inspectpkg.ExitCodeFor(inspectErr), err: fmt.Errorf("hufu inspect overview: %w", inspectErr)}
	if inspectpkg.Format(format) == inspectpkg.FormatJSON {
		failure := inspectpkg.OverviewFailure(query, inspectErr)
		encoder := json.NewEncoder(command.OutOrStdout())
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode(failure); err != nil {
			return &inspectExitError{code: inspectpkg.ExitIntegrity, err: fmt.Errorf("hufu inspect overview: encode JSON failure: %w", err)}
		}
		return exitErr
	}
	data := inspectpkg.OverviewFailure(query, inspectErr).Data.(inspectpkg.OverviewData)
	if err := renderOverviewError(command.ErrOrStderr(), data.Error, query.Workspace); err != nil {
		return &inspectExitError{code: inspectpkg.ExitIntegrity, err: fmt.Errorf("hufu inspect overview: render error: %w", err)}
	}
	return exitErr
}

func renderOverviewError(writer io.Writer, view *inspectpkg.OperatorErrorView, target string) error {
	if view == nil {
		return fmt.Errorf("nil operator error")
	}
	_, err := fmt.Fprintf(writer, "Error [%s]\nState: Read-only inspection failed; no data was modified.\nWhat: %s.\nTarget: %s\nNext: %s.\n",
		view.Code, view.Message, safeOverviewValue(valueOrUnavailable(target)), view.NextAction)
	return err
}

func inspectProjectionExit(command *cobra.Command, envelope *inspectpkg.Envelope) error {
	if envelope == nil || envelope.Kind != inspectpkg.KindReplay {
		return nil
	}
	data, ok := envelope.Data.(inspectpkg.ReplayData)
	if ok && data.OverallStatus == "drift" {
		command.Root().SilenceUsage = true
		return &inspectExitError{code: inspectpkg.ExitIntegrity, err: fmt.Errorf("hufu inspect replay: stored projection drift detected")}
	}
	return nil
}

func renderInspectText(writer io.Writer, envelope *inspectpkg.Envelope) error {
	if envelope == nil {
		return fmt.Errorf("nil inspect envelope")
	}
	switch data := envelope.Data.(type) {
	case inspectpkg.OverviewData:
		return renderInspectOverviewText(writer, data)
	case inspectpkg.RunData:
		return renderInspectRunText(writer, envelope.Query.BranchID, data)
	case inspectpkg.CostData:
		return renderInspectCostText(writer, data)
	case inspectpkg.RoutesData:
		return renderInspectRoutesText(writer, envelope.Query, data)
	case inspectpkg.EconomicsComparisonData:
		return renderInspectEconomicsComparisonText(writer, data)
	case inspectpkg.EconomicsData:
		return renderInspectEconomicsText(writer, envelope.Query, data)
	case inspectpkg.BeliefsData:
		return renderInspectBeliefsText(writer, envelope.Query, data)
	case inspectpkg.ControlDecisionsData:
		return renderInspectControlDecisionsText(writer, envelope.Query, data)
	case inspectpkg.SemanticRetrievalData:
		return renderInspectSemanticRetrievalText(writer, envelope.Query, data)
	case inspectpkg.TaskData:
		return renderInspectTaskText(writer, envelope.Query.BranchID, data)
	case inspectpkg.EvidenceData:
		if _, err := fmt.Fprintf(writer, "Run: %s\nBranch: %s\nManifest: %s (%s)\nAudit verdict: %s\nAcceptance: %s\n",
			data.RunID, envelope.Query.BranchID, valueOrUnavailable(data.Manifest.Hash), data.Manifest.Status,
			data.Verification.Verdict, data.Acceptance); err != nil {
			return err
		}
		for _, requirement := range data.Requirements {
			if _, err := fmt.Fprintf(writer, "Requirement %s: %s validator=%s artifacts=%d\n",
				requirement.RequirementID, requirement.Status, valueOrUnavailable(requirement.Validator), len(requirement.ArtifactRefs)); err != nil {
				return err
			}
		}
		_, err := fmt.Fprintf(writer, "Artifacts: %d\nFindings: %d\n", len(data.ArtifactRefs), len(data.Findings))
		return err
	case inspectpkg.ContextData:
		if _, err := fmt.Fprintf(writer, "Run: %s\nTask: %s\nBranch: %s\nAuthorization: %s\nAttempts: %s\nContext manifests: %d\nMemory manifests: %d\n",
			data.RunID, data.TaskID, envelope.Query.BranchID, data.Authorization.Status,
			intsOrNone(data.Attempts), len(data.Manifests), len(data.MemoryManifests)); err != nil {
			return err
		}
		seenQueries := make(map[string]bool)
		for _, manifest := range data.Manifests {
			if manifest.Query == nil || seenQueries[manifest.RequestID] {
				continue
			}
			seenQueries[manifest.RequestID] = true
			if _, err := fmt.Fprintf(writer, "Query %s: policy=%s mode=%s status=%s\n", manifest.RequestID, manifest.Query.PolicyVersion, manifest.Query.Mode, manifest.QueryStatus); err != nil {
				return err
			}
		}
		for _, item := range data.Items {
			if _, err := fmt.Fprintf(writer, "Context %s: available=%t kind=%s lifecycle=%s agent=%s\n",
				item.ID, item.Available, item.Kind, item.Lifecycle, valueOrUnavailable(item.Scope.AgentID)); err != nil {
				return err
			}
			if item.Content != "" {
				if _, err := fmt.Fprintf(writer, "  %s\n", item.Content); err != nil {
					return err
				}
			}
		}
		return nil
	case inspectpkg.TraceData:
		return renderInspectTraceText(writer, envelope.Query.BranchID, data)
	case inspectpkg.StorageData:
		return renderStorageText(writer, data)
	case inspectpkg.ReplayData:
		if _, err := fmt.Fprintf(writer, "Run: %s\nBranch: %s\nEvent chain: %s\nOverall: %s\n", data.RunID, envelope.Query.BranchID, data.EventChain, data.OverallStatus); err != nil {
			return err
		}
		for _, check := range data.Checks {
			if _, err := fmt.Fprintf(writer, "%s: %s reason=%s diffs=%s\n", check.Name, check.Status, valueOrUnavailable(check.ReasonCode), refsOrNone(check.DiffPaths)); err != nil {
				return err
			}
		}
		return nil
	default:
		return fmt.Errorf("unsupported inspect data %T", envelope.Data)
	}
}

func renderInspectTraceText(writer io.Writer, branchID string, data inspectpkg.TraceData) error {
	if _, err := fmt.Fprintf(writer, "Run: %s\nBranch: %s\n", data.RunID, branchID); err != nil {
		return err
	}
	for _, entry := range data.Entries {
		ordinal := entry.Ref.EventOrdinal
		if ordinal == 0 {
			ordinal = entry.AnchorEventOrdinal
		}
		if _, err := fmt.Fprintf(writer, "%d\t%s\t%s\t%s\t%s\n", ordinal, entry.Ref.Source, entry.Kind, valueOrUnavailable(entry.Status), valueOrUnavailable(entry.ReasonCode)); err != nil {
			return err
		}
		if entry.StructuredStep != nil {
			if err := renderStructuredStepsText(writer, []team.StructuredStepMetadata{*entry.StructuredStep}); err != nil {
				return err
			}
		}
		invocation := entry.ProviderInvocation
		if invocation == nil {
			continue
		}
		if _, err := fmt.Fprintf(writer, "  invocation=%s task=%s attempt=%d outcome=%s\n", invocation.InvocationID, entry.Ref.TaskID, entry.Ref.Attempt, invocation.Outcome); err != nil {
			return err
		}
		if usage := invocation.Usage; usage != nil {
			line := fmt.Sprintf("  uncached_input=%d cache_read=%d cache_creation=%d output=%d total=%d",
				usage.InputTokens, usage.CacheReadTokens, usage.CacheCreationTokens, usage.OutputTokens, usage.TotalTokens)
			if usage.ReasoningTokens > 0 {
				line += fmt.Sprintf(" reasoning=%d", usage.ReasoningTokens)
			}
			if _, err := fmt.Fprintln(writer, line); err != nil {
				return err
			}
		}
	}
	return nil
}

func renderInspectTaskText(writer io.Writer, branchID string, data inspectpkg.TaskData) error {
	if data.Failure != nil {
		if _, err := fmt.Fprintln(writer, team.RenderFailureText(data.Failure)); err != nil {
			return err
		}
	}
	if err := renderInspectBuild(writer, data.HufuBuild); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(writer, "Run: %s\nTask: %s\nBranch: %s\nStatus: %s\nPhase: %s\nAgent: %s\nExecution target: %s\n",
		data.RunID, data.TaskID, branchID, data.Status, valueOrUnavailable(data.Phase),
		valueOrUnavailable(data.AgentID), valueOrUnavailable(data.ExecutionTarget)); err != nil {
		return err
	}
	if data.RecoveryState != "" {
		source := "unknown"
		attempt := 0
		var exitCode *int
		if data.Reconciliation != nil {
			source = data.Reconciliation.Source
			attempt = data.Reconciliation.Attempt
			exitCode = data.Reconciliation.ExitCode
		}
		if _, err := fmt.Fprintf(writer, "Recovery: %s  source=%s  attempt=%d  exit_code=%s\n", data.RecoveryState, source, attempt, optionalInt(exitCode)); err != nil {
			return err
		}
	}
	if action := data.CatalogAction; action != nil {
		if _, err := fmt.Fprintf(writer, "Catalog action: %s  entry=%s  args=%s\nInvocation: %s  proposals: %s\n",
			action.ActionID, action.EntryHash, action.ArgumentsHash, action.InvocationID, refsOrNone(action.ProposalIDs)); err != nil {
			return err
		}
	}
	if err := renderStructuredStepsText(writer, data.StructuredSteps); err != nil {
		return err
	}
	for _, attempt := range data.Attempts {
		if attempt.Receipt == inspectpkg.AttemptReceiptUnavailable {
			if _, err := fmt.Fprintf(writer, "Attempt %d: receipt=unavailable status=%s failure_class=%s execution_target=%s\n",
				attempt.Attempt, valueOrUnavailable(attempt.Status), valueOrUnavailable(attempt.FailureClass), valueOrUnavailable(attempt.ExecutionTarget)); err != nil {
				return err
			}
			continue
		}
		if _, err := fmt.Fprintf(writer, "Attempt %d: model_execution_id=%s producer=%s execution_target=%s backend=%s exit_code=%s verification=%s winning=%t\n",
			attempt.Attempt, valueOrUnavailable(attempt.ModelExecutionID), valueOrUnavailable(attempt.ProducerID),
			valueOrUnavailable(attempt.ExecutionTarget), valueOrUnavailable(attempt.Backend), optionalInt(attempt.ExitCode), attempt.VerificationStatus, attempt.Winning); err != nil {
			return err
		}
		if loop := attempt.ToolLoop; loop != nil {
			if _, err := fmt.Fprintf(writer, "  %s\n", formatToolLoopEvidence(loop)); err != nil {
				return fmt.Errorf("render tool loop evidence: %w", err)
			}
		}
		if recovery := attempt.Recovery; recovery != nil {
			if _, err := fmt.Fprintf(writer, "  Recovery: %s%s changed=%s unknown=%s not_tracked=%s\n",
				recovery.Comparison, recoveryReasonSuffix(recovery), refsOrNone(recovery.ChangedDimensions),
				refsOrNone(recovery.UnknownDimensions), refsOrNone(recovery.NotTracked)); err != nil {
				return err
			}
		}
	}
	for _, replan := range data.Replans {
		verdict := "repeats the failed strategy"
		if replan.MateriallyDifferent {
			verdict = "changes the strategy"
		}
		phase := replan.Phase
		if replan.Attempt > 0 {
			phase += fmt.Sprintf(" (attempt %d)", replan.Attempt)
		}
		if _, err := fmt.Fprintf(writer, "Replaces task %s (%s link, material-replan %s): %s %s changed=%s unknown=%s\n",
			replan.PreviousTaskID, replan.Link, replan.Mode, phase, verdict, refsOrNone(replan.ChangedDimensions), refsOrNone(replan.UnknownDimensions)); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(writer, "Artifact refs: %s\nContext refs: %s\nMemory refs: %s\n",
		refsOrNone(data.ArtifactRefs), refsOrNone(data.ContextRefs), refsOrNone(data.MemoryRefs))
	if err == nil && data.KnowledgeCoverage != nil {
		outcome := data.KnowledgeCoverage.OutcomeCoverage
		invariants := data.KnowledgeCoverage.InvariantCoverage
		coveredPaths := max(0, invariants.TouchedPathCount-invariants.UncoveredPathCount)
		_, err = fmt.Fprintf(writer, "Knowledge: %d known, %d assumed, %d stale%s; invariants: %d/%d paths covered\n", outcome.KnownCount, outcome.AssumedCount, outcome.StaleCount, conflictingSuffix(outcome.ConflictingCount), coveredPaths, invariants.TouchedPathCount)
	}
	return err
}

func renderInspectCostText(writer io.Writer, data inspectpkg.CostData) error {
	if _, err := fmt.Fprintf(writer, "Coverage: %s\nRun: %s\n", safeOverviewValue(data.Coverage), safeOverviewValue(data.RunID)); err != nil {
		return err
	}
	if data.TaskID != "" {
		if _, err := fmt.Fprintf(writer, "Task: %s\n", safeOverviewValue(data.TaskID)); err != nil {
			return err
		}
	}
	if !data.Available {
		_, err := fmt.Fprintf(writer, "Cost: unavailable\nIntegrity: %s\n", safeOverviewValue(data.Integrity))
		return err
	}
	if _, err := fmt.Fprintf(writer, "Usage-derived: %s\nAdmission-bound: %s\nOpen reservations: %s\nUnknown invocations: %d\nLocal invocations: %d\nSubscription calls: %d\n",
		formatCostMicros(data.UsageDerivedMicros, false), formatCostMicros(data.AdmissionBoundMicros, false),
		formatCostMicros(data.OpenReservationMicros, data.OpenReservationCount > 0), data.UnknownInvocations,
		data.LocalInvocations, data.SubscriptionInvocations); err != nil {
		return err
	}
	if data.BudgetMicros != nil {
		if _, err := fmt.Fprintf(writer, "Budget: %s\n", formatCostMicros(data.BudgetMicros, true)); err != nil {
			return err
		}
	}
	if data.RemainingMicros != nil && data.Integrity == "ok" {
		if _, err := fmt.Fprintf(writer, "Remaining: %s\n", formatCostMicros(data.RemainingMicros, true)); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(writer, "Integrity: %s\nFreshness: event=%s hash=%s\n", safeOverviewValue(data.Integrity),
		safeOverviewValue(valueOrUnavailable(data.Freshness.EventID)), safeOverviewValue(valueOrUnavailable(data.Freshness.EventHash)))
	return err
}

func formatCostMicros(value *int64, unavailableWhenNil bool) string {
	if value == nil {
		if unavailableWhenNil {
			return "unavailable"
		}
		return "$0.000000"
	}
	formatted, err := cost.FormatUSDMicros(*value)
	if err != nil {
		return "unavailable"
	}
	return "$" + formatted
}

func safeOverviewValue(value string) string {
	return operatorpkg.SafeDisplayText(value, 320)
}

func intsOrNone(values []int) string {
	if len(values) == 0 {
		return "none"
	}
	parts := make([]string, len(values))
	for index, value := range values {
		parts[index] = fmt.Sprintf("%d", value)
	}
	return strings.Join(parts, ", ")
}

func valueOrUnavailable(value string) string {
	if value == "" {
		return "unavailable"
	}
	return value
}

func refsOrNone(refs []string) string {
	if len(refs) == 0 {
		return "none"
	}
	return strings.Join(refs, ", ")
}

func optionalInt(value *int) string {
	if value == nil {
		return "unavailable"
	}
	return fmt.Sprintf("%d", *value)
}

func recoveryReasonSuffix(recovery *inspectpkg.AttemptRecoveryData) string {
	switch {
	case recovery.Reason != "":
		return " (" + recovery.Reason + ")"
	case recovery.PreviousAttempt > 0:
		return fmt.Sprintf(" (vs attempt %d)", recovery.PreviousAttempt)
	}
	return ""
}

// renderStorageText renders context.sqlite's facts, then runtime.sqlite's.
func renderStorageText(writer io.Writer, data inspectpkg.StorageData) error {
	_, err := fmt.Fprintf(writer, "Page count: %d\nFreelist count: %d\nPage size: %d\nJournal mode: %s\nWAL autocheckpoint: %d\nSchema version: %d\nDatabase bytes: %d\nWAL bytes: %d\nFTS rows: %d\nContext rows: %d\n",
		data.PageCount, data.FreelistCount, data.PageSize, data.JournalMode, data.WALAutoCheckpoint,
		data.SchemaVersion, data.DatabaseBytes, data.WALBytes, data.FTSRows, data.ContextRows)
	if err != nil || data.Runtime == nil {
		return err
	}
	runtime := data.Runtime
	_, err = fmt.Fprintf(writer, "\nRuntime store (runtime.sqlite)\nSchema version: %d\nJournal mode: %s\nPage count: %d\nFreelist count: %d\nDatabase bytes: %d\nWAL bytes: %d\nEvents: %d\nEvent rewrites: %d\nDocuments: %d\nSession branches: %d\nTask journal rows: %d\nDecision index rows: %d\n",
		runtime.SchemaVersion, runtime.JournalMode, runtime.PageCount, runtime.FreelistCount, runtime.DatabaseBytes, runtime.WALBytes,
		runtime.Events, runtime.EventRewrites, runtime.Documents, runtime.SessionBranches, runtime.TaskJournalRows, runtime.DecisionIndexRows)
	return err
}

func renderInspectRunText(writer io.Writer, branchID string, data inspectpkg.RunData) error {
	if err := renderInspectBuild(writer, data.HufuBuild); err != nil {
		return err
	}
	_, err := fmt.Fprintf(writer, "Run: %s\nBranch: %s\nOutcome: %s\nAcceptance: %s\nCompletion: %s\nTasks: %d total, %d done, %d unresolved\nAttempts: %d total, %d failed, %d without receipt\nEvidence refs: %s\n",
		data.RunID, branchID, valueOrUnavailable(data.Outcome), data.Acceptance, data.Completion,
		data.TaskSummary.Total, data.TaskSummary.Done, data.TaskSummary.Unresolved,
		data.AttemptSummary.Total, data.AttemptSummary.Failed, data.AttemptSummary.WithoutReceipt, refsOrNone(data.EvidenceRefs))
	if err != nil {
		return err
	}
	return renderInspectRequestAcceptance(writer, data.RequestAcceptance)
}

func renderInspectRequestAcceptance(writer io.Writer, review *inspectpkg.RequestAcceptanceSummary) error {
	if review != nil {
		if _, err := fmt.Fprintf(writer, "Request acceptance: passed=%t, request_covered=%t\n", review.Passed, review.RequestCovered); err != nil {
			return err
		}
		for _, check := range review.Checks {
			if _, err := fmt.Fprintf(writer, "  %s: %s (required=%t, verification=%s), evidence: %s\n", check.ID, check.Status, check.Required, check.Verification, refsOrNone(check.EvidenceRefs)); err != nil {
				return err
			}
		}
	}
	return nil
}

func renderInspectOverviewText(writer io.Writer, data inspectpkg.OverviewData) error {
	if data.Snapshot == nil {
		return fmt.Errorf("overview snapshot is unavailable")
	}
	snapshot := data.Snapshot
	summary := operatorpkg.BuildSummaryForShell(*snapshot, filepath.Base(os.Getenv("SHELL")))
	if _, err := fmt.Fprintf(writer, "Workspace: %s\nTeam: %s\nRun: %s\nInvocation: %s\nBranch: %s\nState: %s\nWhat: %s\nNext: %s\nData: %s\nActivity: %s\nAttention: %s\nOutcome: %s\nAcceptance: %s\nCompletion: %s\nIntegrity: %s\n",
		safeOverviewValue(snapshot.Scope.WorkspaceExact), safeOverviewValue(valueOrUnavailable(snapshot.Scope.TeamName)), safeOverviewValue(snapshot.Scope.RunID),
		safeOverviewValue(valueOrUnavailable(snapshot.Scope.InvocationID)), safeOverviewValue(snapshot.Scope.BranchID), summary.State, summary.What, summary.Next, summary.Data,
		snapshot.Activity.State, snapshot.Attention,
		valueOrUnavailable(snapshot.Outcome.RunOutcome), snapshot.Outcome.AcceptanceState,
		snapshot.Outcome.CompletionState, snapshot.Integrity.Status); err != nil {
		return err
	}
	for _, change := range snapshot.LatestChanges {
		if _, err := fmt.Fprintf(writer, "Change %d: %s status=%s reason=%s refs=%s\n",
			change.EventOrdinal, safeOverviewValue(change.Kind), safeOverviewValue(valueOrUnavailable(change.Status)),
			safeOverviewValue(valueOrUnavailable(change.ReasonCode)), safeOverviewValue(refsOrNone(change.Refs))); err != nil {
			return err
		}
	}
	if snapshot.Cost != nil && snapshot.Cost.Available {
		if _, err := fmt.Fprintf(writer, "Cost: %s known · %d unknown · %d open (%s)\n",
			formatCostMicros(snapshot.Cost.KnownMicros, snapshot.Cost.UnknownInvocations > 0),
			snapshot.Cost.UnknownInvocations, snapshot.Cost.OpenReservationCount, snapshot.Cost.Coverage); err != nil {
			return err
		}
	}
	_, err := io.WriteString(writer, operatorpkg.RenderObservationSummary(snapshot.Observations))
	return err
}

func renderInspectBuild(writer io.Writer, info *buildinfo.Info) error {
	label := "not recorded"
	if info != nil {
		label = fmt.Sprintf("%s (source: %s, Go: %s)", info.String(), info.Source, info.GoVersion)
	}
	_, err := fmt.Fprintf(writer, "Hufu: %s\n", label)
	return err
}
