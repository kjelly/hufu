package main

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/kjelly/hufu/internal/utils"
)

// publishedBody builds the body publishReviewAction sends for a rendered report.
func publishedBody(scope prScope, report string) string {
	body := reviewMarker(scope.Requested.Number) + "\n\n" + strings.TrimSpace(report)
	return body + missingPatchSection(scope.UnavailableFiles, maxBodyChars-utf8.RuneCountInString(body))
}

func completionBytes(t *testing.T, report string) int {
	t.Helper()
	encoded, err := json.MarshalIndent(map[string]any{"review_completion": map[string]any{"passed": true, "report": report}}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return len(encoded)
}

func budgetScope() prScope {
	return prScope{Requested: target{Action: operationReview, Number: 42}, EvidenceParts: 40, URL: "https://github.com/octo/project/pull/42",
		HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40)}
}

func budgetFindings(count int, disposition string) (discoveryResults, map[string]findingDecision) {
	var discovery discoveryResults
	decisions := map[string]findingDecision{}
	for i := range count {
		id := fmt.Sprintf("finding-%02d", i)
		discovery.Candidates = append(discovery.Candidates, reviewCandidate{ID: id, Model: "model",
			Item: finding{Path: id + "/" + strings.Repeat("p", 300), Line: "7", Side: "new", Severity: "error", Summary: id}})
		decisions[id] = findingDecision{ID: id, Disposition: disposition, Reason: strings.Repeat("r", 200), Title: id + " title",
			Trigger: strings.Repeat("t", 150), Impact: strings.Repeat("i", 150), Evidence: []string{"artifact:sha256:" + strings.Repeat("a", 64)}}
	}
	return discovery, decisions
}

func budgetReports(count int, text string) []discoveryPart {
	var parts []discoveryPart
	for i := range count {
		parts = append(parts, discoveryPart{Key: "p", Part: fmt.Sprint(i), Model: "model", Report: fmt.Sprintf("report-%02d %s", i, text)})
	}
	return parts
}

func TestReportThatFitsIsPublishedComplete(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		build func() (prScope, discoveryResults, map[string]findingDecision)
		want  []string
	}{
		{name: "60 actionable findings", build: func() (prScope, discoveryResults, map[string]findingDecision) {
			discovery, decisions := budgetFindings(60, "actionable")
			return budgetScope(), discovery, decisions
		}, want: []string{"finding-00 title", "finding-59 title", "` finding-59/"}},
		{name: "60 observations with 32 short reports and 60 limitations", build: func() (prScope, discoveryResults, map[string]findingDecision) {
			discovery, decisions := budgetFindings(60, "refuted")
			discovery.Parts = budgetReports(32, strings.Repeat("s", 200))
			for i := range 60 {
				discovery.Limitations = append(discovery.Limitations, fmt.Sprintf("limitation-%02d %s", i, strings.Repeat("l", 60)))
			}
			return budgetScope(), discovery, decisions
		}, want: []string{"` finding-59/", "report-31 ", "limitation-59 "}},
		{name: "32 short reports", build: func() (prScope, discoveryResults, map[string]findingDecision) {
			return budgetScope(), discoveryResults{Parts: budgetReports(32, strings.Repeat("s", 600))}, map[string]findingDecision{}
		}, want: []string{"report-00 ", "report-31 " + strings.Repeat("s", 600)}},
		{name: "8 long reports", build: func() (prScope, discoveryResults, map[string]findingDecision) {
			return budgetScope(), discoveryResults{Parts: budgetReports(8, strings.Repeat("x", 6_000))}, map[string]findingDecision{}
		}, want: []string{"report-07 " + strings.Repeat("x", 6_000)}},
		{name: "7 long encoded reports", build: func() (prScope, discoveryResults, map[string]findingDecision) {
			return budgetScope(), discoveryResults{Parts: budgetReports(7, strings.Repeat("<", 6_000))}, map[string]findingDecision{}
		}, want: []string{"report-06 " + strings.Repeat("<", 6_000)}},
		{name: "long reports with a long missing-patch list", build: func() (prScope, discoveryResults, map[string]findingDecision) {
			scope := budgetScope()
			for i := range 100 {
				scope.UnavailableFiles = append(scope.UnavailableFiles, fmt.Sprintf("generated/%03d/", i)+strings.Repeat("f", 200))
			}
			return scope, discoveryResults{Parts: budgetReports(8, strings.Repeat("x", 6_000))}, map[string]findingDecision{}
		}, want: []string{"report-07 " + strings.Repeat("x", 6_000), "generated/070/", "Paths omitted from this list"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			scope, discovery, decisions := test.build()
			got, err := renderFindingReview(scope, discovery, decisions)
			if err != nil {
				t.Fatal(err)
			}
			body := publishedBody(scope, got)
			if chars, bytes := utf8.RuneCountInString(body), completionBytes(t, got); chars > maxBodyChars || bytes > maxCompletionBytes {
				t.Fatalf("publication has %d characters and the completion %d bytes", chars, bytes)
			}
			if strings.Contains(got, "size budget reached") {
				t.Errorf("a report that fits was cut:\n%s", got[strings.LastIndex(got, "\n## "):])
			}
			for _, want := range test.want {
				if !strings.Contains(body, want) {
					t.Errorf("publication is missing %q", want)
				}
			}
		})
	}
}

