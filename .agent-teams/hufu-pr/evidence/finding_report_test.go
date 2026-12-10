package main

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTranslatedReviewLimitations(t *testing.T) {
	scope := prScope{Requested: target{Action: operationReview}, ResponseLanguage: "zh-TW"}
	addEvidenceGap(&scope, "patch_budget", "First patch gap", 1)
	addEvidenceGap(&scope, "patch_budget", "Second patch gap", 2)
	addEvidenceGap(&scope, "github_patch_gaps", "Missing GitHub patch", 3)

	labels := map[string]string{"patch_budget": "超出修補檔預算", "github_patch_gaps": "GitHub 缺少修補檔"}
	got, err := reviewLimitations(scope, discoveryResults{GapLabels: labels})
	want := []string{"超出修補檔預算 · 1", "超出修補檔預算 · 2", "GitHub 缺少修補檔 · 3"}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("translated gaps = %q, %v, want %q", got, err, want)
	}

	delete(labels, "github_patch_gaps")
	if _, err := reviewLimitations(scope, discoveryResults{GapLabels: labels}); err == nil {
		t.Fatal("missing translation passed")
	}
}

func TestFindingReviewKeepsModelTextLiteral(t *testing.T) {
	t.Parallel()
	scope := prScope{Requested: target{Action: operationReview}, URL: "https://github.com/octo/project/pull/42",
		HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40)}
	raw := "Line one\n# not a heading\n@octocat <script>alert(1)</script>\n```fence```"
	discovery := discoveryResults{Parts: []discoveryPart{{Key: "p", Model: "ollama/first", Report: raw}}}
	got, err := renderFindingReview(scope, discovery, map[string]findingDecision{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "## p \\(ollama/first\\)") && !strings.Contains(got, "ollama/first") {
		t.Errorf("missing part heading:\n%s", got)
	}
	if !strings.Contains(got, "~~~text\n"+raw+"\n~~~\n") {
		t.Errorf("model report is not a literal fenced block:\n%s", got)
	}
	if strings.Contains(got, "\n    ") {
		t.Errorf("report is indented:\n%s", got)
	}
}

func TestFindingRowShowsSeverityExactPathAndInertMentions(t *testing.T) {
	t.Parallel()
	for _, disposition := range []string{"actionable", "low_priority", "inconclusive", "refuted"} {
		t.Run(disposition, func(t *testing.T) {
			t.Parallel()
			scope := prScope{Requested: target{Action: operationReview}, URL: "https://github.com/octo/project/pull/42",
				HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40)}
			discovery := discoveryResults{Candidates: []reviewCandidate{{ID: "1", Model: "m",
				Item: finding{Path: "dir/a  b.go", Line: "3", Side: "new", Severity: "high-sev", Summary: "ping @octocat"}}}}
			decisions := map[string]findingDecision{"1": {ID: "1", Disposition: disposition, Reason: "cc @team", Title: "t @someone", Trigger: "x", Impact: "y"}}
			got, err := renderFindingReview(scope, discovery, decisions)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"high-sev", "` dir/a  b.go `:3"} {
				if !strings.Contains(got, want) {
					t.Errorf("report missing %q:\n%s", want, got)
				}
			}
			for _, bad := range []string{"@octocat", "@team", "@someone"} {
				if strings.Contains(got, bad) {
					t.Errorf("report leaves mention %q active:\n%s", bad, got)
				}
			}
		})
	}
}

func TestObservationRowsKeepExactLongPathsAndStayInline(t *testing.T) {
	t.Parallel()
	scope := prScope{Requested: target{Action: operationReview}, URL: "https://github.com/octo/project/pull/42",
		HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40)}
	long := "dir/a  b/" + strings.Repeat("x", 600) + ".go"
	discovery := discoveryResults{Candidates: []reviewCandidate{{ID: "1", Model: "m",
		Item: finding{Path: long, Line: "3", Side: "new", Severity: "low", Summary: "s"}}}}
	decisions := map[string]findingDecision{"1": {ID: "1", Disposition: "refuted", Reason: "# Heading\n- item", Title: "t", Trigger: "x", Impact: "y"}}
	got, err := renderFindingReview(scope, discovery, decisions)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "[1] "+long) || !strings.Contains(got, "`[1]`:3") {
		t.Errorf("long observation path is not exact:\n%s", got)
	}
	for _, line := range strings.Split(got, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "# ") {
			t.Errorf("model reason became a heading: %q", line)
		}
	}
}

func TestLiteralBlockStaysCompactForFenceHeavyText(t *testing.T) {
	t.Parallel()
	for _, text := range []string{
		strings.Repeat("`", 6000),
		strings.Repeat("`", 3000) + "\n" + strings.Repeat("~", 3000),
		strings.Repeat("`~", 3000),
	} {
		if got := literalBlock(text); len(got) > len(text)+64 {
			t.Errorf("literal block expands %d bytes to %d", len(text), len(got))
		}
	}
	mixed := strings.Repeat("`", 5) + "\n" + strings.Repeat("~", 7)
	// The block is whichever of the fenced and the indented form is shorter.
	got := literalBlock(mixed)
	if shortest := min(len(fencedLiteral(mixed)), len(indentedLiteral(mixed))); len(got) != shortest {
		t.Errorf("mixed block = %.40q (%d bytes), want the shorter form of %d bytes", got, len(got), shortest)
	}
}

