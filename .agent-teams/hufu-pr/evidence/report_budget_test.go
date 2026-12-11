package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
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
	complete := utf8.RuneCountInString(missingPatchSection(files, unbounded))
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