// A report is complete up to each limit exactly and bounded one unit past it.
func TestReportIsCutOnlyPastALimit(t *testing.T) {
	t.Parallel()
	scope := budgetScope()
	scope.UnavailableFiles = []string{"missing/one.go", "missing/two.go"}
	tests := []struct {
		name    string
		fill    string
		slack   int
		limit   int
		measure func(t *testing.T, report string) int
	}{
		{name: "GitHub body characters", fill: "x", limit: maxBodyChars, measure: func(_ *testing.T, report string) int {
			return utf8.RuneCountInString(publishedBody(scope, report))
		}},
		// One more "<" is six more encoded bytes.
		{name: "runtime output bytes", fill: "<", slack: 5, limit: maxCompletionBytes, measure: completionBytes},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			render := func(last int) string {
				var discovery discoveryResults
				for part := 1; part <= 9; part++ {
					size := 4_000
					if part == 9 {
						size = last
					}
					discovery.Parts = append(discovery.Parts, discoveryPart{Key: "p", Part: fmt.Sprint(part), Model: "m", Report: strings.Repeat(test.fill, size)})
				}
				got, err := renderFindingReview(scope, discovery, map[string]findingDecision{})
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			// Grow the last report until the complete report no longer fits.
			low, high := 1, 40_000
			for low < high {
				middle := (low + high + 1) / 2
				if strings.Contains(render(middle), "size budget reached") {
					high = middle - 1
				} else {
					low = middle
				}
			}
			complete, cut := render(low), render(low+1)
			if size := test.measure(t, complete); size > test.limit || size < test.limit-test.slack {
				t.Errorf("the largest complete report measures %d, want the limit %d", size, test.limit)
			}
			if body := publishedBody(scope, complete); !strings.Contains(body, "missing/two.go") || strings.Contains(body, "Paths omitted") {
				t.Errorf("the complete publication lost a missing-patch path")
			}
			if chars, bytes := utf8.RuneCountInString(publishedBody(scope, cut)), completionBytes(t, cut); chars > maxBodyChars || bytes > maxCompletionBytes ||
				!strings.Contains(cut, "Model reports truncated in the published body:") {
				t.Errorf("the report past the limit has %d characters and %d bytes", chars, bytes)
			}
		})
	}
}

func TestMissingPatchSectionKeepsEveryPathThatFits(t *testing.T) {
	t.Parallel()
	files := []string{"a/" + strings.Repeat("x", 900), "b/" + strings.Repeat("y", 900), "c/" + strings.Repeat("z", 900)}
	complete := utf8.RuneCountInString(missingPatchSection(files, 1<<30))
	tests := []struct {
		name    string
		budget  int
		paths   int
		omitted string
	}{
		{name: "exact fit", budget: complete, paths: 3},
		{name: "room to spare", budget: complete + 6, paths: 3},
		{name: "one character short", budget: complete - 1, paths: 2, omitted: "Paths omitted from this list: 1 "},
		{name: "no room for the heading", budget: 10, paths: 0},
		{name: "notice alone", budget: len(missingPatchHeading) + len(missingPatchOmission(3)), paths: 0, omitted: "Paths omitted from this list: 3 "},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got := missingPatchSection(files, test.budget)
			if n := utf8.RuneCountInString(got); n > test.budget {
				t.Errorf("section has %d characters, over its budget of %d", n, test.budget)
			}
			if paths := strings.Count(got, "\n    "); paths != test.paths || !strings.Contains(got, test.omitted) {
				t.Errorf("section lists %d paths, want %d with notice %q:\n%s", paths, test.paths, test.omitted, got)
			}
			if test.omitted == "" && strings.Contains(got, "omitted") {
				t.Errorf("a complete section names an omission")
			}
		})
	}
}

