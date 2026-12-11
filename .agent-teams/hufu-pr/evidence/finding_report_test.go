package main

import (
	"encoding/json"
	"fmt"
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
	if !strings.Contains(got, "` "+long+" `:3") {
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
	if n := strings.Count(got, "- short limitation "); n != 63 || !strings.HasSuffix(strings.TrimSpace(got), "- "+long) || strings.Contains(got, "omitted") {
		t.Errorf("listed %d of 63 short limitations, long one kept=%v in %d characters", n, strings.Contains(got, long), utf8.RuneCountInString(got))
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

func TestFindingReviewKeepsPriorityUnderFixedBudgets(t *testing.T) {
	t.Parallel()
	scope := prScope{Requested: target{Action: operationReview}}
	discovery := discoveryResults{
		Parts: []discoveryPart{
			{Key: "first report", Report: strings.Repeat("x", 6_000)},
			{Key: "second report", Report: "short model report"},
		},
		Limitations: []string{"an evidence gap"},
	}
	decisions := map[string]findingDecision{}
	for i := range 60 {
		id := fmt.Sprint(i)
		path := fmt.Sprintf("observation-%02d/", i) + strings.Repeat("%", 810)
		discovery.Candidates = append(discovery.Candidates, reviewCandidate{ID: id, Model: "m",
			Item: finding{Path: path, Line: "1", Side: "new", Severity: "low", Summary: id}})
		decisions[id] = findingDecision{ID: id, Disposition: "refuted", Reason: "observation"}
	}
	// The actionable finding appears last in discovery but has first priority.
	discovery.Candidates[59].Item.Path = "actionable.go"
	decisions["59"] = findingDecision{ID: "59", Disposition: "actionable",
		Title: "verified finding", Trigger: "trigger", Impact: "impact",
		Evidence: []string{"artifact:sha256:" + strings.Repeat("a", 64)}}
	got, err := renderFindingReview(scope, discovery, decisions)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"` actionable.go `:1", "artifact:sha256:", "observation-00/", "Findings omitted from the published body:",
		"Model reports truncated in the published body: 1", "short model report", "an evidence gap",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("bounded report is missing %q", want)
		}
	}
	if strings.Index(got, "actionable.go") > strings.Index(got, "observation-00/") ||
		strings.Contains(got, "observation-58/") {
		t.Fatal("findings were not retained in priority order")
	}
	if again, err := renderFindingReview(scope, discovery, decisions); err != nil || again != got {
		t.Fatalf("second render changed the bounded report: %v", err)
	}
}
