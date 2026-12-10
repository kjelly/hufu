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

// maxLimitationItemBytes is the encoded size above which one listed limitation
// is shortened. A limitation that cannot fit in the completion at all is the
// only one that can reach it; everything smaller is kept whole (HTML and JSON
// escaping can multiply a character's encoded size by ten) and is subject only
// to the overall budget.
const maxLimitationItemBytes = maxCompletionBytes

func effectiveResponseLanguage(scope prScope) string {
	if scope.ResponseLanguage == "" {
		return "en"
	}
	return scope.ResponseLanguage
}

// The published body must stay under GitHub's 65,536-character limit and, as a
// completion output, under the runtime's JSON byte limit, for any valid input.
// The report spends one shared budget in priority order: findings and the
// source paths they cite first, then model reports (never less than a short
// excerpt each). The limitations and the missing-patch section appended at
// publication reserve only the room they need. What does not fit is named in
// the Limitations section instead of failing the publication.
const (
	// maxBodyChars is GitHub's limit on an issue body, in characters.
	maxBodyChars = 65536
	// maxCompletionBytes is the runtime's limit on the canonical JSON of a
	// task's outputs (maxRuntimeOutputBytes in the team package).
	maxCompletionBytes    = 256 * 1024
	maxLimitationChars    = 3000
	maxMissingPatchChars  = 3000
	minTruncatedPartChars = 200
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

type modelPart struct {
	heading, text string
}

// headingCost is the size of the part's heading line.
func (part modelPart) headingCost() int {
	return reportCost(fmt.Sprintf("\n## %s\n\n", part.heading))
}

// floorCost is the least room the part needs: its heading plus either its whole
// report or an excerpt of minTruncatedPartChars characters and the truncation
// note, whichever is smaller.
func (part modelPart) floorCost() int {
	return part.headingCost() + excerptCost(part.text)
}

func excerptCost(text string) int {
	runes := []rune(strings.TrimSpace(normalizeNewlines(text)))
	if len(runes) <= minTruncatedPartChars {
		return reportCost(literalBlock(text))
	}
	return reportCost(literalBlock(string(runes[:minTruncatedPartChars]) + "\n[truncated]"))
}

// renderFindingReview renders the report that keeps the most content within
// the body limit. The limits are checked on the whole rendered text, so no
// rounding in the section budgets can drop content that fits:
//
//  1. Everything that was reported is tried first.
//  2. Otherwise sections get budgets in priority order, with room reserved for
//     the notes that name what was dropped.
//  3. Any room the measured result leaves over is then handed back to the
//     budgets, as long as the whole text still fits.
func renderFindingReview(scope prScope, discovery discoveryResults, decisions map[string]findingDecision) (string, error) {
	// The missing-patch section is appended at publication only: it counts
	// toward GitHub's character limit but not toward the completion's encoded
	// size, so the two limits are checked separately on the whole text.
	missing := 0
	if len(scope.UnavailableFiles) > 0 {
		missing = utf8.RuneCountInString(missingPatchSection(scope.UnavailableFiles, maxMissingPatchChars))
	}
	// The published body starts with the marker line and a blank line.
	charLimit := maxBodyChars - utf8.RuneCountInString(reviewMarker(scope.Requested.Number)+"\n\n")
	fits := func(text string) bool {
		return utf8.RuneCountInString(text)+missing <= charLimit && encodedSize(text) <= maxCompletionBytes
	}
	// room is how much more content, in budget units, the text could take.
	room := func(text string) int {
		return minInt(charLimit-missing-utf8.RuneCountInString(text), (maxCompletionBytes-encodedSize(text))*maxBodyChars/maxCompletionBytes)
	}
	const unlimited = 1 << 24
	text, err := renderFindingReviewReserving(scope, discovery, decisions, 0, missing, unlimited, charLimit)
	if err != nil || fits(text) {
		return text, err
	}
	var noteReserve int
	for _, noteReserve = range []int{0, noteReserveChars} {
		if text, err = renderFindingReviewReserving(scope, discovery, decisions, noteReserve, missing, 0, charLimit); err != nil {
			return "", err
		}
		if fits(text) {
			break
		}
	}
	if !fits(text) {
		return text, nil
	}
	bonus, size := 0, reportCost(text)
	for step, rounds := room(text), 0; step > 8 && rounds < 10; rounds++ {
		candidate, err := renderFindingReviewReserving(scope, discovery, decisions, noteReserve, missing, bonus+step, charLimit)
		if err != nil {
			return "", err
		}
		if next := reportCost(candidate); fits(candidate) && next >= size {
			text, bonus, size = candidate, bonus+step, next
			step = room(text)
		} else {
			step /= 2
		}
	}
	return text, nil
}

// encodedSize is the size of the task outputs that carry the report, as the
// runtime counts them: the canonical JSON of the outputs map.
func encodedSize(text string) int {
	encoded, err := json.Marshal(map[string]any{"review_completion": map[string]any{"passed": true, "report": text}})
	if err != nil {
		return len(text) * 6
	}
	return len(encoded)
}

// renderFindingReviewReserving renders the report as it is published: the
// publication step trims the completion's report, so surrounding whitespace
// counts toward neither limit.
func renderFindingReviewReserving(scope prScope, discovery discoveryResults, decisions map[string]findingDecision, noteReserve, missing, bonus, charLimit int) (string, error) {
	text, err := renderFindingReviewUntrimmed(scope, discovery, decisions, noteReserve, missing, bonus, charLimit)
	return strings.TrimSpace(text), err
}

func renderFindingReviewUntrimmed(scope prScope, discovery discoveryResults, decisions map[string]findingDecision, noteReserve, missing, bonus, charLimit int) (string, error) {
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
	limits, err := boundedReportLimitations(scope, discovery, len(selected), omitted)
	if err != nil {
		return "", err
	}
	available := charLimit - reportCost(report.String()) - limitationReserve(limits, labels, noteReserve) - missing + bonus
	var notes []string
	switch scope.Requested.Action {
	case operationReview:
		shown, notShown := modelParts(scope, discovery.Parts, available/2)
		rows, err := groupedReviewFindings(selected, decisions)
		if err != nil {
			return "", err
		}
		floor := 0
		for _, part := range shown {
			floor += part.floorCost()
		}
		rowText, rowNotes := renderFindingRows(rows, labels, available-floor)
		partText, partNotes := renderModelParts(shown, available-reportCost(rowText))
		if notShown > 0 {
			partNotes = append(partNotes, fmt.Sprintf("Model reports omitted from the published body: %d (size budget reached).", notShown))
		}
		report.WriteString(partText)
		report.WriteString(rowText)
		notes = append(append(notes, partNotes...), rowNotes...)
	case operationReadiness:
		if scope.ReadinessSignals == nil || (scope.Readiness != "ready" && scope.Readiness != "blocked" && scope.Readiness != "undetermined") {
			return "", fmt.Errorf("missing verified PR readiness signals")
		}
		writeReadinessReport(&report, scope, labels["readiness"])
	default:
		block, truncated := fitLiteral(discovery.Report, available)
		if truncated {
			notes = append(notes, "The report was truncated in the published body (size budget reached).")
		}
		fmt.Fprintf(&report, "\n%s", block)
	}
	limits = append(notes, limits...)
	if len(limits) > 0 {
		fmt.Fprintf(&report, "\n## %s\n\n", reportInline(labels["limitations"], 220))
		used, dropped := 0, 0
		for i, limitation := range limits {
			line := "- " + reportInline(limitation, maxLimitationItemBytes) + "\n"
			if used += reportCost(line); used > maxLimitationChars+bonus {
				// Later lines are over the budget too: they are only counted.
				dropped = len(limits) - i
				break
			}
			report.WriteString(line)
		}
		if dropped > 0 {
			fmt.Fprintf(&report, "- Limitations omitted from the published body: %d (size budget reached).\n", dropped)
		}
	}
	return report.String(), nil
}

// renderFindingRows writes the finding sections and the source path block
// within budget characters. A row is kept whole: with its exact path when that
// fits, with a shortened path when only that fits, and otherwise omitted.
func renderFindingRows(rows map[string][]*reviewReportRow, labels map[string]string, budget int) (string, []string) {
	var out strings.Builder
	var paths reportPaths
	used, omitted := 0, 0
	for _, section := range []string{"actionable", "low_priority", "inconclusive", "refuted"} {
		if len(rows[section]) == 0 && section != "actionable" {
			continue
		}
		heading := fmt.Sprintf("\n## %s\n\n", reportInline(labels[section], 220))
		if len(rows[section]) == 0 {
			heading += reportInline(labels["no_actionable"], 220) + "\n"
		}
		out.WriteString(heading)
		used += reportCost(heading)
		for _, row := range rows[section] {
			kept := false
			for _, exact := range []bool{true, false} {
				before, shortened, blockBefore := len(paths.list), paths.shortened, paths.block
				paths.exact = exact
				var text strings.Builder
				writeReviewFinding(&text, row, labels, &paths)
				rowCost := reportCost(text.String())
				if len(paths.list) != before {
					paths.block = paths.blockCharsOf(len(paths.list), labels)
				}
				if used+rowCost+paths.block <= budget {
					out.WriteString(text.String())
					used += rowCost
					kept = true
					break
				}
				paths.list, paths.shortened, paths.block = paths.list[:before], shortened, blockBefore
			}
			if !kept {
				omitted++
			}
		}
	}
	var notes []string
	if omitted > 0 {
		notes = append(notes, fmt.Sprintf("Findings omitted from the published body: %d (size budget reached).", omitted))
	}
	if paths.shortened > 0 {
		notes = append(notes, fmt.Sprintf("Exact source paths shortened in the published body: %d (size budget reached).", paths.shortened))
	}
	if len(paths.list) > 0 {
		fmt.Fprintf(&out, "\n## %s\n\n%s", reportInline(labels["source_paths"], 220), literalRaw(pathLines(paths.list)))
	}
	return out.String(), notes
}

// modelParts lists the non-empty model reports that can each keep a short
// excerpt within budget characters, and counts those that cannot.
func modelParts(scope prScope, parts []discoveryPart, budget int) ([]modelPart, int) {
	var shown []modelPart
	reserved, omitted := 0, 0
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
		candidate := modelPart{heading: reportInline(heading, 220), text: part.Report}
		if reserved += candidate.floorCost(); reserved > budget {
			omitted++
			continue
		}
		shown = append(shown, candidate)
	}
	return shown, omitted
}

