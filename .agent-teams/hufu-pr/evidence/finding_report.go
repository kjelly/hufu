package main

import (
	"encoding/json"
	"fmt"
	"html"
	"strings"
	"unicode/utf8"
)

var reviewLabels = map[string]string{
	"head":          "Head",
	"base":          "Base",
	"old":           "old",
	"source_paths":  "Source paths",
	"actionable":    "Actionable findings",
	"no_actionable": "No actionable findings confirmed.",
	"low_priority":  "Low-priority observations",
	"inconclusive":  "Inconclusive candidates",
	"refuted":       "Refuted candidates",
	"limitations":   "Evidence limitations",
	"trigger":       "Trigger",
	"impact":        "Impact",
	"evidence":      "Verification evidence",
	"readiness":     "Readiness from observed GitHub signals",
}

const maxReportLimitations = 60

func effectiveResponseLanguage(scope prScope) string {
	if scope.ResponseLanguage == "" {
		return "en"
	}
	return scope.ResponseLanguage
}

// reportBudget bounds the optional, model-sized parts of the report so the
// published body stays under GitHub's limit.
type reportBudget struct {
	partChars int // total characters of literal model reports
	pathBytes int // total escaped bytes of exact observation paths
}

// maxReportChars leaves headroom under GitHub's 65,536-character body limit for
// the missing-patch section appended at publication.
const maxReportChars = 60000

// renderFindingReview renders the report with the largest budget that keeps it
// under maxReportChars, dropping optional model text and exact observation
// paths progressively. Dropped content is named in the Limitations section.
func renderFindingReview(scope prScope, discovery discoveryResults, decisions map[string]findingDecision) (string, error) {
	var text string
	for _, budget := range []reportBudget{{40000, 8 << 10}, {12000, 0}, {0, 0}} {
		var err error
		if text, err = renderFindingReviewWithin(scope, discovery, decisions, budget); err != nil {
			return "", err
		}
		if utf8.RuneCountInString(text) <= maxReportChars {
			break
		}
	}
	return text, nil
}

