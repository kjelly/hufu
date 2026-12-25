package main

import (
	"encoding/json"
	"fmt"
	"html"
	"math"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/kjelly/hufu/internal/utils"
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

const (
	maxReportLimitations = 60
	// maxLimitationLineBytes bounds one JSON-encoded limitation line.
	maxLimitationLineBytes = 440
)

func effectiveResponseLanguage(scope prScope) string {
	if scope.ResponseLanguage == "" {
		return "en"
	}
	return scope.ResponseLanguage
}

// maxStructuredReviewRunes leaves room for the marker publishReview adds before
// GitHub's 65536-character body limit.
const (
	maxStructuredReviewRunes  = 65536 - 64
	maxDefaultReportJSONBytes = 180 << 10
	maxDetailReportBytes      = 60 << 10
	maxDetailReportJSONBytes  = 64 << 10
)

func detailReportCommand(inputRunID string) string {
	if publicationRunID.MatchString(inputRunID) {
		return "hufu results report --team hufu-pr --all-branches --run " + inputRunID
	}
	return "hufu results report --team hufu-pr"
}

// Try full explanations first. Under publication pressure, reduce prose
// across all rows before falling back to the compact legacy presentation.
func renderFindingReview(scope prScope, discovery discoveryResults, decisions map[string]findingDecision) (string, error) {
	return renderFindingReviewForRun(scope, discovery, decisions, "")
}

func renderFindingReviewForRun(scope prScope, discovery discoveryResults, decisions map[string]findingDecision, inputRunID string) (string, error) {
	for _, limit := range []int{2000, 1000, 500, 0} {
		text, err := renderFindingReviewLayout(scope, discovery, decisions, inputRunID, true, limit)
		if err != nil {
			return "", err
		}
		encoded, _ := json.Marshal(text)
		if len(encoded) < maxDefaultReportJSONBytes && utf8.RuneCountInString(text) <= maxStructuredReviewRunes {
			return text, nil
		}
		if len(decisions) == 0 {
			break
		}
	}
	return renderFindingReviewLayout(scope, discovery, decisions, inputRunID, false, 0)
}

func resolveReportLabels(scope prScope, discovery discoveryResults) (map[string]string, error) {
	labels := reviewLabels
	if language := effectiveResponseLanguage(scope); language != "en" {
		labels = discovery.Labels
		for name := range reviewLabels {
			if strings.TrimSpace(labels[name]) == "" {
				return nil, fmt.Errorf("missing PR report label %q for %s", name, language)
			}
		}
	}
	return labels, nil
}

func renderFindingReviewLayout(scope prScope, discovery discoveryResults, decisions map[string]findingDecision, inputRunID string, structured bool, reasonLimit int) (string, error) {
	selected, omitted := selectVerificationCandidates(discovery.Candidates)
	if len(decisions) != len(selected) {
		return "", fmt.Errorf("finding decisions do not cover all review candidates")
	}
	labels, err := resolveReportLabels(scope, discovery)
	if err != nil {
		return "", err
	}
	var report strings.Builder
	fmt.Fprintf(&report, "%s\n\n%s `%s` · %s `%s`\n", scope.URL, reportInline(labels["head"], 120), scope.HeadSHA, reportInline(labels["base"], 120), scope.BaseSHA)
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
				if structured {
					fmt.Fprintf(&report, "\n## %s\n\n%s", reportInline(heading, 220), literalBlock(part.Report))
				} else {
					fmt.Fprintf(&report, "\n## %s\n\n%s\n", reportInline(heading, 220), strings.TrimSpace(part.Report))
				}
			}
		}
		if discovery.Integration != "" && len(discovery.Candidates) == 0 {
			fmt.Fprintf(&report, "\n%s", literalBlock(discovery.Integration))
		}
		rows, err := reviewReportRows(selected, decisions, true)
		if err != nil {
			return "", err
		}
		var paths []string
		for _, section := range []string{"actionable", "low_priority"} {
			if len(rows[section]) == 0 && section != "actionable" {
				continue
			}
			fmt.Fprintf(&report, "\n## %s\n\n", reportInline(labels[section], 220))
			if len(rows[section]) == 0 {
				fmt.Fprintf(&report, "%s\n", reportInline(labels["no_actionable"], 220))
			}
			for _, row := range rows[section] {
				writeReviewFinding(&report, row, labels, &paths, structured, reasonLimit)
			}
		}
		var unconfirmed []string
		if n := len(rows["inconclusive"]); n > 0 {
			unconfirmed = append(unconfirmed, fmt.Sprintf("%s: %d", reportInline(labels["inconclusive"], 220), n))
		}
		if n := len(rows["refuted"]); n > 0 {
			unconfirmed = append(unconfirmed, fmt.Sprintf("%s: %d", reportInline(labels["refuted"], 220), n))
		}
		if len(unconfirmed) > 0 {
			fmt.Fprintf(&report, "\n%s · `%s`\n", strings.Join(unconfirmed, " · "), detailReportCommand(inputRunID))
		}
		if len(paths) > 0 {
			fmt.Fprintf(&report, "\n## %s\n\n", reportInline(labels["source_paths"], 220))
			for index, path := range paths {
				fmt.Fprintf(&report, "%d. ` %s `\n", index+1, path)
			}
		}
	case operationReadiness:
		if scope.ReadinessSignals == nil || (scope.Readiness != "ready" && scope.Readiness != "blocked" && scope.Readiness != "undetermined") {
			return "", fmt.Errorf("missing verified PR readiness signals")
		}
		writeReadinessReport(&report, scope, labels["readiness"])
	default:
		if structured {
			fmt.Fprintf(&report, "\n%s", literalBlock(discovery.Report))
		} else {
			fmt.Fprintf(&report, "\n%s\n", discovery.Report)
		}
	}
	limits, err := boundedReportLimitItems(scope, discovery, len(selected), omitted)
	if err != nil {
		return "", err
	}
	if len(limits) > 0 {
		fmt.Fprintf(&report, "\n## %s\n\n", reportInline(labels["limitations"], 220))
		for _, limitation := range limits {
			line := limitation.inline(maxLimitationLineBytes)
			fmt.Fprintf(&report, "- %s\n", line)
			if hidden := len(limitation.effects) - limitation.shownEffects(line); hidden > 0 {
				fmt.Fprintf(&report, "  - Impacts not shown in full: %d of %d · `%s`\n", hidden, len(limitation.effects), detailReportCommand(inputRunID))
			}
		}
	}
	if section := missingPatchesSection(scope); section != "" {
		report.WriteString(section[1:])
		report.WriteByte('\n')
	}
	return report.String(), nil
}