func TestReviewReportStaysWithinPublicationBound(t *testing.T) {
	t.Parallel()
	scope := prScope{Requested: target{Action: operationReview}, EvidenceParts: 3, URL: "https://github.com/octo/project/pull/42",
		HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40)}
	report := strings.Repeat("`~", 3000)
	var discovery discoveryResults
	for part := 1; part <= 3; part++ {
		for _, model := range []string{"m1", "m2"} {
			discovery.Parts = append(discovery.Parts, discoveryPart{Key: "p", Part: fmt.Sprint(part), Model: model, Report: report})
		}
	}
	got, err := renderFindingReview(scope, discovery, map[string]findingDecision{})
	if err != nil {
		t.Fatal(err)
	}
	if n := utf8.RuneCountInString(got); n > maxBodyChars {
		t.Errorf("report has %d characters, want at most %d", n, maxBodyChars)
	}

	var many discoveryResults
	for i := range 60 {
		many.Candidates = append(many.Candidates, reviewCandidate{ID: fmt.Sprint(i), Model: "m",
			Item: finding{Path: fmt.Sprintf("%02d", i) + strings.Repeat("%", 1300) + strings.Repeat("x", 9), Line: "1", Side: "new", Severity: "low", Summary: "s"}})
	}
	decisions := map[string]findingDecision{}
	for _, c := range many.Candidates {
		decisions[c.ID] = findingDecision{ID: c.ID, Disposition: "refuted", Reason: "r"}
	}
	got, err = renderFindingReview(scope, many, decisions)
	if err != nil {
		t.Fatal(err)
	}
	if n := utf8.RuneCountInString(got); n > maxBodyChars || !strings.Contains(got, "size budget reached") {
		t.Errorf("observation paths: %d characters, limitation present = %v", n, strings.Contains(got, "size budget reached"))
	}
}

func TestPublishedBodyFitsGitHubLimitWithReportsRowsAndMissingPatches(t *testing.T) {
	t.Parallel()
	scope := prScope{Requested: target{Action: operationReview}, EvidenceParts: 3, URL: "https://github.com/octo/project/pull/42",
		HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40)}
	var discovery discoveryResults
	for part := 1; part <= 3; part++ {
		for _, model := range []string{"m1", "m2"} {
			discovery.Parts = append(discovery.Parts, discoveryPart{Key: "p", Part: fmt.Sprint(part), Model: model, Report: strings.Repeat("`~", 3000)})
		}
	}
	decisions := map[string]findingDecision{}
	for i := range 60 {
		id := fmt.Sprint(i)
		discovery.Candidates = append(discovery.Candidates, reviewCandidate{ID: id, Model: strings.Repeat("m", 200),
			Item: finding{Path: strings.Repeat("p", 500), Line: "7", Side: "old", Severity: "low", Summary: strings.Repeat("s", 280)}})
		decisions[id] = findingDecision{ID: id, Disposition: "refuted", Reason: strings.Repeat("r", 340)}
	}
	for i := range 100 {
		scope.UnavailableFiles = append(scope.UnavailableFiles, fmt.Sprintf("generated/%03d/", i)+strings.Repeat("f", 200))
	}
	body, err := renderFindingReview(scope, discovery, decisions)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "## Evidence part 1 (m1)") {
		t.Errorf("model reports are missing although candidates exist")
	}
	body += missingPatchSection(scope.UnavailableFiles, maxMissingPatchChars)
	if n := utf8.RuneCountInString(body); n > 65536 {
		t.Errorf("published body has %d characters, want at most 65536", n)
	}
	if !strings.Contains(body, "Paths omitted from this list") {
		t.Errorf("missing-patch omission is not named")
	}
}

func TestReportKeepsEveryRowThatFitsTheBody(t *testing.T) {
	t.Parallel()
	scope := prScope{Requested: target{Action: operationReview}, EvidenceParts: 2, URL: "https://github.com/octo/project/pull/42",
		HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40)}
	discovery := discoveryResults{Parts: []discoveryPart{
		{Key: "p", Part: "1", Model: "m1", Report: "short report"},
		{Key: "p", Part: "2", Model: "m2", Report: strings.Repeat("long report. ", 800)},
	}}
	decisions := map[string]findingDecision{}
	for i := range 60 {
		id := fmt.Sprint(i)
		discovery.Candidates = append(discovery.Candidates, reviewCandidate{ID: id, Model: "m",
			Item: finding{Path: fmt.Sprintf("dir/%02d.go", i), Line: "7", Side: "new", Severity: "high", Summary: "summary"}})
		decisions[id] = findingDecision{ID: id, Disposition: "actionable", Title: fmt.Sprintf("title %02d ", i) + strings.Repeat("t", 90),
			Reason: strings.Repeat("r", 150), Trigger: strings.Repeat("g", 150), Impact: strings.Repeat("i", 150)}
	}
	got, err := renderFindingReview(scope, discovery, decisions)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(got, "↳ Trigger"); n != 60 {
		t.Errorf("kept %d of 60 findings that fit the body", n)
	}
	if !strings.Contains(got, "short report") || !strings.Contains(got, "## Evidence part 2 (m2)") {
		t.Errorf("model reports are missing")
	}
	if n := utf8.RuneCountInString(got); n > maxBodyChars {
		t.Errorf("report has %d characters, want at most %d", n, maxBodyChars)
	}
}