func renderFindingReviewWithin(scope prScope, discovery discoveryResults, decisions map[string]findingDecision, budget reportBudget) (string, error) {
	selected, omitted := selectVerificationCandidates(discovery.Candidates)
	if len(decisions) != len(selected) {
		return "", fmt.Errorf("finding decisions do not cover all review candidates")
	}
	labels := reviewLabels
	if language := effectiveResponseLanguage(scope); language != "en" {
		labels = discovery.Labels
		for name := range reviewLabels {
			if strings.TrimSpace(labels[name]) == "" {
				return "", fmt.Errorf("missing PR report label %q for %s", name, language)
			}
		}
	}
	var report strings.Builder
	fmt.Fprintf(&report, "%s\n\n%s `%s` · %s `%s`\n", scope.URL, reportInline(labels["head"], 120), scope.HeadSHA, reportInline(labels["base"], 120), scope.BaseSHA)
	pathsDropped, partsOmitted, partChars := 0, 0, 0
	switch scope.Requested.Action {
	case operationReview:
		if len(discovery.Candidates) == 0 {
			for _, part := range discovery.Parts {
				if strings.TrimSpace(part.Report) == "" {
					continue
				}
				heading := part.Key
				if scope.EvidenceParts > 1 {
					heading = "Evidence part " + part.Part
				}
				if part.Model != "" {
					heading = fmt.Sprintf("%s (%s)", heading, part.Model)
				}
				block := literalBlock(part.Report)
				if partChars += utf8.RuneCountInString(block); partChars > budget.partChars {
					partsOmitted++
					block = ""
				}
				fmt.Fprintf(&report, "\n## %s\n\n%s", reportInline(heading, 220), block)
			}
		}
		rows, err := groupedReviewFindings(selected, decisions)
		if err != nil {
			return "", err
		}
		paths := reportPaths{limit: budget.pathBytes}
		for _, section := range []string{"actionable", "low_priority", "inconclusive", "refuted"} {
			if len(rows[section]) == 0 && section != "actionable" {
				continue
			}
			fmt.Fprintf(&report, "\n## %s\n\n", reportInline(labels[section], 220))
			if len(rows[section]) == 0 {
				fmt.Fprintf(&report, "%s\n", reportInline(labels["no_actionable"], 220))
			}
			for _, row := range rows[section] {
				writeReviewFinding(&report, row, labels, &paths)
			}
		}
		pathsDropped = paths.dropped
		if len(paths.list) > 0 {
			fmt.Fprintf(&report, "\n## %s\n\n", reportInline(labels["source_paths"], 220))
			for index, path := range paths.list {
				fmt.Fprintf(&report, "%d. ` %s `\n", index+1, path)
			}
		}
	case operationReadiness:
		if scope.ReadinessSignals == nil || (scope.Readiness != "ready" && scope.Readiness != "blocked" && scope.Readiness != "undetermined") {
			return "", fmt.Errorf("missing verified PR readiness signals")
		}
		writeReadinessReport(&report, scope, labels["readiness"])
	default:
		fmt.Fprintf(&report, "\n%s", literalBlock(discovery.Report))
	}
	limits, err := boundedReportLimitations(scope, discovery, len(selected), omitted)
	if err != nil {
		return "", err
	}
	if partsOmitted > 0 {
		limits = append(limits, fmt.Sprintf("Model reports omitted from the published body: %d (size budget reached).", partsOmitted))
	}
	if dropped := pathsDropped; dropped > 0 {
		limits = append(limits, fmt.Sprintf("Exact source paths omitted from report for %d unverified observations (path budget reached).", dropped))
	}
	if len(limits) > 0 {
		fmt.Fprintf(&report, "\n## %s\n\n", reportInline(labels["limitations"], 220))
		for _, limitation := range limits {
			fmt.Fprintf(&report, "- %s\n", reportInline(limitation, 440))
		}
	}
	return report.String(), nil
}

func boundedReportLimitations(scope prScope, discovery discoveryResults, verifiedCount, omittedCount int) ([]string, error) {
	required, err := scopeReviewLimitations(scope, discovery)
	if err != nil {
		return nil, err
	}
	if omittedCount > 0 {
		required = append(required, fmt.Sprintf(
			"Finding verification budget cap reached: verified %d of %d discovery candidates (%d unverified).",
			verifiedCount, verifiedCount+omittedCount, omittedCount,
		))
	}
	seen := make(map[string]bool, len(required)+maxReportLimitations)
	var limits []string
	for _, item := range required {
		if !seen[item] {
			seen[item] = true
			limits = append(limits, item)
		}
	}
	if scope.Requested.Action != operationReadiness {
		kept := 0
		omittedLimits := 0
		for _, item := range discovery.Limitations {
			if seen[item] {
				continue
			}
			seen[item] = true
			if kept < maxReportLimitations {
				limits = append(limits, item)
				kept++
			} else {
				omittedLimits++
			}
		}
		if omittedLimits > 0 {
			limits = append(limits, fmt.Sprintf("Additional discovery limitations omitted from report: %d.", omittedLimits))
		}
	}
	return limits, nil
}

func reviewLimitations(scope prScope, discovery discoveryResults) ([]string, error) {
	limits, err := scopeReviewLimitations(scope, discovery)
	if err != nil {
		return nil, err
	}
	if scope.Requested.Action != operationReadiness {
		limits = append(limits, discovery.Limitations...)
	}
	return limits, nil
}

