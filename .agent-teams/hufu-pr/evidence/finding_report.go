package main

import (
	"encoding/json"
	"fmt"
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

// A report that fits GitHub's body limit and the runtime output limit complete
// is published complete. Only a report that does not is cut to the fixed
// section allowances, which leave room for the header, publication marker,
// omission notices, missing-patch list, and JSON output envelope.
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

// reportBudget is the allowance of each section, in reportCost units.
type reportBudget struct {
	findings, modelReports, modelPart, limitations int
}

const unbounded = 1 << 30

var (
	completeReport = reportBudget{findings: unbounded, modelReports: unbounded, modelPart: unbounded, limitations: unbounded}
	boundedReport  = reportBudget{findings: maxFindingChars, modelReports: maxModelReportChars, modelPart: maxModelPartChars, limitations: maxLimitationChars}
)

// reportFits reports whether the report can be published as it is: with its
// marker and the missing-patch list, or maxMissingPatchChars of a longer list,
// it is within GitHub's body limit, and its completion output is within the
// runtime output limit.
func reportFits(scope prScope, report string) bool {
	body := reviewMarker(scope.Requested.Number) + "\n\n" + strings.TrimSpace(report)
	patches := utf8.RuneCountInString(missingPatchSection(scope.UnavailableFiles, unbounded))
	if patches > maxMissingPatchChars {
		patches = maxMissingPatchChars
	}
	if utf8.RuneCountInString(body)+patches > maxBodyChars {
		return false
	}
	encoded, err := json.MarshalIndent(map[string]any{"review_completion": map[string]any{"passed": true, "report": report}}, "", "  ")
	return err == nil && len(encoded) <= maxCompletionBytes
}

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
	report, err := renderReviewWithin(scope, discovery, decisions, completeReport)
	if err != nil || reportFits(scope, report) {
		return report, err
	}
	return renderReviewWithin(scope, discovery, decisions, boundedReport)
}

func renderReviewWithin(scope prScope, discovery discoveryResults, decisions map[string]findingDecision, budget reportBudget) (string, error) {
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
		if count := writeFindingRows(&report, rows, labels, budget.findings); count > 0 {
			notes = append(notes, fmt.Sprintf("Findings omitted from the published body: %d (size budget reached).", count))
		}
		notes = append(notes, writeModelReports(&report, scope, discovery.Parts, budget)...)
	case operationReadiness:
		if scope.ReadinessSignals == nil || (scope.Readiness != "ready" && scope.Readiness != "blocked" && scope.Readiness != "undetermined") {
			return "", fmt.Errorf("missing verified PR readiness signals")
		}
		writeReadinessReport(&report, scope, labels["readiness"])
	default:
		block, shortened := modelReportBlock(discovery.Report, budget.modelPart)
		if shortened {
			notes = append(notes, "The report was truncated in the published body (size budget reached).")
		}
		fmt.Fprintf(&report, "\n%s", block)
	}
	writeLimitations(&report, labels["limitations"], limits, notes, budget.limitations)
	return report.String(), nil
}