func TestReportKeepsEveryExactPathThatFitsTheBody(t *testing.T) {
	t.Parallel()
	scope := prScope{Requested: target{Action: operationReview}, URL: "https://github.com/octo/project/pull/42",
		HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40)}
	var discovery discoveryResults
	decisions := map[string]findingDecision{}
	for i := range 60 {
		id := fmt.Sprint(i)
		discovery.Candidates = append(discovery.Candidates, reviewCandidate{ID: id, Model: "m",
			Item: finding{Path: fmt.Sprintf("%02d", i) + strings.Repeat("%", 800) + "  x", Line: "1", Side: "new", Severity: "low", Summary: "s"}})
		decisions[id] = findingDecision{ID: id, Disposition: "refuted", Reason: "r"}
	}
	got, err := renderFindingReview(scope, discovery, decisions)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "size budget reached") {
		t.Errorf("45 exact paths fit the body but were shortened:\n%.400s", got)
	}
	if !strings.Contains(got, "[60] 59"+strings.Repeat("%", 800)+"  x") {
		t.Errorf("last exact path is missing")
	}
}

func TestReportStaysWithinEncodedOutputLimit(t *testing.T) {
	t.Parallel()
	scope := prScope{Requested: target{Action: operationReview}, EvidenceParts: 4, URL: "https://github.com/octo/project/pull/42",
		HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40)}
	var discovery discoveryResults
	for part := 1; part <= 4; part++ {
		for _, model := range []string{"m1", "m2"} {
			discovery.Parts = append(discovery.Parts, discoveryPart{Key: "p", Part: fmt.Sprint(part), Model: model, Report: strings.Repeat("<", 6000)})
		}
	}
	got, err := renderFindingReview(scope, discovery, map[string]findingDecision{})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(map[string]any{"review_completion": map[string]any{"passed": true, "report": got}})
	if err != nil || len(encoded) >= maxCompletionBytes {
		t.Errorf("encoded completion is %d bytes: %v", len(encoded), err)
	}
	if n := utf8.RuneCountInString(got); n > 65536 {
		t.Errorf("report has %d characters", n)
	}
}

func TestEveryShortModelReportIsShown(t *testing.T) {
	t.Parallel()
	scope := prScope{Requested: target{Action: operationReview}, EvidenceParts: 20, URL: "https://github.com/octo/project/pull/42",
		HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40)}
	var discovery discoveryResults
	for part := 1; part <= 20; part++ {
		discovery.Parts = append(discovery.Parts, discoveryPart{Key: "p", Part: fmt.Sprint(part), Model: "m", Report: fmt.Sprintf("short report %d", part)})
	}
	got, err := renderFindingReview(scope, discovery, map[string]findingDecision{})
	if err != nil {
		t.Fatal(err)
	}
	for part := 1; part <= 20; part++ {
		if !strings.Contains(got, fmt.Sprintf("short report %d\n", part)) {
			t.Errorf("short report %d is missing", part)
		}
	}
}

func TestFindingsAndEveryModelReportShareTheBody(t *testing.T) {
	t.Parallel()
	scope := prScope{Requested: target{Action: operationReview}, EvidenceParts: 32, URL: "https://github.com/octo/project/pull/42",
		HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40)}
	for _, long := range []bool{false, true} {
		var discovery discoveryResults
		decisions := map[string]findingDecision{}
		for part := 1; part <= 32; part++ {
			report := fmt.Sprintf("short report %d", part)
			if long {
				report = strings.Repeat("<", 6000)
			}
			discovery.Parts = append(discovery.Parts, discoveryPart{Key: "p", Part: fmt.Sprint(part), Model: "m", Report: report})
		}
		for i := range 60 {
			id := fmt.Sprint(i)
			discovery.Candidates = append(discovery.Candidates, reviewCandidate{ID: id, Model: "m",
				Item: finding{Path: fmt.Sprintf("%02d", i) + strings.Repeat("%", 800), Line: "1", Side: "new", Severity: "low", Summary: "s"}})
			decisions[id] = findingDecision{ID: id, Disposition: "refuted", Reason: strings.Repeat("r", 40)}
		}
		got, err := renderFindingReview(scope, discovery, decisions)
		if err != nil {
			t.Fatal(err)
		}
		if n := reportCost(got); n > maxBodyChars {
			t.Errorf("long=%v: report costs %d, want at most %d", long, n, maxBodyChars)
		}
		for part := 1; part <= 32; part++ {
			want := fmt.Sprintf("short report %d\n", part)
			if long {
				want = "<<<<<<<<<<<<<<<<<<<<"
			}
			heading := fmt.Sprintf("## Evidence part %d (m)\n\n", part)
			if !strings.Contains(got, heading+"```text\n"+want) && !strings.Contains(got, heading+"    "+want) {
				t.Errorf("long=%v: part %d has no excerpt", long, part)
			}
		}
		if !long && (strings.Contains(got, "Findings omitted") || strings.Contains(got, "source paths shortened")) {
			t.Errorf("rows and short reports that fit were dropped:\n%.300s", got)
		}
	}
}