// The notice of nine omitted paths is one character shorter than that of ten,
// and the path that this character makes room for is listed.
func TestMissingPatchSectionSizesItsOwnNotice(t *testing.T) {
	t.Parallel()
	var files []string
	for i := range 10 {
		files = append(files, fmt.Sprintf("dir/%d/", i)+strings.Repeat("f", 100))
	}
	line := utf8.RuneCountInString("    " + files[0] + "\n")
	for kept := 0; kept < len(files); kept++ {
		budget := len(missingPatchHeading) + kept*line + len(missingPatchOmission(len(files)-kept))
		for _, test := range []struct{ budget, want int }{{budget, kept}, {budget - 1, kept - 1}} {
			got := missingPatchSection(files, test.budget)
			if n := utf8.RuneCountInString(got); n > test.budget || strings.Count(got, "\n    ") != max(test.want, 0) ||
				(test.want >= 0 && !strings.Contains(got, fmt.Sprintf("omitted from this list: %d ", len(files)-test.want))) {
				t.Errorf("budget %d: %d characters listing %d paths, want %d:\n%s", test.budget, n, strings.Count(got, "\n    "), test.want, got)
			}
		}
	}
}

// unescapeSourcePath reverses escapeSourcePath: it decodes every percent sign
// followed by two hexadecimal digits and keeps any other percent sign.
func unescapeSourcePath(text string) string {
	var out strings.Builder
	for i := 0; i < len(text); i++ {
		if text[i] == '%' && i+2 < len(text) && isHexDigit(text[i+1]) && isHexDigit(text[i+2]) {
			value, _ := strconv.ParseUint(text[i+1:i+3], 16, 8)
			out.WriteByte(byte(value))
			i += 2
			continue
		}
		out.WriteByte(text[i])
	}
	return out.String()
}

func TestSourcePathEscapesAreMinimalAndReversible(t *testing.T) {
	t.Parallel()
	tests := []struct{ path, want string }{
		{path: "dir/a  b.go", want: "dir/a  b.go"},
		{path: "100%/" + strings.Repeat("%", 5), want: "100%/" + strings.Repeat("%", 5)},
		{path: "a%41b", want: "a%2541b"},
		{path: "a%0Ab", want: "a%250Ab"},
		{path: "a\nb", want: "a%0Ab"},
		{path: "a%\nb", want: "a%%0Ab"},
		{path: "a%%41", want: "a%%2541"},
		{path: "a%25b", want: "a%2525b"},
		{path: "x`y<z>&\t\r", want: "x%60y%3Cz%3E%26%09%0D"},
		{path: "a%4", want: "a%4"},
		{path: "%zz%1g%G1", want: "%zz%1g%G1"},
	}
	seen := map[string]string{}
	for _, test := range tests {
		got := escapeSourcePath(test.path)
		if got != test.want || unescapeSourcePath(got) != test.path {
			t.Errorf("escapeSourcePath(%q) = %q (decodes to %q), want %q", test.path, got, unescapeSourcePath(got), test.want)
		}
		if other, found := seen[got]; found {
			t.Errorf("paths %q and %q render alike", other, test.path)
		}
		seen[got] = test.path
	}
}