func writeFindingRows(report *strings.Builder, rows map[string][]*reviewReportRow, labels map[string]string, remaining int) int {
	omitted := 0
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

func writeModelReports(report *strings.Builder, scope prScope, parts []discoveryPart, budget reportBudget) []string {
	remaining, shortened, omitted := budget.modelReports, 0, 0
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
		block, cut := modelReportBlock(part.Report, budget.modelPart)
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

// modelReportBlock renders one model report within limit. A report
// that costs more is cut to its longest prefix of at most modelExcerptRunes
// whose rendered block still fits, in whichever block style keeps more of it.
func modelReportBlock(text string, limit int) (string, bool) {
	text = strings.TrimSpace(normalizeNewlines(text))
	if block := literalRaw(sealSecretKey(text)); reportCost(block) <= limit {
		return block, false
	}
	runes := []rune(text)
	if len(runes) > modelExcerptRunes {
		runes = runes[:modelExcerptRunes]
	}
	best, kept := "", -1
	for _, render := range []func(string) string{indentedLiteral, fencedLiteral} {
		// A sealed prefix can cost more than a longer one, so every length is tried.
		for length := len(runes); length > kept; length-- {
			block := render(sealSecretKey(string(runes[:length])) + "\n[truncated]")
			if reportCost(block) <= limit {
				best, kept = block, length
				break
			}
		}
	}
	return best, true
}

// The report passes through secret redaction after it is rendered. Redaction
// reads the text after a credential key as its value, even on the next line, so
// model text that ends in such a key would have the closing fence or the next
// heading replaced. danglingSecretKey mirrors the key patterns of
// utils.RedactSecrets at the end of a text.
var danglingSecretKey = regexp.MustCompile(`(?i)(?:(?:password|passwd|secret|token|credential|api[_-]?key|access[_-]?key|private[_-]?key)[a-z0-9_.-]*"?\s*[:=]|authorization\s*:\s*(?:bearer|basic))\s*$`)

// sealSecretKey gives a credential key at the end of literal text the value
// redaction would write there, so that nothing after the text is taken for it.
func sealSecretKey(text string) string {
	if danglingSecretKey.MatchString(text) {
		return strings.TrimRight(text, " \t\n") + " [REDACTED]"
	}
	return text
}

func writeLimitations(report *strings.Builder, label string, limits, notes []string, remaining int) {
	if len(limits)+len(notes) == 0 {
		return
	}
	fmt.Fprintf(report, "\n## %s\n\n", reportInline(label, 220))
	for _, note := range notes {
		fmt.Fprintf(report, "- %s\n", note)
	}
	// The item limit is above the encoded size of any limitation the report
	// schema accepts (500 characters), so only the section allowance drops one.
	for i, limitation := range limits {
		line := "- " + reportInline(limitation, 5_200) + "\n"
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
	Sources  []findingSource
	Evidence []string
}

// findingSource is one model that reported a finding and the severity it gave.
type findingSource struct {
	Model, Severity string
}

// addSource records the model and severity of one merged candidate. The row
// shows the highest severity any model gave, whatever order the models ran in.
func (row *reviewReportRow) addSource(model, severity string) {
	if severityRank[severity] > severityRank[row.Item.Severity] {
		row.Item.Severity = severity
	}
	source := findingSource{Model: model, Severity: severity}
	for _, existing := range row.Sources {
		if existing == source {
			return
		}
	}
	if model != "" {
		row.Sources = append(row.Sources, source)
	}
}

var severityRank = map[string]int{"info": 1, "warning": 2, "error": 3}

// severitiesDiffer reports whether the models behind a row disagree on severity.
func (row *reviewReportRow) severitiesDiffer() bool {
	for _, source := range row.Sources {
		if source.Severity != row.Item.Severity {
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
		row.addSource(candidate.Model, candidate.Item.Severity)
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

// sealPathEnd percent-escapes the ":" or "=" of a credential key that ends an
// escaped path. Secret redaction would otherwise read the closing delimiter of
// the code span as the value of that key.
func sealPathEnd(path string) string {
	if !danglingSecretKey.MatchString(path) {
		return path
	}
	at := strings.LastIndexAny(path, ":=")
	if path[at] == ':' {
		return path[:at] + "%3A" + path[at+1:]
	}
	return path[:at] + "%3D" + path[at+1:]
}

func writeReviewFinding(report *strings.Builder, row *reviewReportRow, labels map[string]string) {
	item, decision := row.Item, row.Decision
	path := "` " + sealPathEnd(sourcePathEscaper.Replace(item.Path)) + " `"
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
	differ := row.severitiesDiffer()
	for _, source := range row.Sources {
		fmt.Fprintf(report, " · %s", reportInline(source.Model, 210))
		if differ {
			fmt.Fprintf(report, " (%s)", reportInline(source.Severity, 60))
		}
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
// link, and a "www." prefix is broken for the same reason. The escaped colon and
// equals sign also keep secret redaction from reading the Markdown that follows
// inline text as the value of a credential key at its end. Quotes stay as they
// are: an HTML entity for them would be broken by the escaped "#".
var reportMarkdown = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "@", "&#64;", "#", "\\#", ":", "\\:", "=", "\\=", "\\", "\\\\", "`", "\\`", "*", "\\*", "_", "\\_", "[", "\\[", "]", "\\]", "~", "\\~")

// leadingMarker finds the start of a list item or heading underline, which would
// open a Markdown block when the text follows a "- " bullet.
var (
	leadingBullet  = regexp.MustCompile(`^[-+]`)
	leadingOrdinal = regexp.MustCompile(`^(\d+)([.)])`)
)

var wwwPrefix = regexp.MustCompile(`(?i)(www)\.`)

// Bound the JSON-encoded presentation, including HTML and Markdown escaping.
// The discovery and verification results retain the full text for every row.
func reportInline(value string, limit int) string {
	value = wwwPrefix.ReplaceAllString(reportMarkdown.Replace(strings.Join(strings.Fields(value), " ")), `${1}\.`)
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