func TestReportKeepsEverythingThatFitsJustUnderTheLimit(t *testing.T) {
	t.Parallel()
	scope := prScope{Requested: target{Action: operationReview}, EvidenceParts: 32, URL: "https://github.com/octo/project/pull/42",
		HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40)}
	var discovery discoveryResults
	decisions := map[string]findingDecision{}
	for part := 1; part <= 32; part++ {
		discovery.Parts = append(discovery.Parts, discoveryPart{Key: "p", Part: fmt.Sprint(part), Model: "m", Report: fmt.Sprintf("short report %d", part)})
	}
	for i := range 60 {
		id := fmt.Sprint(i)
		discovery.Candidates = append(discovery.Candidates, reviewCandidate{ID: id, Model: "m",
			Item: finding{Path: fmt.Sprintf("%02d", i) + strings.Repeat("x", 990), Line: "1", Side: "new", Severity: "low", Summary: "s"}})
		decisions[id] = findingDecision{ID: id, Disposition: "refuted", Reason: "r"}
	}
	got, err := renderFindingReview(scope, discovery, decisions)
	if err != nil {
		t.Fatal(err)
	}
	if n := utf8.RuneCountInString(got); n < 65000 || n > 65536 {
		t.Fatalf("fixture has %d characters, want a body just under GitHub's limit", n)
	}
	if strings.Contains(got, "omitted") || strings.Contains(got, "shortened") || strings.Count(got, "\n[") < 60 {
		t.Errorf("content that fits the limit was dropped:\n%.300s", got)
	}
}

func TestSourcePathLinesStayDistinct(t *testing.T) {
	t.Parallel()
	paths := []string{"a\nb", "a%0Ab", "a%250Ab", "a%0ab", "a\rb", "a%0Db", "c%41d", "50%25"}
	seen := map[string]string{}
	for _, path := range paths {
		escaped := escapePath(path)
		if strings.ContainsAny(escaped, "\r\n") {
			t.Errorf("escapePath(%q) = %q still has a line break", path, escaped)
		}
		if other, duplicate := seen[escaped]; duplicate {
			t.Errorf("paths %q and %q both render as %q", other, path, escaped)
		}
		seen[escaped] = path
	}
	if got := escapePath("c%41d"); got != "c%41d" {
		t.Errorf("an unrelated percent sign changed: %q", got)
	}
}

func TestMixedEncodingReportsKeepEveryReportThatFitsTheBody(t *testing.T) {
	t.Parallel()
	scope := prScope{Requested: target{Action: operationReview}, EvidenceParts: 8, URL: "https://github.com/octo/project/pull/42",
		HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40)}
	var discovery discoveryResults
	for part := 1; part <= 8; part++ {
		report := strings.Repeat("plain text. ", 500)
		if part <= 5 {
			report = strings.Repeat("<", 6000)
		}
		discovery.Parts = append(discovery.Parts, discoveryPart{Key: "p", Part: fmt.Sprint(part), Model: "m", Report: report})
	}
	got, err := renderFindingReview(scope, discovery, map[string]findingDecision{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "truncated") {
		t.Errorf("reports that fit the body in full were truncated:\n%.300s", got)
	}
	if n, want := strings.Count(got, strings.Repeat("<", 6000)), 5; n != want {
		t.Errorf("complete angle-bracket reports = %d, want %d", n, want)
	}
	encoded, err := json.Marshal(got)
	if err != nil || len(encoded) > 250000 || utf8.RuneCountInString(got) > 65536 {
		t.Errorf("body has %d characters and %d encoded bytes: %v", utf8.RuneCountInString(got), len(encoded), err)
	}
}

