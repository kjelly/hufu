package main

import (
	"fmt"
	"io"
	"text/tabwriter"

	"github.com/spf13/cobra"

	inspectpkg "github.com/kjelly/hufu/internal/inspect"
)

func newInspectControlDecisionsCommand(options *inspectCLIOptions) *cobra.Command {
	var allBranches bool
	command := &cobra.Command{
		Use:   "control-decisions [run-id]",
		Short: "Summarize runtime control decision observations and recorded primitive transports",
		Long: `Summarize historical control_decision_observed events and recorded
decision_primitive_* runtime/helper decisions (effective backend, model,
timeout, and field sources) across every run in the branch lineage, every branch
(--all-branches; each --new run starts a new branch), or one run.
Confidence is the decision model's raw probability, not a calibrated accuracy;
backend sidecar reports none.`,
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
			query.AllBranches = allBranches
			envelope, inspectErr := inspectpkg.InspectControlDecisions(command.Context(), query)
			return finishInspect(command, format, envelope, inspectErr)
		},
	}
	command.Flags().BoolVar(&allBranches, "all-branches", false, "Aggregate every branch in the workspace, including earlier --new sessions")
	return command
}

func renderInspectControlDecisionsText(writer io.Writer, query inspectpkg.InspectQuery, data inspectpkg.ControlDecisionsData) error {
	scope := "all runs"
	if query.RunID != "" {
		scope = "run " + safeOverviewValue(query.RunID)
	}
	branch := "branch " + safeOverviewValue(valueOrUnavailable(query.BranchID))
	if data.Scope == "all_branches" {
		branch = "all branches"
	}
	if _, err := fmt.Fprintf(writer, "Control decisions (%s, %s)\n", scope, branch); err != nil {
		return err
	}
	if len(data.Summaries) == 0 && len(data.Decisions) == 0 {
		_, err := fmt.Fprintln(writer, "No control decision observations.")
		return err
	}
	if len(data.Summaries) > 0 {
		table := tabwriter.NewWriter(writer, 0, 4, 2, ' ', 0)
		if _, err := fmt.Fprintln(table, "POINT\tMODE\tBACKEND\tCALLS\tAGREED\tBELOW-THRESHOLD\tERRORS\tMEAN-CONF\tP50/P95 MS\tAPPLIED decision/safe/existing"); err != nil {
			return err
		}
		for _, summary := range data.Summaries {
			if _, err := fmt.Fprintf(table, "%s\t%s\t%s\t%d\t%d/%d\t%d\t%d\t%.3f\t%d/%d\t%d/%d/%d\n",
				safeOverviewValue(summary.Point), safeOverviewValue(summary.Mode), safeOverviewValue(summary.Backend), summary.Calls, summary.Agreed, summary.Compared,
				summary.BelowThreshold, summary.Errors, summary.MeanConfidence, summary.P50MS, summary.P95MS,
				summary.AppliedPrimitive, summary.AppliedSafeDefault, summary.AppliedLegacy); err != nil {
				return err
			}
		}
		if err := table.Flush(); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(writer, "Confidence is the decision model's raw probability, not a calibrated accuracy; backend sidecar reports none."); err != nil {
			return err
		}
	}
	if len(data.Decisions) > 0 {
		if len(data.Summaries) > 0 {
			if _, err := fmt.Fprintln(writer); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintln(writer, "Recorded decisions"); err != nil {
			return err
		}
		table := tabwriter.NewWriter(writer, 0, 4, 2, ' ', 0)
		if _, err := fmt.Fprintln(table, "DECISION\tSTATUS\tBACKEND\tMODEL\tTIMEOUT\tSOURCES"); err != nil {
			return err
		}
		for _, record := range data.Decisions {
			timeout := "-"
			sources := "-"
			if record.Transport != nil {
				timeout = record.Transport.Timeout.String()
				sources = formatDecisionTransportSources(record.Transport.Sources)
			}
			if _, err := fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\n",
				safeOverviewValue(record.Name), safeOverviewValue(record.Status),
				safeOverviewValue(valueOrUnavailable(record.Backend)), safeOverviewValue(valueOrUnavailable(record.Model)),
				safeOverviewValue(timeout), safeOverviewValue(sources)); err != nil {
				return err
			}
		}
		if err := table.Flush(); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(writer, "Note: decision-runtime sets shared transport; control-decisions (mode: active / min-confidence) governs only the four control points unless overridden per point."); err != nil {
			return err
		}
	}
	return nil
}