func renderFindingReviewDetail(scope prScope, discovery discoveryResults, decisions map[string]findingDecision) (string, error) {
	for _, limit := range []int{2000, 1000, 500, 0} {
		text, err := renderFindingReviewDetailLayout(scope, discovery, decisions, true, limit)
		if err != nil {
			return "", err
		}
		if detailFitsBudget(text) {
			return text, nil
		}
		if len(decisions) == 0 {
			break
		}
	}
	text, err := renderFindingReviewDetailLayout(scope, discovery, decisions, false, 0)
	if err != nil {
		return "", err
	}
	if detailFitsBudget(text) {
		return text, nil
	}
	return truncateDetailReport(text), nil
}

func detailFitsBudget(text string) bool {
	if len(text) > maxDetailReportBytes {
		return false
	}
	encoded, _ := json.Marshal(text)
	return len(encoded) <= maxDetailReportJSONBytes
}

func truncateDetailReport(text string) string {
	const notice = "\n\n(Detail record truncated to fit report section budget.)\n"
	best := notice[2:]
	for offset := 0; offset < len(text); {
		next := strings.IndexByte(text[offset:], '\n')
		end := len(text)
		if next >= 0 {
			end = offset + next
		}
		candidate := strings.TrimRight(text[:end], "\n") + notice
		if !detailFitsBudget(candidate) {
			break
		}
		best = candidate
		if next < 0 {
			break
		}
		offset = end + 1
	}
	return best
}