func TestMissingPatchSectionDoesNotCountAgainstCompletionSize(t *testing.T) {
	t.Parallel()
	scope := prScope{Requested: target{Action: operationReview}, EvidenceParts: 8, URL: "https://github.com/octo/project/pull/42",
		HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40)}
	var discovery discoveryResults
	for part := 1; part <= 8; part++ {
		discovery.Parts = append(discovery.Parts, discoveryPart{Key: "p", Part: fmt.Sprint(part), Model: "m", Report: strings.Repeat("<", 5000)})
	}
	for i := range 40 {
		scope.UnavailableFiles = append(scope.UnavailableFiles, fmt.Sprintf("generated/%03d/", i)+strings.Repeat("f", 60))
	}
	got, err := renderFindingReview(scope, discovery, map[string]findingDecision{})
	if err != nil {
		t.Fatal(err)
	}
	if size := encodedSize(got); size < 240000 || size > 250000 {
		t.Fatalf("fixture completion is %d encoded bytes, want just under the limit", size)
	}
	if strings.Contains(got, "truncated") || strings.Count(got, strings.Repeat("<", 5000)) != 8 {
		t.Errorf("reports that fit were truncated:\n%.300s", got)
	}
	if n := utf8.RuneCountInString(got + missingPatchSection(scope.UnavailableFiles, maxMissingPatchChars)); n > 65536 {
		t.Errorf("published body has %d characters", n)
	}
}

func TestReportKeepsEverythingUpToGitHubsExactLimit(t *testing.T) {
	t.Parallel()
	base := prScope{Requested: target{Action: operationReview, Number: 62}, EvidenceParts: 8, URL: "https://github.com/octo/project/pull/62",
		HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40)}
	for i := range 30 {
		base.UnavailableFiles = append(base.UnavailableFiles, fmt.Sprintf("generated/%03d/", i)+strings.Repeat("f", 60))
	}
	overhead := utf8.RuneCountInString(reviewMarker(62)+"\n\n") + utf8.RuneCountInString(missingPatchSection(base.UnavailableFiles, maxMissingPatchChars))
	build := func(length int) discoveryResults {
		var discovery discoveryResults
		for part := 1; part <= 8; part++ {
			discovery.Parts = append(discovery.Parts, discoveryPart{Key: "p", Part: fmt.Sprint(part), Model: "m", Report: strings.Repeat("a", length)})
		}
		for i := range 60 {
			discovery.Candidates = append(discovery.Candidates, reviewCandidate{ID: fmt.Sprint(i), Model: "m",
				Item: finding{Path: fmt.Sprintf("%02d", i) + strings.Repeat("x", 950), Line: "1", Side: "new", Severity: "low", Summary: "s"}})
		}
		return discovery
	}
	decisions := map[string]findingDecision{}
	for i := range 60 {
		decisions[fmt.Sprint(i)] = findingDecision{ID: fmt.Sprint(i), Disposition: "refuted", Reason: "r"}
	}
	// Grow the model reports until the whole publication is within a few
	// characters of GitHub's limit.
	low, high := 1, 20000
	for low < high {
		middle := (low + high + 1) / 2
		attempt, err := renderFindingReviewReserving(base, build(middle), decisions, 0, 0, 1<<24, maxBodyChars)
		if err != nil {
			t.Fatal(err)
		}
		if utf8.RuneCountInString(attempt)+overhead <= maxBodyChars {
			low = middle
		} else {
			high = middle - 1
		}
	}
	length := low
	full, err := renderFindingReviewReserving(base, build(length), decisions, 0, 0, 1<<24, maxBodyChars)
	if err != nil {
		t.Fatal(err)
	}
	total := utf8.RuneCountInString(full) + overhead
	if total > maxBodyChars || total < maxBodyChars-70 {
		t.Fatalf("fixture publication has %d characters, want one just under %d", total, maxBodyChars)
	}
	got, err := renderFindingReview(base, build(length), decisions)
	if err != nil {
		t.Fatal(err)
	}
	if got != full {
		t.Errorf("content that fits GitHub's limit was dropped (%d of %d characters kept):\n%.300s", utf8.RuneCountInString(got), utf8.RuneCountInString(full), got)
	}
}

func TestModelTextCannotBecomeALink(t *testing.T) {
	t.Parallel()
	scope := prScope{Requested: target{Action: operationReview}, URL: "https://github.com/octo/project/pull/42",
		HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40)}
	text := "see https://example.com/x, http://example.org, WWW.example.net and a@example.com"
	discovery := discoveryResults{Candidates: []reviewCandidate{{ID: "1", Model: "m",
		Item: finding{Path: "a.go", Line: "1", Side: "new", Severity: "low", Summary: text}}}}
	decisions := map[string]findingDecision{"1": {ID: "1", Disposition: "refuted", Reason: text}}
	got, err := renderFindingReview(scope, discovery, decisions)
	if err != nil {
		t.Fatal(err)
	}
	body := strings.TrimPrefix(got, scope.URL) // the report's own PR link is the only link
	for _, bad := range []string{"https://", "http://", "www.", "WWW.", "@example"} {
		if strings.Contains(body, bad) {
			t.Errorf("model text can still become a link through %q:\n%s", bad, body)
		}
	}
	if !strings.Contains(body, `https\://example.com/x`) {
		t.Errorf("the URL text was not kept:\n%s", body)
	}
}