func scopeReviewLimitations(scope prScope, discovery discoveryResults) ([]string, error) {
	var limits []string
	if effectiveResponseLanguage(scope) == "en" {
		limits = append(limits, scope.Gaps...)
	} else {
		if len(scope.Gaps) != len(scope.GapFacts) {
			return nil, fmt.Errorf("translated PR evidence gaps do not cover the verified scope")
		}
		for _, gap := range scope.GapFacts {
			label := strings.TrimSpace(discovery.GapLabels[gap.Kind])
			if label == "" {
				return nil, fmt.Errorf("missing translation for verified PR evidence gap %q", gap.Kind)
			}
			for _, count := range gap.Counts {
				label += fmt.Sprintf(" · %d", count)
			}
			limits = append(limits, label)
		}
	}
	return limits, nil
}

func writeReadinessReport(report *strings.Builder, scope prScope, label string) {
	signals := scope.ReadinessSignals
	fmt.Fprintf(report, "\n## %s\n\n**%s**\n\n", reportInline(label, 220), scope.Readiness)
	fmt.Fprintf(report, "- `state` %q · `isDraft` %t · `mergeable` %q · `mergeStateStatus` %q · `reviewDecision` %q\n",
		reportInline(signals.State, 100), signals.Draft, reportInline(signals.Mergeable, 100),
		reportInline(signals.MergeState, 100), reportInline(signals.ReviewDecision, 100))
	fmt.Fprintf(report, "- `unresolved_threads` %d · `thread_coverage_complete` %t\n", signals.Unresolved, signals.ThreadsComplete)
	fmt.Fprintf(report, "- `checks` · `passed` %d · `failed` %d · `pending` %d · `other` %d\n",
		scope.Checks.Passed, scope.Checks.Failed, scope.Checks.Pending, scope.Checks.Other)
}

type reviewReportRow struct {
	Item     finding
	Decision findingDecision
	Models   []string
	Evidence []string
}

func (row *reviewReportRow) hasModel(model string) bool {
	for _, existing := range row.Models {
		if existing == model {
			return true
		}
	}
	return false
}

func groupedReviewFindings(candidates []reviewCandidate, decisions map[string]findingDecision) (map[string][]*reviewReportRow, error) {
	type claim struct {
		Path, Side, Title, Trigger, Impact string
		Line                               int
	}
	rows := map[string][]*reviewReportRow{}
	shared := map[claim]*reviewReportRow{}
	for _, candidate := range candidates {
		decision, ok := decisions[candidate.ID]
		if !ok {
			return nil, fmt.Errorf("missing decision for finding %s", candidate.ID)
		}
		row := &reviewReportRow{Item: candidate.Item, Decision: decision}
		if decision.Disposition == "actionable" {
			line, _ := sourceLine(candidate.Item.Line)
			side := candidate.Item.Side
			if side == "" {
				side = "new"
			}
			key := claim{Path: candidate.Item.Path, Side: side, Line: line, Title: reviewClaimText(decision.Title),
				Trigger: reviewClaimText(decision.Trigger), Impact: reviewClaimText(decision.Impact)}
			if existing, ok := shared[key]; ok {
				row = existing
			} else {
				shared[key] = row
				rows[decision.Disposition] = append(rows[decision.Disposition], row)
			}
		} else {
			rows[decision.Disposition] = append(rows[decision.Disposition], row)
		}
		if candidate.Model != "" && !row.hasModel(candidate.Model) {
			row.Models = append(row.Models, candidate.Model)
		}
		row.Evidence = append(row.Evidence, decision.Evidence...)
	}
	return rows, nil
}

func reviewClaimText(value string) string {
	return strings.Join(strings.Fields(value), " ")
}

// Preserve the exact locator in Markdown. Delimiters and HTML characters
// use reversible percent escapes while internal spaces remain in the code span.
var sourcePathEscaper = strings.NewReplacer("%", "%25", "`", "%60", "&", "%26", "<", "%3C", ">", "%3E", "\n", "%0A", "\r", "%0D", "\t", "%09")

// reportPaths collects exact source paths that do not fit inline. Claim paths
// are always kept; paths of observations that carry no claim share a byte
// budget so the report stays within its output bound.
type reportPaths struct {
	list    []string
	extra   int
	dropped int
	limit   int
}

