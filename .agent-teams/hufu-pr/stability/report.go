package main

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
)

// writeReport renders the statistics as Markdown. Everything it prints
// comes from records, samples, settings and annotations, none of which
// carry prompts, paths, account names or model text.
func writeReport(w io.Writer, sum Summary, settings *Settings, quality *Quality) error {
	var b strings.Builder
	samples := len(sum.Samples.Targets)
	b.WriteString("# hufu-pr read-only review stability\n\n")
	b.WriteString("## Status\n\n")
	b.WriteString("- Measurement tool: checked by the offline tests of this package; see the usage guide for the command.\n")
	for _, g := range sum.Groups {
		fmt.Fprintf(&b, "- %s: live first executions %d of %d sample targets; suggested thresholds %s.\n", g.Version, g.Live, samples, g.verdict(samples))
	}
	fmt.Fprintf(&b, "- Suggested thresholds: direct completion at least %d%%, cumulative completion with automatic repair at least %d%%.\n", directThreshold, cumulativeThreshold)
	fmt.Fprintf(&b, "- Duplicate records ignored: %d. Records outside the sample set ignored: %d.\n\n", sum.Duplicates, sum.Outside)

	writeSettings(&b, sum.Samples, settings)
	for _, g := range sum.Groups {
		writeGroup(&b, g)
	}
	writeQuality(&b, quality)
	if _, err := io.WriteString(w, b.String()); err != nil {
		return fmt.Errorf("writing report: %w", err)
	}
	return nil
}

func writeSettings(b *strings.Builder, set SampleSet, settings *Settings) {
	b.WriteString("## Samples and settings\n\n")
	fmt.Fprintf(b, "- Repository: %s. Targets: %d. Selected on %s.\n", set.Repository, len(set.Targets), set.SelectedOn)
	fmt.Fprintf(b, "- Selection: %s\n", set.Selection)
	if settings == nil {
		b.WriteString("- Settings: not supplied; versions below come from the records.\n\n")
		return
	}
	fmt.Fprintf(b, "- Settings %s, started %s. Publication disabled (`pr.publish-review=false`).\n", settings.ID, settings.StartedOn)
	fmt.Fprintf(b, "- Hufu: %s. Team revision: %s.\n", orUnknown(settings.HufuVersion), orUnknown(settings.TeamRevision))
	fmt.Fprintf(b, "- Models for dual-model targets: %s. Other targets use the configured default route; each run records the routes it used.\n", orUnknown(strings.Join(settings.ReviewModels, ", ")))
	fmt.Fprintf(b, "- Limits per run: %d tokens, %d seconds. Whole benchmark: %d tokens, %d seconds.\n\n", settings.RunTokens, settings.RunSeconds, settings.TokenBudget, settings.SecondsBudget)
}