// renderModelParts shows every model report within budget characters. Each
// report first gets its floor (heading and a short excerpt); the room left is
// shared equally, except that a report needing less than its share keeps its
// full text and returns the unused room to the longer ones, which are
// truncated.
func renderModelParts(shown []modelPart, budget int) (string, []string) {
	excerpt := make([]int, len(shown))
	need := make([]int, len(shown))
	spare := budget
	for i, part := range shown {
		excerpt[i] = excerptCost(part.text)
		need[i] = reportCost(literalBlock(part.text)) - excerpt[i]
		if need[i] < 0 {
			need[i] = 0
		}
		spare -= part.headingCost() + excerpt[i]
	}
	grant := make([]int, len(shown))
	granted := make([]bool, len(shown))
	pending := len(shown)
	for settled := true; settled && pending > 0 && spare > 0; {
		settled = false
		for i := range shown {
			if !granted[i] && need[i] <= spare/pending {
				grant[i], granted[i] = need[i], true
				spare -= need[i]
				pending--
				settled = true
			}
		}
	}
	for i := range shown {
		if !granted[i] && pending > 0 && spare > 0 {
			grant[i] = spare / pending
		}
	}
	var out strings.Builder
	truncated, omitted := 0, 0
	for i, part := range shown {
		block, cut := fitLiteral(part.text, excerpt[i]+grant[i])
		if block == "" {
			omitted++
		} else if cut {
			truncated++
		}
		fmt.Fprintf(&out, "\n## %s\n\n%s", part.heading, block)
	}
	var notes []string
	if truncated > 0 {
		notes = append(notes, fmt.Sprintf("Model reports truncated in the published body: %d (size budget reached).", truncated))
	}
	if omitted > 0 {
		notes = append(notes, fmt.Sprintf("Model reports omitted from the published body: %d (size budget reached).", omitted))
	}
	return out.String(), notes
}