func renderFindingReviewDetailLayout(scope prScope, discovery discoveryResults, decisions map[string]findingDecision, structured bool, reasonLimit int) (string, error) {
	selected, omitted := selectVerificationCandidates(discovery.Candidates)
	if len(decisions) != len(selected) {
		return "", fmt.Errorf("finding decisions do not cover all review candidates")
	}
	labels, err := resolveReportLabels(scope, discovery)
	if err != nil {
		return "", err
	}
	var report strings.Builder
	fmt.Fprintf(&report, "%s\n\n%s `%s` · %s `%s`\n", scope.URL, reportInline(labels["head"], 120), scope.HeadSHA, reportInline(labels["base"], 120), scope.BaseSHA)
	if scope.Requested.Action != operationReview {
		fmt.Fprintf(&report, "\nNo finding candidates (action: `%s`).\n", reportInline(scope.Requested.Action, 60))
	} else if len(selected) == 0 {
		fmt.Fprintf(&report, "\n### %s\n\n%s\n\nCandidates verified: 0\n", reportInline(labels["actionable"], 220), reportInline(labels["no_actionable"], 220))
	} else {
		rows, err := reviewReportRows(selected, decisions, false)
		if err != nil {
			return "", err
		}
		var paths []string
		for _, section := range []string{"actionable", "low_priority", "inconclusive", "refuted"} {
			if len(rows[section]) == 0 && section != "actionable" {
				continue
			}
			if len(rows[section]) == 0 {
				fmt.Fprintf(&report, "\n### %s\n\n%s\n", reportInline(labels[section], 220), reportInline(labels["no_actionable"], 220))
				continue
			}
			fmt.Fprintf(&report, "\n### %s (%d)\n\n", reportInline(labels[section], 220), len(rows[section]))
			for _, row := range rows[section] {
				writeReviewFinding(&report, row, labels, &paths, structured, reasonLimit)
			}
		}
		if len(paths) > 0 {
			fmt.Fprintf(&report, "\n### %s\n\n", reportInline(labels["source_paths"], 220))
			for index, path := range paths {
				fmt.Fprintf(&report, "%d. ` %s `\n", index+1, path)
			}
		}
	}
	limits, err := boundedReportLimitItems(scope, discovery, len(selected), omitted)
	if err != nil {
		return "", err
	}
	if len(limits) > 0 {
		fmt.Fprintf(&report, "\n### %s\n\n", reportInline(labels["limitations"], 220))
		for _, limitation := range limits {
			// Each impact gets its own complete row here. The summary points to
			// this record for the impacts it shortens.
			notice := reportLimit{label: limitation.label, counts: limitation.counts}
			fmt.Fprintf(&report, "- %s\n", notice.inline(maxLimitationLineBytes))
			for _, effect := range limitation.effects {
				fmt.Fprintf(&report, "  - %s\n", reportInline(effect, math.MaxInt))
			}
		}
	}
	if len(scope.UnavailableFiles) > 0 {
		fmt.Fprintf(&report, "\n### Missing or incomplete patches\n\n")
		for _, path := range scope.UnavailableFiles {
			fmt.Fprintf(&report, "- %s\n", utils.RedactSecrets(path))
		}
	}
	return report.String(), nil
}

// reportLimit is one limitation line. The verified gap counts are kept apart
// from the label and impact text so the line-length budget can shorten the
// text without dropping the counts.
type reportLimit struct {
	label   string
	counts  string
	effects []string
}

func (l reportLimit) String() string {
	line := l.label + l.counts
	if len(l.effects) > 0 {
		line += reportEffectSeparator + strings.Join(l.effects, reportEffectSeparator)
	}
	return line
}

const reportEffectSeparator = " · "

// inline bounds the JSON-encoded line like reportInline. The counts are kept
// whole; the label and the impact text share what is left, with the impact
// text taking at most half so a long label cannot remove it either.
func (l reportLimit) inline(limit int) string {
	if l.counts == "" {
		return reportInline(l.String(), limit)
	}
	// the joined line has one pair of quotes; each piece is bounded with its own.
	room := limit - 2 - len(l.counts)
	if len(l.effects) == 0 {
		return reportInline(l.label, room+2) + l.counts
	}
	room -= len(reportEffectSeparator)
	effects := strings.Join(l.effects, reportEffectSeparator)
	effectsRoom := len(jsonString(reportInline(effects, math.MaxInt))) - 2
	if effectsRoom > room/2 {
		effectsRoom = room / 2
	}
	return reportInline(l.label, room-effectsRoom+2) + l.counts + reportEffectSeparator + reportInline(effects, effectsRoom+2)
}