func (paths *reportPaths) ref(escaped string) string {
	for index, existing := range paths.list {
		if escaped == existing {
			return fmt.Sprintf("`[%d]`", index+1)
		}
	}
	paths.list = append(paths.list, escaped)
	return fmt.Sprintf("`[%d]`", len(paths.list))
}

// observationPath keeps the exact path when the shared budget allows and
// otherwise falls back to the bounded, lossy inline form.
func observationPath(path string, paths *reportPaths) string {
	escaped := sourcePathEscaper.Replace(path)
	if len(escaped) <= 500 {
		return "` " + escaped + " `"
	}
	for _, existing := range paths.list {
		if escaped == existing {
			return paths.ref(escaped)
		}
	}
	if paths.extra+len(escaped) > paths.limit {
		paths.dropped++
		return reportInline(path, 500)
	}
	paths.extra += len(escaped)
	return paths.ref(escaped)
}

func writeReviewFinding(report *strings.Builder, row *reviewReportRow, labels map[string]string, paths *reportPaths) {
	item, decision := row.Item, row.Decision
	path := observationPath(item.Path, paths)
	if decision.Disposition == "actionable" || decision.Disposition == "low_priority" {
		path = exactReportPath(item.Path, paths)
	}
	if line, valid := sourceLine(item.Line); valid && line > 0 {
		path += fmt.Sprintf(":%d", line)
	}
	if item.Side == "old" {
		path += " (" + reportInline(labels["old"], 100) + ")"
	}
	title := item.Summary
	if decision.Disposition == "actionable" {
		title = decision.Title
	}
	fmt.Fprintf(report, "- **%s** · %s · %s", reportInline(title, 280), reportInline(item.Severity, 60), path)
	for _, model := range row.Models {
		fmt.Fprintf(report, " · %s", reportInline(model, 210))
	}
	fmt.Fprintf(report, "\n  ↳ %s (%s", reportInline(decision.Reason, 340), reportInline(labels["evidence"], 100))
	for _, evidence := range row.Evidence {
		fmt.Fprintf(report, " `%s`", evidence)
	}
	report.WriteString(")\n")
	if decision.Disposition == "actionable" {
		fmt.Fprintf(report, "  ↳ %s · %s\n  ↳ %s · %s\n", reportInline(labels["trigger"], 80), reportInline(decision.Trigger, 260),
			reportInline(labels["impact"], 80), reportInline(decision.Impact, 260))
	}
}

// At most maxContextFiles distinct source paths can support verified claims.
func exactReportPath(path string, paths *reportPaths) string {
	escaped := sourcePathEscaper.Replace(path)
	if len(escaped) <= 500 {
		// A padding space at each end preserves paths that start or end in a space.
		return "` " + escaped + " `"
	}
	return paths.ref(escaped)
}

var reportMarkdown = strings.NewReplacer("@", "&#64;", "#", "\\#", "\\", "\\\\", "`", "\\`", "*", "\\*", "_", "\\_", "[", "\\[", "]", "\\]", "~", "\\~")

// Bound the JSON-encoded presentation, including HTML and Markdown escaping.
// The discovery and verification results retain the full text for every row.
func reportInline(value string, limit int) string {
	value = reportMarkdown.Replace(html.EscapeString(strings.Join(strings.Fields(value), " ")))
	encoded, _ := json.Marshal(value)
	if len(encoded) <= limit {
		return value
	}
	runes := []rune(value)
	first, last := 0, len(runes)
	for first < last {
		middle := first + (last-first+1)/2
		encoded, _ := json.Marshal(string(runes[:middle]) + "…")
		if len(encoded) <= limit {
			first = middle
		} else {
			last = middle - 1
		}
	}
	return strings.TrimRight(string(runes[:first]), "\\") + "…"
}
