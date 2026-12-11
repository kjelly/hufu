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

// The published report keeps everything that fits GitHub's body limit and the
// runtime output limit. Content is left out only when it does not fit, in the
// order set by fitReport.
const (
	maxBodyChars       = 65_536
	maxCompletionBytes = 256 * 1024 // canonical runtime action outputs

	// Limitations within this allowance are placed before findings and reports.
	maxLimitationChars = 5_000
	// A longer model report is cut to an excerpt while space is short.
	maxModelPartChars = 3_000
	modelExcerptRunes = 1_000
)

// reportCost measures text against both limits at once: its character count,
// or its JSON-encoded size scaled to the same budget, whichever is larger.
// Characters such as < > & are six bytes once encoded, so text made of them
// costs more than its length.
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
	draft := reportDraft{limitLabel: reportInline(labels["limitations"], 220)}
	// The item limit is above the encoded size of any limitation the report
	// schema accepts (500 characters), so a listed limitation is complete.
	for _, limitation := range limits {
		draft.limits = append(draft.limits, "- "+reportInline(limitation, 5_200)+"\n")
	}
	var header strings.Builder
	fmt.Fprintf(&header, "%s\n\n%s `%s` · %s `%s`\n", scope.URL, reportInline(labels["head"], 120), scope.HeadSHA, reportInline(labels["base"], 120), scope.BaseSHA)
	switch scope.Requested.Action {
	case operationReview:
		rows, err := groupedReviewFindings(selected, decisions)
		if err != nil {
			return "", err
		}
		draft.rows = findingRowEntries(&header, rows, labels)
		draft.parts = modelReportParts(scope, discovery.Parts)
	case operationReadiness:
		if scope.ReadinessSignals == nil || (scope.Readiness != "ready" && scope.Readiness != "blocked" && scope.Readiness != "undetermined") {
			return "", fmt.Errorf("missing verified PR readiness signals")
		}
		writeReadinessReport(&header, scope, labels["readiness"])
	default:
		draft.single = true
		draft.parts = []reportPart{{heading: "\n", text: strings.TrimSpace(normalizeNewlines(discovery.Report))}}
	}
	draft.header = header.String()
	return fitReport(scope, draft), nil
}

// findingRowEntries renders the finding rows in priority order. The first row
// of a section carries the section heading. The notice of a review without
// actionable findings goes to the header, which is always published.
func findingRowEntries(header *strings.Builder, rows map[string][]*reviewReportRow, labels map[string]string) []string {
	var entries []string
	for _, section := range []string{"actionable", "low_priority", "inconclusive", "refuted"} {
		heading := fmt.Sprintf("\n## %s\n\n", reportInline(labels[section], 220))
		if section == "actionable" && len(rows[section]) == 0 {
			header.WriteString(heading + reportInline(labels["no_actionable"], 220) + "\n")
		}
		for _, row := range rows[section] {
			var entry strings.Builder
			entry.WriteString(heading)
			writeReviewFinding(&entry, row, labels)
			entries = append(entries, entry.String())
			heading = ""
		}
	}
	return entries
}

func modelReportParts(scope prScope, parts []discoveryPart) []reportPart {
	var reports []reportPart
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
		reports = append(reports, reportPart{heading: fmt.Sprintf("\n## %s\n\n", reportInline(heading, 220)),
			text: strings.TrimSpace(normalizeNewlines(part.Report))})
	}
	return reports
}

// excerptBlock renders the longest prefix of text, of at most
// modelExcerptRunes, whose literal block satisfies fits, in whichever block
// style keeps more of it. It reports false when no prefix fits.
func excerptBlock(text string, fits func(block string) bool) (string, bool) {
	runes := []rune(text)
	if len(runes) > modelExcerptRunes {
		runes = runes[:modelExcerptRunes]
	}
	best, kept := "", -1
	for _, render := range []func(string) string{indentedLiteral, fencedLiteral} {
		// A sealed prefix can cost more than a longer one, so every length is tried.
		for length := len(runes); length > kept; length-- {
			block := render(sealSecretKey(string(runes[:length])) + "\n[truncated]")
			if fits(block) {
				best, kept = block, length
				break
			}
		}
	}
	return best, kept >= 0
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

// Preserve the exact locator in Markdown. Delimiters and HTML characters use
// percent escapes while internal spaces remain in the code span. A percent sign
// is escaped only where a reader would otherwise decode it, before two
// hexadecimal digits, so decoding the escapes gives back the path.
var sourcePathEscapes = map[byte]string{'`': "%60", '&': "%26", '<': "%3C", '>': "%3E", '\n': "%0A", '\r': "%0D", '\t': "%09"}

func escapeSourcePath(path string) string {
	sealed := map[int]bool{}
	for _, pattern := range []*regexp.Regexp{pathSecretKey, pathAuthorization} {
		for _, match := range pattern.FindAllStringSubmatchIndex(path, -1) {
			sealed[match[2]] = true
		}
	}
	var out strings.Builder
	for i := 0; i < len(path); i++ {
		c := path[i]
		if escaped, found := sourcePathEscapes[c]; found {
			out.WriteString(escaped)
		} else if sealed[i] {
			fmt.Fprintf(&out, "%%%02X", c)
		} else if c == '%' && i+2 < len(path) && isHexDigit(path[i+1]) && isHexDigit(path[i+2]) {
			out.WriteString("%25")
		} else {
			out.WriteByte(c)
		}
	}
	return out.String()
}

// Secret redaction reads what follows a credential key as its value. In the
// rendered path that can be text the path itself does not have there: the
// escape of a tab or line break, or the closing delimiter of the code span.
// These patterns find the ":" or "=" of such a key in the unescaped path, the
// first after a key name and the second in an authorization header, so that it
// is percent-escaped and redaction leaves the locator as it is.
var (
	pathSecretKey     = regexp.MustCompile(`(?i)(?:password|passwd|secret|token|credential|api[_-]?key|access[_-]?key|private[_-]?key)[a-z0-9_.-]*"?\s*([:=])(?:\s*$|[ ]*[\t\n\r])`)
	pathAuthorization = regexp.MustCompile(`(?i)authorization\s*(:)\s*(?:bearer|basic)\s*$`)
)

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func writeReviewFinding(report *strings.Builder, row *reviewReportRow, labels map[string]string) {
	item, decision := row.Item, row.Decision
	path := "` " + escapeSourcePath(item.Path) + " `"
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