func TestEveryLimitationIsListedWhenTheBodyFits(t *testing.T) {
	t.Parallel()
	scope := prScope{Requested: target{Action: operationReview}, URL: "https://github.com/octo/project/pull/42",
		HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40)}
	var discovery discoveryResults
	for i := range 10 {
		discovery.Limitations = append(discovery.Limitations, fmt.Sprintf("limitation %02d ", i)+strings.Repeat("l", 400))
	}
	got, err := renderFindingReview(scope, discovery, map[string]findingDecision{})
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(got, "- limitation "); n != 10 || strings.Contains(got, "omitted") {
		t.Errorf("listed %d of 10 limitations in a %d-character body:\n%.200s", n, utf8.RuneCountInString(got), got[len(got)-300:])
	}
}

func TestMissingPatchListKeepsEveryPathThatFits(t *testing.T) {
	t.Parallel()
	files := []string{strings.Repeat("<", 1000) + ".go", strings.Repeat(">", 1000) + ".go"}
	section := missingPatchSection(files, maxMissingPatchChars)
	if strings.Contains(section, "omitted") || !strings.Contains(section, files[0]) || !strings.Contains(section, files[1]) {
		t.Errorf("paths that fit within %d characters were dropped:\n%.200s", maxMissingPatchChars, section)
	}
	if n := utf8.RuneCountInString(section); n > maxMissingPatchChars {
		t.Errorf("section has %d characters", n)
	}
	room := utf8.RuneCountInString(section) - 1
	limited := missingPatchSection(files, room)
	if n := utf8.RuneCountInString(limited); n > room || !strings.Contains(limited, "Paths omitted from this list: 1") {
		t.Errorf("a section limited to %d characters has %d and %.80q", room, n, limited)
	}
	if missingPatchSection(files, 10) != "" {
		t.Errorf("a section that cannot fit its heading should be empty")
	}
}

func TestSmallReportListsEveryLimitationInFull(t *testing.T) {
	t.Parallel()
	scope := prScope{Requested: target{Action: operationReview}, URL: "https://github.com/octo/project/pull/42",
		HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40)}
	var discovery discoveryResults
	for i := range 63 {
		discovery.Limitations = append(discovery.Limitations, fmt.Sprintf("short limitation %02d", i))
	}
	long := "long limitation " + strings.Repeat("l", 481)
	discovery.Limitations = append(discovery.Limitations, long)
	got, err := renderFindingReview(scope, discovery, map[string]findingDecision{})
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(got, "- short limitation "); n != 63 || !strings.HasSuffix(got, "- "+long) || strings.Contains(got, "omitted") {
		t.Errorf("listed %d of 63 short limitations, long one kept=%v in %d characters", n, strings.Contains(got, long), utf8.RuneCountInString(got))
	}
}

func TestMissingPatchListFitsExactlyInTheRoomLeft(t *testing.T) {
	t.Parallel()
	files := []string{"a.go", "b.go"}
	full := missingPatchSection(files, 1000)
	for _, room := range []int{utf8.RuneCountInString(full), utf8.RuneCountInString(full) + 1} {
		if got := missingPatchSection(files, room); got != full {
			t.Errorf("room %d: the complete list that fits was reduced to %q", room, got)
		}
	}
	if got := missingPatchSection(files, utf8.RuneCountInString(full)-1); strings.Contains(got, "b.go") {
		t.Errorf("a list one character too long was not shortened: %q", got)
	}
}

func TestLimitationWithEscapedCharactersIsListedInFull(t *testing.T) {
	t.Parallel()
	scope := prScope{Requested: target{Action: operationReview}, URL: "https://github.com/octo/project/pull/42",
		HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40)}
	for _, char := range []string{"&", "<", `"`, "'", "@", `\`, "#"} {
		limitation := strings.Repeat(char, 497)
		discovery := discoveryResults{Limitations: []string{limitation}}
		got, err := renderFindingReview(scope, discovery, map[string]findingDecision{})
		if err != nil {
			t.Fatal(err)
		}
		want := "- " + reportInline(limitation, maxCompletionBytes)
		if !strings.Contains(got, want) || strings.Contains(got, "…") || strings.Contains(got, "omitted") {
			t.Errorf("a 497-character limitation of %q was shortened or dropped (%d characters in the report)", char, utf8.RuneCountInString(got))
		}
	}
}

func TestPublishedReportKeepsEverythingThatFitsExactly(t *testing.T) {
	t.Parallel()
	scope := prScope{Requested: target{Action: operationReview, Number: 62}, URL: "https://github.com/octo/project/pull/62",
		HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40)}
	build := func(length int) discoveryResults {
		return discoveryResults{Parts: []discoveryPart{{Key: "p", Part: "1", Model: "m", Report: strings.Repeat("a", length)}}}
	}
	overhead := utf8.RuneCountInString(reviewMarker(62) + "\n\n")
	// The publication step trims the report, so the trailing newline is not
	// published and must not count against the limit.
	low, high := 1, 70000
	for low < high {
		middle := (low + high + 1) / 2
		got, err := renderFindingReviewReserving(scope, build(middle), map[string]findingDecision{}, 0, 0, 1<<24, maxBodyChars)
		if err != nil {
			t.Fatal(err)
		}
		if utf8.RuneCountInString(got)+overhead <= maxBodyChars {
			low = middle
		} else {
			high = middle - 1
		}
	}
	full, _ := renderFindingReviewReserving(scope, build(low), map[string]findingDecision{}, 0, 0, 1<<24, maxBodyChars)
	if n := utf8.RuneCountInString(full) + overhead; n != maxBodyChars {
		t.Fatalf("fixture publication has %d characters, want exactly %d", n, maxBodyChars)
	}
	got, err := renderFindingReview(scope, build(low), map[string]findingDecision{})
	if err != nil {
		t.Fatal(err)
	}
	if got != full {
		t.Errorf("a report that fills GitHub's limit exactly was truncated (%d of %d characters)", utf8.RuneCountInString(got), utf8.RuneCountInString(full))
	}
	if strings.TrimSpace(got) != got {
		t.Errorf("the report carries surrounding whitespace that publication removes")
	}
}

func TestShortestModelExcerptIsKeptWhenAnIndentedBlockIsCheaper(t *testing.T) {
	t.Parallel()
	// Once both fence characters have runs of nine, the literal block is
	// indented and cheaper, so the rendered cost of a prefix does not grow with
	// its length and a binary search over the length can stop below the excerpt.
	text := []byte(strings.Repeat("x", 500))
	copy(text, strings.Repeat("`", 9))
	copy(text[180:], strings.Repeat("~", 9))
	floor := excerptCost(string(text))
	block, cut := fitLiteral(string(text), floor)
	if block == "" || !cut || reportCost(block) > floor {
		t.Errorf("an excerpt that fits its reserved %d characters was dropped or exceeded it (cut=%v, %d characters)", floor, cut, reportCost(block))
	}
}