// fitLiteral renders text as a literal block of at most limit characters,
// truncating the text when needed. It returns an empty block when even a short
// excerpt does not fit.
func fitLiteral(text string, limit int) (string, bool) {
	if block := literalBlock(text); reportCost(block) <= limit {
		return block, false
	}
	runes := []rune(strings.TrimSpace(normalizeNewlines(text)))
	prefix := func(length int) string { return strings.TrimSpace(string(runes[:length]) + "\n[truncated]") }
	cost := func(length int) int { return reportCost(literalRaw(prefix(length))) }
	// The cost of the actual block is not monotonic in the length: a longer
	// prefix can switch to an indented block, and the switch can go back. The
	// cost of each style alone is monotonic, so the longest prefix of each style
	// bounds where the block can fit; the longest candidate that really fits
	// with its own style is kept.
	longest := func(styled func(string) string) int {
		low, high := 0, len(runes)
		for low < high {
			middle := (low + high + 1) / 2
			if reportCost(styled(prefix(middle))) <= limit {
				low = middle
			} else {
				high = middle - 1
			}
		}
		return low
	}
	best := longest(literalRaw)
	for _, candidate := range []int{longest(fencedLiteral), longest(indentedLiteral), minTruncatedPartChars} {
		if candidate > best && candidate <= len(runes) && cost(candidate) <= limit {
			best = candidate
		}
	}
	if best < minTruncatedPartChars && best < len(runes) {
		return "", true
	}
	return literalRaw(prefix(best)), true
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
type reportPaths struct {
	list      []string
	shortened int
	exact     bool
	block     int // rendered size of the source path section for list
}

func pathLines(paths []string) string {
	lines := make([]string, len(paths))
	for index, path := range paths {
		lines[index] = fmt.Sprintf("[%d] %s", index+1, escapePath(path))
	}
	return strings.Join(lines, "\n")
}

// blockCharsOf is the size of the rendered source path section for the
// first count paths.
func (paths *reportPaths) blockCharsOf(count int, labels map[string]string) int {
	if count == 0 {
		return 0
	}
	return reportCost(fmt.Sprintf("\n## %s\n\n", reportInline(labels["source_paths"], 220))) +
		reportCost(literalRaw(pathLines(paths.list[:count])))
}

// locator keeps a path inline when it is short, and otherwise refers to the
// shared source path block (exact) or shows a bounded lossy form.
func (paths *reportPaths) locator(path string) string {
	escaped := sourcePathEscaper.Replace(path)
	if len(escaped) <= 500 {
		// A padding space at each end preserves paths that start or end in a space.
		return "` " + escaped + " `"
	}
	if !paths.exact {
		paths.shortened++
		return reportInline(path, 500)
	}
	for index, existing := range paths.list {
		if existing == path {
			return fmt.Sprintf("`[%d]`", index+1)
		}
	}
	paths.list = append(paths.list, path)
	return fmt.Sprintf("`[%d]`", len(paths.list))
}

func writeReviewFinding(report *strings.Builder, row *reviewReportRow, labels map[string]string, paths *reportPaths) {
	item, decision := row.Item, row.Decision
	path := paths.locator(item.Path)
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

// noteReserveChars is the room for the notes that name dropped content.
const noteReserveChars = 700

// limitationReserve is the room the Limitations section takes: its heading and
// the listed limitations, up to maxLimitationChars, plus noteReserve for notes
// about dropped content and the line naming dropped limitations.
func limitationReserve(limits []string, labels map[string]string, noteReserve int) int {
	need := 0
	for _, limitation := range limits {
		if need += reportCost("- " + reportInline(limitation, maxLimitationItemBytes) + "\n"); need > maxLimitationChars+noteReserve {
			break
		}
	}
	if need == 0 && noteReserve == 0 {
		return 0
	}
	heading := reportCost(fmt.Sprintf("\n## %s\n\n", reportInline(labels["limitations"], 220)))
	return heading + minInt(need+noteReserve, maxLimitationChars+noteReserve/2)
}

func minInt(a, b int) int {
	if b < a {
		return b
	}
	return a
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