func TestPercentHeavyPathsArePublishedExactly(t *testing.T) {
	t.Parallel()
	scope := budgetScope()
	var discovery discoveryResults
	decisions := map[string]findingDecision{}
	var paths []string
	for i := range 30 {
		id := fmt.Sprint(i)
		paths = append(paths, fmt.Sprintf("path-%02d/", i)+strings.Repeat("%", 800)+".go")
		discovery.Candidates = append(discovery.Candidates, reviewCandidate{ID: id, Model: "m",
			Item: finding{Path: paths[i], Line: "3", Side: "new", Severity: "info", Summary: "s"}})
		decisions[id] = findingDecision{ID: id, Disposition: "inconclusive", Reason: "r"}
	}
	got, err := renderFindingReview(scope, discovery, decisions)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		if !strings.Contains(got, "` "+path+" `:3") {
			t.Fatalf("path %.8s is not published exactly", path)
		}
	}
	if strings.Contains(got, "size budget reached") || !reportFits(scope, got) {
		t.Errorf("the report with 30 exact paths was cut or does not fit: %d characters", utf8.RuneCountInString(got))
	}
}

// A long missing-patch list takes the room the report leaves. It does not
// make the report give up content that fits.
func TestLongMissingPatchListDoesNotCutTheReport(t *testing.T) {
	t.Parallel()
	scope := budgetScope()
	for i := range 100 {
		scope.UnavailableFiles = append(scope.UnavailableFiles, fmt.Sprintf("generated/%03d/", i)+strings.Repeat("f", 200))
	}
	discovery := discoveryResults{Parts: budgetReports(11, strings.Repeat("x", 5_650))}
	got, err := renderFindingReview(scope, discovery, map[string]findingDecision{})
	if err != nil {
		t.Fatal(err)
	}
	body := publishedBody(scope, got)
	if n := utf8.RuneCountInString(body); n > maxBodyChars || n < maxBodyChars-250 {
		t.Errorf("publication has %d characters, want the patch list to fill the body up to %d", n, maxBodyChars)
	}
	if strings.Contains(got, "size budget reached") || !strings.Contains(got, "report-10 "+strings.Repeat("x", 5_650)) {
		t.Errorf("a model report was cut for the missing-patch list")
	}
	if !strings.Contains(body, "generated/000/") || !strings.Contains(body, "Paths omitted from this list: ") {
		t.Errorf("the missing-patch list is not partial with a notice")
	}
}

// When the report does not fit, what is left out could not have been added.
func TestFittedReportLeavesNoRoomForTheNextPiece(t *testing.T) {
	t.Parallel()
	scope := budgetScope()
	discovery, decisions := budgetFindings(60, "refuted")
	for i := range discovery.Candidates {
		discovery.Candidates[i].Item.Path += strings.Repeat("<", 300)
	}
	discovery.Parts = budgetReports(4, strings.Repeat("x", 6_000))
	got, err := renderFindingReview(scope, discovery, decisions)
	if err != nil {
		t.Fatal(err)
	}
	kept := strings.Count(got, "\n- **finding-")
	if kept == 0 || kept == 60 || !strings.Contains(got, fmt.Sprintf("Findings omitted from the published body: %d ", 60-kept)) {
		t.Fatalf("published %d of 60 rows", kept)
	}
	rows, err := groupedReviewFindings(discovery.Candidates, decisions)
	if err != nil {
		t.Fatal(err)
	}
	var next strings.Builder
	writeReviewFinding(&next, rows["refuted"][kept], reviewLabels)
	chars, bytes := reportRoom(scope, got)
	if chars < 0 || bytes < 0 || chars >= utf8.RuneCountInString(next.String()) {
		t.Errorf("room for %d characters is left, and the next row has %d", chars, utf8.RuneCountInString(next.String()))
	}
}