func writeGroup(b *strings.Builder, g Group) {
	fmt.Fprintf(b, "## %s\n\n", g.Version)
	fmt.Fprintf(b, "- Direct completion on the first execution: %s\n", g.Direct)
	fmt.Fprintf(b, "- Cumulative completion including automatic repair in the same run: %s\n", g.Cumulative)
	fmt.Fprintf(b, "- Success of first executions that entered automatic repair: %s\n", g.RepairSuccess)
	fmt.Fprintf(b, "- Completed work executed again by follow-up runs: %s; follow-up runs without task routes: %d\n", g.Redo, g.RedoMissing)
	fmt.Fprintf(b, "- First execution duration (ms): %s\n", g.Duration)
	fmt.Fprintf(b, "- First execution tokens: %s\n", g.Tokens)
	fmt.Fprintf(b, "- First execution task retries: %s\n\n", g.Retries)

	routes := map[string]bool{}
	for _, t := range g.Targets {
		if t.First != nil {
			for _, m := range t.First.Models {
				routes[m] = true
			}
		}
	}
	fmt.Fprintf(b, "Routes used by first executions: %s\n\n", orUnknown(strings.Join(slices.Sorted(maps.Keys(routes)), ", ")))

	b.WriteString("| Category | Targets |\n|---|---:|\n")
	for _, cat := range []string{catDirect, catAutoRepaired, catRepairUnknown, catCompletedLater, catIncomplete, catUndetermined, catFirstMissing, catNotReadOnly, catNotRun} {
		fmt.Fprintf(b, "| %s | %d |\n", cat, g.Counts[cat])
	}

	b.WriteString("\nFirst executions that did not complete, by stage and reason:\n\n")
	if len(g.Blocks) == 0 {
		b.WriteString("- none recorded\n")
	}
	for _, blk := range g.Blocks {
		fmt.Fprintf(b, "- %s / %s: %d\n", blk.Stage, blk.Reason, blk.Count)
	}

	b.WriteString("\nMissing data:\n\n")
	if len(g.Missing) == 0 {
		b.WriteString("- none\n")
	}
	for _, m := range g.Missing {
		fmt.Fprintf(b, "- %s\n", m)
	}

	b.WriteString("\nTargets that must be reported individually:\n\n")
	for _, t := range g.Targets {
		if t.Sample.MustReport {
			fmt.Fprintf(b, "- %s: %s%s\n", t.Target, t.Category, runNote(t))
		}
	}

	b.WriteString("\n| Target | Classes | Original base / head | Reviewed base / head | Category | First run | Outcome | Repairs | Runs |\n|---|---|---|---|---|---|---|---|---:|\n")
	for _, t := range g.Targets {
		reviewed, run, outcome, repairs := "not run", "", "", ""
		if f := t.First; f != nil {
			reviewed = shaPair(f.BaseSHA, f.HeadSHA)
			// A SHA the review did not record is unknown, not different.
			if (f.BaseSHA != "" && f.BaseSHA != t.Sample.OriginalBaseSHA) || (f.HeadSHA != "" && f.HeadSHA != t.Sample.OriginalHeadSHA) {
				reviewed += " (differs)"
			}
			run, outcome = f.RunID, orUnknown(f.Outcome)
			repairs = "unknown"
			if f.RepairsAttempted != nil && f.RepairsSucceeded != nil {
				repairs = fmt.Sprintf("%d/%d", *f.RepairsSucceeded, *f.RepairsAttempted)
			}
		}
		fmt.Fprintf(b, "| %s | %s | %s | %s | %s | %s | %s | %s | %d |\n", t.Target, strings.Join(t.Sample.Classes, ", "),
			shaPair(t.Sample.OriginalBaseSHA, t.Sample.OriginalHeadSHA), reviewed, t.Category, run, outcome, repairs, t.Runs)
	}
	b.WriteString("\n")
}

func runNote(t TargetResult) string {
	if t.First == nil {
		return ""
	}
	note := fmt.Sprintf(" (first run %s, outcome %s", t.First.RunID, orUnknown(t.First.Outcome))
	if t.Later != nil {
		note += fmt.Sprintf("; completed by %s run %s", orUnknown(t.Later.Intervention), t.Later.RunID)
	}
	return note + ")"
}

func shaPair(base, head string) string {
	if base == "" && head == "" {
		return "unknown"
	}
	return orUnknown(shortSHA(base)) + " / " + orUnknown(shortSHA(head))
}

func writeQuality(b *strings.Builder, q *Quality) {
	b.WriteString("## Review quality against independent annotation\n\n")
	if q == nil {
		b.WriteString("No annotation file was supplied. Review quality is not assessed, and completion alone says nothing about defects.\n")
		return
	}
	fmt.Fprintf(b, "- Annotated runs assessed: %d (of which the annotator and the review both found nothing: %d)\n", len(q.Assessed), q.ZeroFound)
	fmt.Fprintf(b, "- Confirmed findings: %d. False positives: %d. Missed findings: %d. Undetermined: %d.\n", q.Confirmed, q.FalsePositives, q.Missed, q.Undetermined)
	fmt.Fprintf(b, "- Repeated identical annotations ignored: %d.\n", q.Duplicates)
	fmt.Fprintf(b, "- Findings with lost evidence: %d. Confirmed findings with a changed severity: %d; severity not comparable: %d.\n", q.EvidenceLost, q.SeverityChanged, q.SeverityUnknown)
	b.WriteString("\nAnnotation scope:\n\n")
	for _, a := range q.Assessed {
		fmt.Fprintf(b, "- %s run %s: %s\n", a.Target, a.RunID, a.Scope)
	}
	if len(q.Assessed) == 0 {
		b.WriteString("- none\n")
	}
	b.WriteString("\nAnnotated runs not assessed:\n\n")
	for _, n := range q.NotAssessed {
		fmt.Fprintf(b, "- %s\n", n)
	}
	if len(q.NotAssessed) == 0 {
		b.WriteString("- none\n")
	}
}
