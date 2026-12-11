package main

import (
	"encoding/json"
	"fmt"
	"html"
	"regexp"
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

func effectiveResponseLanguage(scope prScope) string {
	if scope.ResponseLanguage == "" {
		return "en"
	}
	return scope.ResponseLanguage
}

// Fixed section allowances leave room for the header, publication marker,
// omission notices, and JSON output envelope. Unspent space stays unused.
const (
	maxBodyChars       = 65_536
	maxCompletionBytes = 256 * 1024 // canonical runtime action outputs

	maxFindingChars      = 36_000
	maxModelReportChars  = 18_000
	maxLimitationChars   = 5_000
	maxMissingPatchChars = 3_000
	maxModelPartChars    = 3_000
	modelExcerptRunes    = 1_000
)

// reportCost measures text against both limits at once: its character count,
// or its JSON-encoded size scaled to the same budget, whichever is larger.
// Characters such as < > & are six bytes once encoded, so text made of them
// costs more than its length. The cost of a concatenation never exceeds the
// sum of the costs of its parts.
func reportCost(text string) int {
	cost := utf8.RuneCountInString(text)
	if encoded, err := json.Marshal(text); err == nil {
		if scaled := (len(encoded)*maxBodyChars + maxCompletionBytes - 1) / maxCompletionBytes; scaled > cost {
			return scaled
		}
	}
	return cost
}

func renderFindingReview(scope prScope, discovery discoveryResults, decisions map[string]findingDecision) (string, error) {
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
	limits, err := boundedReportLimitations(scope, discovery, len(selected), omitted)
	if err != nil {
		return "", err
	}
	var report strings.Builder
	fmt.Fprintf(&report, "%s\n\n%s `%s` · %s `%s`\n", scope.URL, reportInline(labels["head"], 120), scope.HeadSHA, reportInline(labels["base"], 120), scope.BaseSHA)
	var notes []string
	switch scope.Requested.Action {
	case operationReview:
		rows, err := groupedReviewFindings(selected, decisions)
		if err != nil {
			return "", err
		}
		if count := writeFindingRows(&report, rows, labels); count > 0 {
			notes = append(notes, fmt.Sprintf("Findings omitted from the published body: %d (size budget reached).", count))
		}
		notes = append(notes, writeModelReports(&report, scope, discovery.Parts)...)
	case operationReadiness:
		if scope.ReadinessSignals == nil || (scope.Readiness != "ready" && scope.Readiness != "blocked" && scope.Readiness != "undetermined") {
			return "", fmt.Errorf("missing verified PR readiness signals")
		}
		writeReadinessReport(&report, scope, labels["readiness"])
	default:
		block, shortened := modelReportBlock(discovery.Report)
		if shortened {
			notes = append(notes, "The report was truncated in the published body (size budget reached).")
		}
		fmt.Fprintf(&report, "\n%s", block)
	}
	writeLimitations(&report, labels["limitations"], limits, notes)
	return report.String(), nil
}

func writeFindingRows(report *strings.Builder, rows map[string][]*reviewReportRow, labels map[string]string) int {
	remaining, omitted := maxFindingChars, 0
	for _, section := range []string{"actionable", "low_priority", "inconclusive", "refuted"} {
		heading := fmt.Sprintf("\n## %s\n\n", reportInline(labels[section], 220))
		if section == "actionable" && len(rows[section]) == 0 {
			heading += reportInline(labels["no_actionable"], 220) + "\n"
			report.WriteString(heading)
			remaining -= reportCost(heading)
		}
		for _, row := range rows[section] {
			if remaining == 0 {
				omitted++
				continue
			}
			var entry strings.Builder
			entry.WriteString(heading)
			writeReviewFinding(&entry, row, labels)
			cost := reportCost(entry.String())
			if cost > remaining {
				remaining = 0
				omitted++
				continue
			}
			report.WriteString(entry.String())
			remaining -= cost
			heading = ""
		}
	}
	return omitted
}

func writeModelReports(report *strings.Builder, scope prScope, parts []discoveryPart) []string {
	remaining, shortened, omitted := maxModelReportChars, 0, 0
	for _, part := range parts {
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
		block, cut := modelReportBlock(part.Report)
		entry := fmt.Sprintf("\n## %s\n\n%s", reportInline(heading, 220), block)
		cost := reportCost(entry)
		if cost > remaining {
			remaining = 0
			omitted++
			continue
		}
		report.WriteString(entry)
		remaining -= cost
		if cut {
			shortened++
		}
	}
	var notes []string
	if shortened > 0 {
		notes = append(notes, fmt.Sprintf("Model reports truncated in the published body: %d (size budget reached).", shortened))
	}
	if omitted > 0 {
		notes = append(notes, fmt.Sprintf("Model reports omitted from the published body: %d (size budget reached).", omitted))
	}
	return notes
}

func modelReportBlock(text string) (string, bool) {
	block := literalBlock(text)
	if reportCost(block) <= maxModelPartChars {
		return block, false
	}
	runes := []rune(strings.TrimSpace(normalizeNewlines(text)))
	if len(runes) > modelExcerptRunes {
		runes = runes[:modelExcerptRunes]
	}
	excerpt := string(runes)
	return indentedLiteral(excerpt + "\n[truncated]"), true
}

func writeLimitations(report *strings.Builder, label string, limits, notes []string) {
	if len(limits)+len(notes) == 0 {
		return
	}
	fmt.Fprintf(report, "\n## %s\n\n", reportInline(label, 220))
	for _, note := range notes {
		fmt.Fprintf(report, "- %s\n", note)
	}
	remaining := maxLimitationChars
	for i, limitation := range limits {
		line := "- " + reportInline(limitation, 1_200) + "\n"
		cost := reportCost(line)
		if cost > remaining {
			fmt.Fprintf(report, "- Limitations omitted from the published body: %d (size budget reached).\n", len(limits)-i)
			break
		}
		report.WriteString(line)
		remaining -= cost
	}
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
	seen := make(map[string]bool, len(required)+len(discovery.Limitations))
	var limits []string
	for _, item := range required {
		if !seen[item] {
			seen[item] = true
			limits = append(limits, item)
		}
	}
	if scope.Requested.Action != operationReadiness {
		for _, item := range discovery.Limitations {
			if !seen[item] {
				seen[item] = true
				limits = append(limits, item)
			}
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

// reportPaths collects exact source paths that do not fit inline; they are
// rendered once in a literal block that the rows refer to by number.
func writeReviewFinding(report *strings.Builder, row *reviewReportRow, labels map[string]string) {
	item, decision := row.Item, row.Decision
	path := "` " + sourcePathEscaper.Replace(item.Path) + " `"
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

// A colon is escaped so that GitHub does not turn a bare URL in model text into a
// link, and a "www." prefix is broken for the same reason.
var reportMarkdown = strings.NewReplacer("@", "&#64;", "#", "\\#", ":", "\\:", "\\", "\\\\", "`", "\\`", "*", "\\*", "_", "\\_", "[", "\\[", "]", "\\]", "~", "\\~")

// leadingMarker finds the start of a list item or heading underline, which would
// open a Markdown block when the text follows a "- " bullet.
var (
	leadingBullet  = regexp.MustCompile(`^[-+=]`)
	leadingOrdinal = regexp.MustCompile(`^(\d+)([.)])`)
)

var wwwPrefix = regexp.MustCompile(`(?i)(www)\.`)

// Bound the JSON-encoded presentation, including HTML and Markdown escaping.
// The discovery and verification results retain the full text for every row.
func reportInline(value string, limit int) string {
	value = wwwPrefix.ReplaceAllString(reportMarkdown.Replace(html.EscapeString(strings.Join(strings.Fields(value), " "))), `${1}\.`)
	value = leadingOrdinal.ReplaceAllString(leadingBullet.ReplaceAllString(value, `\$0`), `${1}\${2}`)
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

// escapePath makes a path safe for one line of a literal block without
// changing it otherwise: a newline is %0A, a carriage return is %0D, and a
// percent sign that a reader could mistake for one of those escapes (it is
// followed by 0A, 0D or 25) is %25. Every other percent sign is kept as is.
func escapePath(path string) string {
	var out strings.Builder
	for i := 0; i < len(path); i++ {
		switch c := path[i]; {
		case c == '\n':
			out.WriteString("%0A")
		case c == '\r':
			out.WriteString("%0D")
		case c == '%' && (strings.HasPrefix(path[i+1:], "0A") || strings.HasPrefix(path[i+1:], "0D") || strings.HasPrefix(path[i+1:], "25")):
			out.WriteString("%25")
		default:
			out.WriteByte(c)
		}
	}
	return out.String()
}