// A fence and an indented block of the same length differ in encoded bytes.
// Near the runtime output limit, the reports stay whole whenever either style
// of the complete report fits.
func TestWholeReportsUseTheBlockStyleThatFits(t *testing.T) {
	t.Parallel()
	scope := budgetScope()
	header, err := renderFindingReview(scope, discoveryResults{}, map[string]findingDecision{})
	if err != nil {
		t.Fatal(err)
	}
	build := func(fill, tail int) []discoveryPart {
		var parts []discoveryPart
		for part := 1; part <= 9; part++ {
			text := "<\n<\n" + strings.Repeat("<", 4_800)
			if part == 9 {
				text = "<\n<\n" + strings.Repeat("<", fill) + strings.Repeat("x", tail)
			}
			parts = append(parts, discoveryPart{Key: "p", Part: fmt.Sprint(part), Model: "m", Report: text})
		}
		return parts
	}
	complete := func(parts []discoveryPart, render func(string) string) string {
		draft := reportDraft{header: header, parts: modelReportParts(scope, parts)}
		plan := reportPlan{cut: make([]bool, len(parts))}
		for _, part := range draft.parts {
			plan.blocks = append(plan.blocks, render(part.text))
		}
		return draft.assemble(plan)
	}
	// Find the last report size at which the indented complete report is at the limit.
	fill, over := 0, 8_000
	for fill+1 < over {
		if middle := (fill + over) / 2; completionBytes(t, complete(build(middle, 0), indentedLiteral)) <= maxCompletionBytes {
			fill = middle
		} else {
			over = middle
		}
	}
	exact, styleMattered := false, false
	for size := fill - 1; size <= fill; size++ {
		for tail := 0; tail < 6; tail++ {
			parts := build(size, tail)
			indented, fenced := complete(parts, indentedLiteral), complete(parts, fencedLiteral)
			got, err := renderFindingReview(scope, discoveryResults{Parts: parts}, map[string]findingDecision{})
			if err != nil {
				t.Fatal(err)
			}
			fits := reportFits(scope, indented) || reportFits(scope, fenced)
			if whole := !strings.Contains(got, "size budget reached"); whole != fits || !reportFits(scope, got) {
				t.Errorf("fill %d+%d: reports whole = %v, a complete style fits = %v, published %d bytes", size, tail, whole, fits, completionBytes(t, got))
			}
			exact = exact || (fits && completionBytes(t, got) == maxCompletionBytes)
			styleMattered = styleMattered || reportFits(scope, indented) != reportFits(scope, fenced)
		}
	}
	if !exact || !styleMattered {
		t.Errorf("the cases reach the limit exactly = %v and depend on the block style = %v", exact, styleMattered)
	}
}

// A path can end in a credential key, alone or before white space. The
// published locator decodes to the path and is left alone by both redactions.
func TestPathWithCredentialKeySurvivesRedaction(t *testing.T) {
	t.Parallel()
	scope := budgetScope()
	keys := []string{"token:", "password =", "api_key=", `"access_key":`, "DB_PASSWORD=", "Authorization: Bearer", "client_secret :"}
	tails := []string{"", " ", "\t", "\n", "\r\n", " \t ", "\t,x", " \n]", "\t\tdir/file.go ", "%09"}
	for _, key := range keys {
		for _, tail := range tails {
			path := "docs/" + key + tail
			// The path reaches the renderer as earlier redaction left it.
			if utils.RedactSecrets(path) != path {
				continue
			}
			discovery := discoveryResults{Candidates: []reviewCandidate{{ID: "1", Model: "m",
				Item: finding{Path: path, Line: "3", Side: "new", Severity: "info", Summary: "s"}}}}
			decisions := map[string]findingDecision{"1": {ID: "1", Disposition: "inconclusive", Reason: "r"}}
			got, err := renderFindingReview(scope, discovery, decisions)
			if err != nil {
				t.Fatal(err)
			}
			_, rest, _ := strings.Cut(got, " · ` ")
			locator, _, found := strings.Cut(rest, " `:3 · m\n")
			if !found || unescapeSourcePath(locator) != path {
				t.Errorf("path %q is published as %q, which decodes to %q", path, locator, unescapeSourcePath(locator))
			}
			encoded, err := json.Marshal(map[string]any{"review_completion": map[string]any{"passed": true, "report": got}})
			if err != nil {
				t.Fatal(err)
			}
			canonical, err := utils.RedactJSON(encoded)
			if err != nil {
				t.Fatal(err)
			}
			var output struct {
				ReviewCompletion struct {
					Report string `json:"report"`
				} `json:"review_completion"`
			}
			if err := json.Unmarshal(canonical, &output); err != nil {
				t.Fatal(err)
			}
			if output.ReviewCompletion.Report != got || utils.RedactSecrets(strings.TrimSpace(got)) != strings.TrimSpace(got) {
				t.Errorf("redaction changed the locator of path %q: %q", path, locator)
			}
		}
	}
}
