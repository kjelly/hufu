package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

// reportDraft holds every rendered piece of a report before any is left out.
type reportDraft struct {
	header     string       // always published
	rows       []string     // finding rows in priority order
	parts      []reportPart // model reports
	single     bool         // the parts are one unnamed report, not model reports
	limitLabel string
	limits     []string // limitation lines
}

type reportPart struct {
	heading, text string
}

// reportPlan says how much of a draft is published: the first rows, a block
// for each part ("" leaves the part out, cut marks an excerpt), and the first
// limits.
type reportPlan struct {
	rows   int
	blocks []string
	cut    []bool
	limits int
}

// assemble renders the planned part of a draft. Everything the plan leaves out
// is counted in the limitations section.
func (draft reportDraft) assemble(plan reportPlan) string {
	var report strings.Builder
	report.WriteString(draft.header)
	for _, row := range draft.rows[:plan.rows] {
		report.WriteString(row)
	}
	cut, omitted := 0, 0
	for i, part := range draft.parts {
		if plan.blocks[i] == "" {
			omitted++
			continue
		}
		report.WriteString(part.heading + plan.blocks[i])
		if plan.cut[i] {
			cut++
		}
	}
	var notes []string
	if count := len(draft.rows) - plan.rows; count > 0 {
		notes = append(notes, fmt.Sprintf("Findings omitted from the published body: %d (size budget reached).", count))
	}
	switch {
	case draft.single && cut > 0:
		notes = append(notes, "The report was truncated in the published body (size budget reached).")
	case draft.single && omitted > 0:
		notes = append(notes, "The report was omitted from the published body (size budget reached).")
	}
	if !draft.single && cut > 0 {
		notes = append(notes, fmt.Sprintf("Model reports truncated in the published body: %d (size budget reached).", cut))
	}
	if !draft.single && omitted > 0 {
		notes = append(notes, fmt.Sprintf("Model reports omitted from the published body: %d (size budget reached).", omitted))
	}
	if len(draft.limits)+len(notes) == 0 {
		return report.String()
	}
	fmt.Fprintf(&report, "\n## %s\n\n", draft.limitLabel)
	for _, note := range notes {
		fmt.Fprintf(&report, "- %s\n", note)
	}
	for _, limit := range draft.limits[:plan.limits] {
		report.WriteString(limit)
	}
	if count := len(draft.limits) - plan.limits; count > 0 {
		fmt.Fprintf(&report, "- Limitations omitted from the published body: %d (size budget reached).\n", count)
	}
	return report.String()
}

// reportRoom is the space a report leaves under both limits: characters of the
// GitHub body after its marker and the room kept for the missing-patch list,
// and bytes of the runtime completion output. Either is negative when the
// report does not fit.
func reportRoom(scope prScope, report string) (chars, bytes int) {
	body := reviewMarker(scope.Requested.Number) + "\n\n" + strings.TrimSpace(report)
	chars = maxBodyChars - utf8.RuneCountInString(body) - missingPatchReserve(scope.UnavailableFiles)
	encoded, err := json.MarshalIndent(map[string]any{"review_completion": map[string]any{"passed": true, "report": report}}, "", "  ")
	if err != nil {
		return chars, -1
	}
	return chars, maxCompletionBytes - len(encoded)
}

// encodedText is text as a JSON string, the form the runtime output limit counts.
func encodedText(text string) []byte {
	encoded, _ := json.Marshal(text)
	return encoded
}

func reportFits(scope prScope, report string) bool {
	chars, bytes := reportRoom(scope, report)
	return chars >= 0 && bytes >= 0
}

// fitReport publishes the complete draft when it fits both limits. Otherwise
// it adds pieces while the report still fits, each trial measured on the report
// it would publish: limitations up to maxLimitationChars, finding rows in
// priority order up to the first that does not fit, an excerpt of each model
// report (the whole report when it is short), whole model reports in place of
// excerpts, then the remaining limitations. A whole model report is tried in
// each block style, because the fence that reads best can be the larger one.
func fitReport(scope prScope, draft reportDraft) string {
	plan := reportPlan{rows: len(draft.rows), limits: len(draft.limits),
		blocks: make([]string, len(draft.parts)), cut: make([]bool, len(draft.parts))}
	fits := func() bool { return reportFits(scope, draft.assemble(plan)) }
	// whole[i] lists the styles of part i: the preferred one, then the other.
	whole := make([][]string, len(draft.parts))
	for i, part := range draft.parts {
		text := sealSecretKey(part.text)
		whole[i] = []string{literalRaw(text)}
		for _, block := range []string{fencedLiteral(text), indentedLiteral(text)} {
			if block != whole[i][0] {
				whole[i] = append(whole[i], block)
			}
		}
	}
	// The complete report: in the preferred styles, else in the styles with
	// the fewest encoded bytes, else in those with the fewest characters.
	for _, smaller := range []func(a, b string) bool{
		func(a, b string) bool { return false },
		func(a, b string) bool { return len(encodedText(a)) < len(encodedText(b)) },
		func(a, b string) bool { return utf8.RuneCountInString(a) < utf8.RuneCountInString(b) },
	} {
		for i, styles := range whole {
			plan.blocks[i] = styles[0]
			for _, block := range styles[1:] {
				if smaller(block, plan.blocks[i]) {
					plan.blocks[i] = block
				}
			}
		}
		if fits() {
			return draft.assemble(plan)
		}
	}
	// place publishes part i whole in the first style that fits.
	place := func(i int, limit int) bool {
		kept, cut := plan.blocks[i], plan.cut[i]
		for _, block := range whole[i] {
			if plan.blocks[i], plan.cut[i] = block, false; reportCost(block) <= limit && fits() {
				return true
			}
		}
		plan.blocks[i], plan.cut[i] = kept, cut
		return false
	}
	plan = reportPlan{blocks: make([]string, len(draft.parts)), cut: make([]bool, len(draft.parts))}
	for cost := 0; plan.limits < len(draft.limits); plan.limits++ {
		cost += reportCost(draft.limits[plan.limits])
		if cost > maxLimitationChars {
			break
		}
	}
	for plan.limits > 0 && !fits() {
		plan.limits--
	}
	for plan.rows < len(draft.rows) {
		plan.rows++
		if !fits() {
			plan.rows--
			break
		}
	}
	for i, part := range draft.parts {
		if place(i, maxModelPartChars) {
			continue
		}
		// Measure the room an excerpt has beside its heading and notice. The
		// one-character block stands in for it: one character, two encoded bytes.
		plan.blocks[i], plan.cut[i] = "\n", true
		chars, bytes := reportRoom(scope, draft.assemble(plan))
		excerpt, found := excerptBlock(part.text, func(block string) bool {
			return reportCost(block) <= maxModelPartChars && utf8.RuneCountInString(block)-1 <= chars && len(encodedText(block))-4 <= bytes
		})
		plan.blocks[i] = excerpt
		if !found || !fits() {
			plan.blocks[i], plan.cut[i] = "", false
		}
	}
	for i := range draft.parts {
		if plan.cut[i] {
			place(i, 1<<30)
		}
	}
	listed := plan.limits
	if plan.limits = len(draft.limits); !fits() {
		for plan.limits = listed; plan.limits < len(draft.limits); {
			plan.limits++
			if !fits() {
				plan.limits--
				break
			}
		}
	}
	return draft.assemble(plan)
}