func TestMissingPatchListKeepsPathsWhenAnIndentedBlockIsCheaper(t *testing.T) {
	t.Parallel()
	// The length of the list is not monotonic in the number of paths: once both
	// fence characters have long runs the list is an indented block, which is
	// shorter than the fenced list of fewer paths.
	files := []string{"~~~~~~``````````/~~~~~~", "~~~~~~~~~~", "a", "`~~~~~~", "b~~~~~~~~~~~~~~~~``````~", "aa~~~~~~"}
	const budget = 135
	got := missingPatchSection(files, budget)
	if n := utf8.RuneCountInString(got); n > budget {
		t.Fatalf("section has %d characters, over its %d budget", n, budget)
	}
	if utf8.RuneCountInString(got) != budget {
		t.Errorf("the longest list that fits %d characters was not published (%d characters):\n%s", budget, utf8.RuneCountInString(got), got)
	}
}

func TestFitLiteralKeepsTheLongestPrefixThatFits(t *testing.T) {
	t.Parallel()
	// The rendered cost is not monotonic in the length of the prefix: runs of
	// both fence characters switch the block to an indented one and back.
	rng := rand.New(rand.NewSource(5))
	pieces := []string{"`", "~", "x", "\n", strings.Repeat("`", 10), strings.Repeat("~", 10), strings.Repeat("`", 6), strings.Repeat("~", 6), "word "}
	checked := 0
	for range 400 {
		var b strings.Builder
		for range 80 + rng.Intn(200) {
			b.WriteString(pieces[rng.Intn(len(pieces))])
		}
		text, limit := b.String(), 150+rng.Intn(500)
		if reportCost(literalBlock(text)) <= limit {
			continue
		}
		runes := []rune(strings.TrimSpace(normalizeNewlines(text)))
		best := 0
		for length := 1; length <= len(runes); length++ {
			if reportCost(literalBlock(string(runes[:length])+"\n[truncated]")) <= limit {
				best = length
			}
		}
		want := ""
		if best >= minTruncatedPartChars {
			want = literalBlock(string(runes[:best]) + "\n[truncated]")
		}
		if got, _ := fitLiteral(text, limit); got != want {
			t.Fatalf("limit %d: kept %d characters of the block, want the longest prefix that fits (%d characters)", limit, len(got), len(want))
		}
		checked++
	}
	if checked < 100 {
		t.Fatalf("only %d cases checked", checked)
	}
}

func TestLimitationCannotStartAList(t *testing.T) {
	t.Parallel()
	scope := prScope{Requested: target{Action: operationReview}, URL: "https://github.com/octo/project/pull/42",
		HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40)}
	marker := regexp.MustCompile(`^(?:[-+*>=]|\d+[.)])`)
	for _, text := range []string{"- nested", "+ nested", "* nested", "1. nested", "12) nested", "> quote", "---", "===", "1.", "- "} {
		discovery := discoveryResults{Limitations: []string{text}}
		got, err := renderFindingReview(scope, discovery, map[string]findingDecision{})
		if err != nil {
			t.Fatal(err)
		}
		_, section, found := strings.Cut(got, "## "+reviewLabels["limitations"]+"\n\n")
		if !found {
			t.Fatalf("no limitations section for %q:\n%s", text, got)
		}
		for _, line := range strings.Split(strings.TrimSpace(section), "\n") {
			if item, listed := strings.CutPrefix(line, "- "); listed && marker.MatchString(item) {
				t.Errorf("limitation %q can start a nested Markdown block: %q", text, line)
			}
		}
	}
}

