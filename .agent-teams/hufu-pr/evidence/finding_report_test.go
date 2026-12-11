package main

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/kjelly/hufu/internal/utils"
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
	body = publishedBody(scope, body)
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
	// Escaping makes an ampersand ten encoded bytes; the item is still complete.
	encoded := discoveryResults{Limitations: []string{"encoded limitation " + strings.Repeat("&", 478)}}
	if body, err := renderFindingReview(scope, encoded, map[string]findingDecision{}); err != nil ||
		!strings.Contains(body, "- encoded limitation "+strings.Repeat("&amp;", 478)+"\n") {
		t.Errorf("a limitation of 497 characters was shortened: %v", err)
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

func TestFindingReviewKeepsPriorityWhenItDoesNotFit(t *testing.T) {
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
		path := fmt.Sprintf("observation-%02d/", i) + strings.Repeat("<", 810)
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
	for _, want := range []string{"` actionable.go `:1", "artifact:sha256:", "observation-00/", "Findings omitted from the published body:", "- an evidence gap\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("fitted report is missing %q", want)
		}
	}
	if strings.Index(got, "actionable.go") > strings.Index(got, "observation-00/") ||
		strings.Contains(got, "observation-58/") {
		t.Fatal("findings were not retained in priority order")
	}
	// The rows published are the leading ones, and the next one does not fit.
	kept := strings.Count(got, "\n- **") - strings.Count(got, "\n- **verified finding**")
	for i := 0; i < kept; i++ {
		if !strings.Contains(got, fmt.Sprintf("observation-%02d/", i)) {
			t.Fatalf("observation %d of the %d published is missing", i, kept)
		}
	}
	for name, shown := range map[string]bool{"first report": strings.Contains(got, "## first report"), "second report": strings.Contains(got, "short model report")} {
		if !shown && !strings.Contains(got, "Model reports omitted from the published body:") {
			t.Errorf("%s is neither published nor counted as omitted", name)
		}
	}
	if !reportFits(scope, got) {
		t.Errorf("fitted report has %d characters", utf8.RuneCountInString(got))
	}
	if again, err := renderFindingReview(scope, discovery, decisions); err != nil || again != got {
		t.Fatalf("second render changed the fitted report: %v", err)
	}
}

// The report is redacted as a canonical action output and again before it is
// published. Neither pass may change the Markdown written around model text.
func TestRenderedReportSurvivesSecretRedaction(t *testing.T) {
	t.Parallel()
	scope := prScope{Requested: target{Action: operationReview}, URL: "https://github.com/octo/project/pull/42",
		HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40)}
	for _, key := range []string{"token:", "token: ", "password =", "api_key:", "client_secret=", "Authorization: Bearer", `"access_key":`, "DB_PASSWORD="} {
		reports := map[string]string{
			"short report":     "one\ntwo\nthree\nfour\n" + key,
			"single line":      key,
			"truncated report": strings.Repeat("x", modelExcerptRunes-len(key)) + key + strings.Repeat("y", 5_000),
			"fence characters": strings.Repeat("`~\n", 40) + key,
		}
		for name, report := range reports {
			t.Run(key+"/"+name, func(t *testing.T) {
				t.Parallel()
				discovery := discoveryResults{
					Parts: []discoveryPart{{Key: "p", Model: "model " + key, Report: report}, {Key: "q", Model: "second", Report: report}},
					Candidates: []reviewCandidate{
						{ID: "1", Model: "m " + key, Item: finding{Path: "dir/" + key, Line: "3", Side: "new", Severity: "error", Summary: "summary " + key}},
						{ID: "2", Model: "m", Item: finding{Path: "dir/" + key + " ", Side: "old", Severity: "info", Summary: key}},
					},
					Limitations: []string{"limitation " + key, key},
				}
				decisions := map[string]findingDecision{
					"1": {ID: "1", Disposition: "actionable", Reason: "reason " + key, Title: "title " + key, Trigger: "trigger " + key, Impact: "impact " + key,
						Evidence: []string{"artifact:sha256:" + strings.Repeat("a", 64)}},
					"2": {ID: "2", Disposition: "refuted", Reason: key},
				}
				sections := 5
				if name == "truncated report" {
					// Earlier long reports take the room, so the excerpt of this
					// one is published and ends right after the key.
					var fillers []discoveryPart
					for i := 0; i < 11; i++ {
						fillers = append(fillers, discoveryPart{Key: fmt.Sprint("filler ", i), Report: strings.Repeat("f", 6_000)})
					}
					discovery.Parts = append(fillers, discovery.Parts...)
					sections += len(fillers)
				}
				got, err := renderFindingReview(scope, discovery, decisions)
				if err != nil {
					t.Fatal(err)
				}
				if cut := strings.Contains(got, strings.TrimSpace(key)+" [REDACTED]\n    [truncated]") || strings.Contains(got, "[REDACTED]\n[truncated]"); cut != (name == "truncated report") {
					t.Errorf("excerpt ending in the key published = %v", cut)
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
				if output.ReviewCompletion.Report != got {
					t.Errorf("canonical output redaction changed the report:\n%s\n--- became ---\n%s", got, output.ReviewCompletion.Report)
				}
				want := strings.TrimSpace(got)
				if published := utils.RedactSecrets(want); published != want {
					t.Errorf("publication redaction changed the report:\n%s\n--- became ---\n%s", want, published)
				}
				if strings.Count(got, "\n## ") != sections || !strings.Contains(got, "\n## "+reviewLabels["limitations"]+"\n\n") {
					t.Errorf("report sections are not intact:\n%s", got)
				}
			})
		}
	}
}