// shownEffects counts the leading impacts that line, a result of inline, shows
// in full.
func (l reportLimit) shownEffects(line string) int {
	lead := ""
	if l.counts == "" {
		// Without separate counts the label and the impacts are one bounded text.
		lead = l.label + reportEffectSeparator
	} else if _, effects, found := strings.Cut(line, l.counts+reportEffectSeparator); found {
		line = effects
	}
	for shown := len(l.effects); shown > 0; shown-- {
		if strings.HasPrefix(line, reportInline(lead+strings.Join(l.effects[:shown], reportEffectSeparator), math.MaxInt)) {
			return shown
		}
	}
	return 0
}

func jsonString(value string) []byte {
	encoded, _ := json.Marshal(value)
	return encoded
}

func boundedReportLimitations(scope prScope, discovery discoveryResults, verifiedCount, omittedCount int) ([]string, error) {
	items, err := boundedReportLimitItems(scope, discovery, verifiedCount, omittedCount)
	if err != nil {
		return nil, err
	}
	limits := make([]string, len(items))
	for index, item := range items {
		limits[index] = item.String()
	}
	return limits, nil
}

func boundedReportLimitItems(scope prScope, discovery discoveryResults, verifiedCount, omittedCount int) ([]reportLimit, error) {
	required, err := scopeGapLimits(scope, discovery)
	if err != nil {
		return nil, err
	}
	for _, gap := range discovery.CollectionGaps {
		required = append(required, reportLimit{label: gap})
	}
	if omittedCount > 0 {
		required = append(required, reportLimit{label: fmt.Sprintf(
			"Finding verification budget cap reached: verified %d of %d discovery candidates (%d unverified).",
			verifiedCount, verifiedCount+omittedCount, omittedCount,
		)})
	}
	seen := make(map[string]bool, len(required)+maxReportLimitations)
	var limits []reportLimit
	for index, item := range required {
		key := strings.Join(strings.Fields(item.String()), " ")
		if !seen[key] {
			seen[key] = true
			if index < len(scope.GapFacts) && index < len(scope.Gaps) {
				effects := discovery.Impacts[scope.GapFacts[index].Kind]
				for _, effect := range effects {
					key := strings.Join(strings.Fields(effect), " ")
					if !seen[key] {
						seen[key] = true
						item.effects = append(item.effects, effect)
					}
				}
			}
			limits = append(limits, item)
		}
	}
	if scope.Requested.Action != operationReadiness {
		kept := 0
		omittedLimits := 0
		for _, item := range discovery.Limitations {
			key := strings.Join(strings.Fields(item), " ")
			if seen[key] {
				continue
			}
			seen[key] = true
			if kept < maxReportLimitations {
				limits = append(limits, reportLimit{label: item})
				kept++
			} else {
				omittedLimits++
			}
		}
		if omittedLimits > 0 {
			limits = append(limits, reportLimit{label: fmt.Sprintf("Additional discovery limitations omitted from report: %d.", omittedLimits)})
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
	gaps, err := scopeGapLimits(scope, discovery)
	if err != nil {
		return nil, err
	}
	var limits []string
	for _, gap := range gaps {
		limits = append(limits, gap.String())
	}
	return limits, nil
}

func scopeGapLimits(scope prScope, discovery discoveryResults) ([]reportLimit, error) {
	var limits []reportLimit
	if effectiveResponseLanguage(scope) == "en" {
		for _, gap := range scope.Gaps {
			limits = append(limits, reportLimit{label: gap})
		}
	} else {
		if len(scope.Gaps) != len(scope.GapFacts) {
			return nil, fmt.Errorf("translated PR evidence gaps do not cover the verified scope")
		}
		for _, gap := range scope.GapFacts {
			label := strings.TrimSpace(discovery.GapLabels[gap.Kind])
			if label == "" {
				return nil, fmt.Errorf("missing translation for verified PR evidence gap %q", gap.Kind)
			}
			var counts string
			for _, count := range gap.Counts {
				counts += fmt.Sprintf(" · %d", count)
			}
			limits = append(limits, reportLimit{label: label, counts: counts})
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

// reviewReportRows lists every verified decision under its disposition in
// candidate order. Actionable decisions that state the same claim (location,
// title, trigger and impact) share one row only when mergeSharedClaims is set,
// as in the default report. The saved detail keeps each decision on its own
// row so its reason stays with its proposing models and evidence.
func reviewReportRows(candidates []reviewCandidate, decisions map[string]findingDecision, mergeSharedClaims bool) (map[string][]*reviewReportRow, error) {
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
		if mergeSharedClaims && decision.Disposition == "actionable" {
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
		for _, alias := range candidate.Aliases {
			if alias.Model != "" && !row.hasModel(alias.Model) {
				row.Models = append(row.Models, alias.Model)
			}
		}
		if severity := strongestSeverity(candidate); candidateSeverityRank(severity) < candidateSeverityRank(row.Item.Severity) {
			row.Item.Severity = severity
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
var sourcePathEscaper = strings.NewReplacer("%", "%25", "`", "%60", "&", "%26", "<", "%3C", ">", "%3E")

func writeReviewFinding(report *strings.Builder, row *reviewReportRow, labels map[string]string, paths *[]string, structured bool, reasonLimit int) {
	item, decision := row.Item, row.Decision
	path := reportInline(item.Path, 500)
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
	if structured {
		fmt.Fprintf(report, "- **%s** · %s · %s", reportInline(title, 280), reportInline(item.Severity, 60), path)
	} else {
		fmt.Fprintf(report, "- **%s** · %s", reportInline(title, 280), path)
	}
	for _, model := range row.Models {
		fmt.Fprintf(report, " · %s", reportInline(model, 210))
	}
	fmt.Fprintf(report, "\n  %s (%s", reviewReason(decision.Reason, reasonLimit), reportInline(labels["evidence"], 100))
	for _, evidence := range row.Evidence {
		fmt.Fprintf(report, " `%s`", evidence)
	}
	report.WriteString(")\n")
	if decision.Disposition == "actionable" || (decision.Disposition == "low_priority" && reasonLimit > 0) {
		fmt.Fprintf(report, "  %s · %s\n  %s · %s\n", reportInline(labels["trigger"], 80), reportInline(decision.Trigger, 260),
			reportInline(labels["impact"], 80), reportInline(decision.Impact, 260))
	}
}

func reviewReason(value string, limit int) string {
	if limit == 0 {
		return reportInline(value, 340)
	}
	value = strings.Join(strings.Fields(value), " ")
	if utf8.RuneCountInString(value) > limit {
		value = string([]rune(value)[:limit-1]) + "…"
	}
	return escapeBlockStart(reportMarkdown.Replace(html.EscapeString(value)))
}

// At most maxContextFiles distinct source paths can support verified claims.
func exactReportPath(path string, paths *[]string) string {
	escaped := sourcePathEscaper.Replace(path)
	if len(escaped) <= 500 {
		// A padding space at each end preserves paths that start or end in a space.
		return "` " + escaped + " `"
	}
	for index, existing := range *paths {
		if escaped == existing {
			return fmt.Sprintf("`[%d]`", index+1)
		}
	}
	*paths = append(*paths, escaped)
	return fmt.Sprintf("`[%d]`", len(*paths))
}

var reportMarkdown = strings.NewReplacer("@", "&#64;", "\\", "\\\\", "`", "\\`", "*", "\\*", "_", "\\_", "[", "\\[", "]", "\\]", "~", "\\~")

// A heading, list marker, ordered list number or setext underline at the start
// of a value would start a Markdown block where the value begins a line. Only
// the leading character is escaped: escaping every "#" would break the HTML
// entities html.EscapeString produces.
var reportBlockStart = regexp.MustCompile(`^(?:[-+=#]|[0-9]+[.)])`)

func escapeBlockStart(value string) string {
	if marker := reportBlockStart.FindString(value); marker != "" {
		return marker[:len(marker)-1] + "\\" + marker[len(marker)-1:] + value[len(marker):]
	}
	return value
}

// Bound the JSON-encoded presentation, including HTML and Markdown escaping.
// The discovery and verification results retain the full text for every row.
func reportInline(value string, limit int) string {
	value = escapeBlockStart(reportMarkdown.Replace(html.EscapeString(strings.Join(strings.Fields(value), " "))))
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
