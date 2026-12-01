package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/kjelly/hufu/internal/team"
	"github.com/kjelly/hufu/internal/tools"
)

type sessionPayloadReconciliationOptions struct {
	enabled, preview                   bool
	publicSource, planHash, searchPath string
}

func addSessionPayloadReconciliationFlags(command *cobra.Command, options *sessionPayloadReconciliationOptions) {
	flags := command.Flags()
	flags.BoolVar(&options.enabled, "restore-result-payload", false, "Restore an accepted payload whose later checkpoint redacted an attested public source symbol")
	flags.BoolVar(&options.preview, "dry-run", false, "Validate an accepted payload reconciliation without changing the workspace")
	flags.StringVar(&options.publicSource, "public-source", "", "Attest the public source symbol as artifact-id:start:end using exact half-open byte offsets")
	flags.StringVar(&options.planHash, "plan-hash", "", "Apply the exact SHA-256 from the reconciliation preview")
	flags.StringVar(&options.searchPath, "agent-team-search-path", "", "Exact team search paths for loading the frozen execution policy")
}

func parsePayloadPublicSource(value string) (team.ResultPayloadPublicSource, error) {
	parts := strings.Split(value, ":")
	if len(parts) != 3 || strings.TrimSpace(parts[0]) == "" {
		return team.ResultPayloadPublicSource{}, fmt.Errorf("--public-source requires artifact-id:start:end")
	}
	start, err := strconv.ParseInt(parts[1], 10, 64)
	end, endErr := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || endErr != nil || start < 0 || end <= start || end-start > 128 {
		return team.ResultPayloadPublicSource{}, fmt.Errorf("--public-source requires a non-empty bounded byte range")
	}
	return team.ResultPayloadPublicSource{ArtifactID: parts[0], Range: tools.ArtifactByteRange{Start: start, End: end}}, nil
}

func runSessionPayloadReconciliation(command *cobra.Command, scope *sessionFacadeOptions, selection *sessionPayloadReconciliationOptions, format string) (runErr error) {
	if scope.team == "" || scope.run == "" || scope.branch == "" || scope.task == "" || scope.attempt <= 0 {
		return fmt.Errorf("accepted payload reconciliation requires --team, --run, --branch, --task, and a positive --attempt")
	}
	if selection.preview == (selection.planHash != "") {
		return fmt.Errorf("select either --dry-run or --plan-hash")
	}
	public, err := parsePayloadPublicSource(selection.publicSource)
	if err != nil {
		return err
	}
	previous := opts
	defer func() { opts = previous }()
	opts.workspace, opts.workspaceMode, opts.dryRun = getSessionWorkspaceForTeam(scope.team), "exact", true
	if err := captureRuntimeRoots(); err != nil {
		return err
	}
	ctx := command.Context()
	binding, name, err := resolveExistingExecutionWorkspace(ctx, scope.team, true)
	if err != nil {
		return err
	}
	defer func() {
		if binding != nil && binding.Lease != nil {
			runErr = errors.Join(runErr, binding.Lease.Close())
		}
	}()
	promoted, registered, err := bindManagedResumeWorkspace(ctx, binding, scope.team, selection.preview)
	if err != nil {
		return err
	}
	binding = promoted
	if !binding.Resolution.Managed || !selection.preview && binding.Lease == nil {
		return fmt.Errorf("accepted payload reconciliation requires a registered managed workspace")
	}
	if registered != "" {
		name = registered
	}
	source, err := team.ReadResumeSource(binding.Resolution.ControlRoot, scope.branch, scope.run)
	if err != nil {
		return err
	}
	restoreResumeLaunchDefaults(command, source)
	paths := resolveSearchPaths()
	if selection.searchPath != "" {
		paths = strings.Split(selection.searchPath, ",")
	}
	registry := team.NewTeamRegistry(paths)
	if err := registry.Discover(); err != nil {
		return err
	}
	vars, err := buildVars()
	if err != nil {
		return err
	}
	tc, err := loadTeamByNameWithWorkspaceBinding(withResumeLaunchPolicy(ctx, source), name, binding, registry, opts.providerURL, opts.providerAPIKey,
		newPathConsent(), vars, opts.forcedSkills, opts.planMode, opts.autoSkills)
	if err != nil {
		return err
	}
	defer func() { runErr = errors.Join(runErr, tc.Close()) }()
	if err := bindResumePreflightVersionContext(ctx, tc.session, false); err != nil {
		return err
	}
	var plan *team.ResultPayloadReconciliation
	if selection.preview {
		plan, err = tc.coordinator.AssessResultPayloadReconciliation(ctx, source, scope.task, scope.attempt, public)
	} else {
		plan, err = tc.coordinator.ApplyResultPayloadReconciliation(ctx, source, scope.run, scope.task, scope.attempt, public, selection.planHash)
	}
	if err != nil {
		return err
	}
	if plan.RunID != scope.run {
		return fmt.Errorf("accepted payload reconciliation target belongs to a different run")
	}
	if format == "json" {
		return json.NewEncoder(command.OutOrStdout()).Encode(plan)
	}
	_, err = fmt.Fprintf(command.OutOrStdout(), "Task %s attempt %d, accepted payload %s, plan %s\n", plan.TaskID, plan.Attempt, plan.AcceptedSHA256, plan.PlanSHA256)
	return err
}