func TestMergedFindingKeepsEachModelSeverity(t *testing.T) {
	t.Parallel()
	scope := prScope{Requested: target{Action: operationReview}}
	tests := []struct {
		name       string
		severities [2]string
		want       []string
		unwanted   string
	}{
		{name: "lower first", severities: [2]string{"info", "error"}, want: []string{"** · error · ", " · first (info) · second (error)\n"}},
		{name: "higher first", severities: [2]string{"error", "info"}, want: []string{"** · error · ", " · first (error) · second (info)\n"}},
		{name: "agreement", severities: [2]string{"warning", "warning"}, want: []string{"** · warning · ", " · first · second\n"}, unwanted: "(warning)"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			var discovery discoveryResults
			decisions := map[string]findingDecision{}
			for i, model := range []string{"first", "second"} {
				id := fmt.Sprint(i)
				discovery.Candidates = append(discovery.Candidates, reviewCandidate{ID: id, Model: model,
					Item: finding{Path: "a.go", Line: "1", Side: "new", Severity: test.severities[i], Summary: "s"}})
				decisions[id] = findingDecision{ID: id, Disposition: "actionable", Reason: "r", Title: "same claim", Trigger: "t", Impact: "i"}
			}
			got, err := renderFindingReview(scope, discovery, decisions)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Count(got, "same claim") != 1 {
				t.Fatalf("the shared claim was not merged into one row:\n%s", got)
			}
			for _, want := range test.want {
				if !strings.Contains(got, want) {
					t.Errorf("merged row is missing %q:\n%s", want, got)
				}
			}
			if test.unwanted != "" && strings.Contains(got, test.unwanted) {
				t.Errorf("merged row repeats an agreed severity:\n%s", got)
			}
		})
	}
}

func TestModelExcerptFitsItsPartBudget(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, report string
		kept         int
	}{
		{name: "newline dense", report: strings.Repeat("a\n", 2_001), kept: modelExcerptRunes},
		{name: "fence and newline dense", report: strings.Repeat("`~\n", 1_400), kept: 0},
		{name: "encoded bytes", report: strings.Repeat("<", 6_000), kept: modelExcerptRunes},
		{name: "plain", report: strings.Repeat("x", 6_000), kept: modelExcerptRunes},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			block, found := excerptBlock(test.report, func(block string) bool { return reportCost(block) <= maxModelPartChars })
			if cost := reportCost(block); !found || cost > maxModelPartChars {
				t.Fatalf("excerpt found=%v costs %d, over the %d allowed for one report", found, cost, maxModelPartChars)
			}
			if test.kept > 0 && !strings.Contains(strings.ReplaceAll(block, "\n    ", "\n"), test.report[:test.kept]) {
				t.Errorf("excerpt does not keep the first %d characters", test.kept)
			}
			// Twelve long reports before these leave no room for them whole.
			scope := prScope{Requested: target{Action: operationReview}}
			var discovery discoveryResults
			for i := 0; i < 12; i++ {
				discovery.Parts = append(discovery.Parts, discoveryPart{Key: fmt.Sprint("filler ", i), Report: strings.Repeat("f", 6_000)})
			}
			discovery.Parts = append(discovery.Parts, discoveryPart{Key: "p", Model: "first", Report: test.report},
				discoveryPart{Key: "p", Model: "second", Report: test.report}, discoveryPart{Key: "p", Model: "third", Report: "short third report"})
			got, err := renderFindingReview(scope, discovery, map[string]findingDecision{})
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"short third report", "Model reports truncated in the published body: "} {
				if !strings.Contains(got, want) {
					t.Errorf("report is missing %q", want)
				}
			}
			// Each is published as its excerpt, or whole where room was left.
			whole := literalBlock(test.report)
			for _, heading := range []string{"## p (first)\n\n", "## p (second)\n\n"} {
				if !strings.Contains(got, heading+block) && !strings.Contains(got, heading+whole) {
					t.Errorf("report after %q is neither its excerpt nor whole", heading)
				}
			}
			if strings.Contains(got, "Model reports omitted") || !reportFits(scope, got) {
				t.Errorf("an excerpt crowded out a later model report, or the report does not fit")
			}
		})
	}
}

func TestInlineTextKeepsReadableCharacters(t *testing.T) {
	t.Parallel()
	tests := []struct{ in, want string }{
		{in: `it's "quoted"`, want: `it's "quoted"`},
		{in: "a < b && c > d", want: "a &lt; b &amp;&amp; c &gt; d"},
		{in: "x = 1", want: `x \= 1`},
		{in: "=== rule", want: `\=\=\= rule`},
		{in: "&#64;", want: `&amp;\#64;`},
	}
	for _, test := range tests {
		if got := reportInline(test.in, 500); got != test.want {
			t.Errorf("reportInline(%q) = %q, want %q", test.in, got, test.want)
		}
	}
}