func TestFitLiteralKeepsTheLongestPrefixOfAMixedFenceExcerpt(t *testing.T) {
	t.Parallel()
	// A binary search over the length stops at 232 characters of this text
	// although 236 fit the limit, because the indented style is cheaper for
	// some prefixes than the fenced style of shorter ones.
	text := "word ~~`a\na\nword ~~~~~~~~~~~~~~~~`~~~~~~~~~````````word ~~~~~~~~~word x````````word word `````````~\n\n`````````````````````````~~~~~~~~x`````````````````~~~~~~~~~~~~~~~~````````````````~~~~~~~~`````````xa\n~~~~~~~~~x~a\n\n~~~~~~~~~~~~~~~~~~~xword ~~~~~~~~~\n`a\n\n`````````\n`word `~~~~~~~~~"
	const limit = 285
	runes := []rune(strings.TrimSpace(normalizeNewlines(text)))
	got, cut := fitLiteral(text, limit)
	want := literalBlock(string(runes[:236]) + "\n[truncated]")
	if !cut || got != want {
		t.Errorf("kept the wrong prefix (cut=%v):\n%s\nwant 236 characters:\n%s", cut, got, want)
	}
}

func TestLiteralBlockUsesTheShorterForm(t *testing.T) {
	t.Parallel()
	// Runs of seven of each fence character give an eight-character fence, which
	// costs more than indenting a single line.
	text := strings.Repeat("`", 7) + strings.Repeat("~", 7) + " tail"
	if got := literalBlock(text); got != indentedLiteral(text) {
		t.Errorf("literal block = %q, want the shorter indented form %q", got, indentedLiteral(text))
	}
	if got := literalBlock("plain\ntext\nover\nfour\nlines"); got != fencedLiteral("plain\ntext\nover\nfour\nlines") {
		t.Errorf("a plain multi-line text should stay fenced, got %q", got)
	}
}

func TestMissingPatchListUsesTheShorterForm(t *testing.T) {
	t.Parallel()
	mark := strings.Repeat("`", 7) + strings.Repeat("~", 7)
	files := []string{mark + "-a.go", mark + "-b.go", mark + "-c.go", mark + "-d.go"}
	complete := missingPatchSection(files, 1<<20)
	budget := utf8.RuneCountInString(complete)
	if budget >= utf8.RuneCountInString("\n\n## Missing or incomplete patches\n\n"+fencedLiteral(strings.Join(files, "\n"))) {
		t.Fatalf("fixture does not make the indented list shorter")
	}
	if got := missingPatchSection(files, budget); got != complete {
		t.Errorf("the complete list that fits %d characters was shortened:\n%s", budget, got)
	}
}

func TestModelReportsKeepEveryReportWhenTheIndentedFormFits(t *testing.T) {
	t.Parallel()
	scope := prScope{Requested: target{Action: operationReview, Number: 62}, EvidenceParts: 12, URL: "https://github.com/octo/project/pull/62",
		HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40)}
	mark := strings.Repeat("`", 7) + strings.Repeat("~", 7)
	build := func(length int) discoveryResults {
		var discovery discoveryResults
		for part := 1; part <= 12; part++ {
			discovery.Parts = append(discovery.Parts, discoveryPart{Key: "p", Part: fmt.Sprint(part), Model: "m", Report: mark + strings.Repeat("a", length)})
		}
		return discovery
	}
	overhead := utf8.RuneCountInString(reviewMarker(62) + "\n\n")
	low, high := 1, 20000
	for low < high {
		middle := (low + high + 1) / 2
		attempt, err := renderFindingReviewReserving(scope, build(middle), map[string]findingDecision{}, 0, 0, 1<<24, maxBodyChars)
		if err != nil {
			t.Fatal(err)
		}
		if utf8.RuneCountInString(attempt)+overhead <= maxBodyChars {
			low = middle
		} else {
			high = middle - 1
		}
	}
	full, _ := renderFindingReviewReserving(scope, build(low), map[string]findingDecision{}, 0, 0, 1<<24, maxBodyChars)
	// Each report grows by one character at a time, so 12 reports leave at most
	// 11 characters of the limit unused.
	if n := utf8.RuneCountInString(full) + overhead; n > maxBodyChars || n < maxBodyChars-12 {
		t.Fatalf("fixture publication has %d characters, want one just under %d", n, maxBodyChars)
	}
	got, err := renderFindingReview(scope, build(low), map[string]findingDecision{})
	if err != nil {
		t.Fatal(err)
	}
	if got != full || strings.Count(got, "\n    "+mark) != 12 {
		t.Errorf("model reports that fit the limit in the indented form were truncated or fenced (%d of %d characters)", utf8.RuneCountInString(got), utf8.RuneCountInString(full))
	}
}
