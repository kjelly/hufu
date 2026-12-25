package main

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"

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
	if !strings.Contains(got, "\n\n    "+strings.ReplaceAll(raw, "\n", "\n    ")+"\n") {
		t.Errorf("model report is not a literal indented block:\n%s", got)
	}
}

// Publication redacts the whole report, and the shared redactor takes the next
// token after an empty credential key as its value, even across lines.
func TestFindingReviewKeepsStructureWhenModelTextEndsWithCredentialKey(t *testing.T) {
	t.Parallel()
	scope := prScope{Requested: target{Action: operationReview}, URL: "https://github.com/octo/project/pull/42",
		HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40)}
	discovery := discoveryResults{Parts: []discoveryPart{{Key: "p", Model: "m", Report: "Summary\ntoken:"}},
		Limitations: []string{"limit one"}}
	got, err := renderFindingReview(scope, discovery, map[string]findingDecision{})
	if err != nil {
		t.Fatal(err)
	}
	published := utils.RedactSecrets(strings.TrimSpace(got))
	for _, want := range []string{"\n    Summary\n    token:\n", "\n## Evidence limitations\n\n- limit one"} {
		if !strings.Contains(published, want) {
			t.Errorf("published report lacks %q:\n%s", want, published)
		}
	}
}

func TestFindingRowShowsSeverityAndInertMentions(t *testing.T) {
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
			detail, err := renderFindingReviewDetail(scope, discovery, decisions)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(detail, "high-sev") {
				t.Errorf("detail report missing the severity:\n%s", detail)
			}
			for _, bad := range []string{"@octocat", "@team", "@someone"} {
				if strings.Contains(got, bad) || strings.Contains(detail, bad) {
					t.Errorf("report leaves mention %q active:\ngot=%s\ndetail=%s", bad, got, detail)
				}
			}
			if disposition == "actionable" || disposition == "low_priority" {
				if !strings.Contains(got, "high-sev") {
					t.Errorf("default report missing the severity:\n%s", got)
				}
				return
			}
			if strings.Contains(got, "high-sev") || strings.Contains(got, "ping") || strings.Contains(got, "cc ") ||
				strings.Contains(got, "<details>") || !strings.Contains(got, "hufu results report") {
				t.Errorf("default report leaked unconfirmed finding or missed detail command:\n%s", got)
			}
		})
	}
}

func TestFindingReviewFallsBackToPlainLayoutWhenTooLarge(t *testing.T) {
	t.Parallel()
	scope := prScope{Requested: target{Action: operationReview}, URL: "https://github.com/octo/project/pull/42",
		HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40)}
	nearLimit := strings.Repeat("x", maxStructuredReviewRunes-2000)
	tests := []struct {
		name        string
		report      string
		unavailable []string
		structured  bool
	}{
		{name: "fits", report: "short report", structured: true},
		{name: "too large", report: strings.Repeat("x", maxStructuredReviewRunes), structured: false},
		{name: "fits without missing patches", report: nearLimit, structured: true},
		{name: "too large with missing patches", report: nearLimit, unavailable: []string{strings.Repeat("p", 3000)}, structured: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			scope := scope
			scope.UnavailableFiles = tt.unavailable
			discovery := discoveryResults{Parts: []discoveryPart{{Key: "p", Model: "m", Report: tt.report}}}
			got, err := renderFindingReview(scope, discovery, map[string]findingDecision{})
			if err != nil {
				t.Fatal(err)
			}
			if structured := strings.Contains(got, "\n\n    "+tt.report+"\n"); structured != tt.structured {
				t.Errorf("structured layout = %t, want %t", structured, tt.structured)
			}
			if !strings.Contains(got, tt.report) {
				t.Error("report text is missing")
			}
			if len(tt.unavailable) > 0 && !strings.Contains(got, "## Missing or incomplete patches\n\n- "+tt.unavailable[0]) {
				t.Error("missing patches section is missing")
			}
		})
	}
}

func TestFindingReviewKeepsLineStartMarkersLiteral(t *testing.T) {
	t.Parallel()
	scope := prScope{Requested: target{Action: operationReview}, URL: "https://github.com/octo/project/pull/42",
		HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40)}
	tests := []struct {
		name string
		text string
		want string
	}{
		{name: "heading", text: "## heading", want: "\\## heading"},
		{name: "bullet", text: "- item", want: "\\- item"},
		{name: "plus bullet", text: "+ item", want: "\\+ item"},
		{name: "ordered", text: "12. item", want: "12\\. item"},
		{name: "ordered paren", text: "3) item", want: "3\\) item"},
		{name: "setext", text: "===", want: "\\==="},
		{name: "entity kept", text: "it's #1", want: "it&#39;s #1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			discovery := discoveryResults{
				Candidates:  []reviewCandidate{{ID: "1", Model: "m", Item: finding{Path: "a.go", Line: "3", Side: "new", Severity: "low", Summary: "s"}}},
				Limitations: []string{tt.text},
			}
			decisions := map[string]findingDecision{"1": {ID: "1", Disposition: "actionable", Title: "t", Trigger: "x", Impact: "y", Reason: tt.text}}
			got, err := renderFindingReview(scope, discovery, decisions)
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range []string{"\n  " + tt.want + " (", "\n- " + tt.want + "\n"} {
				if !strings.Contains(got, line) {
					t.Errorf("report missing %q:\n%s", line, got)
				}
			}
			detailDecisions := map[string]findingDecision{"1": {ID: "1", Disposition: "inconclusive", Reason: tt.text}}
			detail, err := renderFindingReviewDetail(scope, discovery, detailDecisions)
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range []string{"\n  " + tt.want + " (", "\n- " + tt.want + "\n"} {
				if !strings.Contains(detail, line) {
					t.Errorf("detail report missing %q:\n%s", line, detail)
				}
			}
		})
	}
}

// TestLongLimitationsAndGapLabelsKeepGapCounts covers the submissions that
// blocked reviews before issue #168: a 593-character limitation and a
// 228-character gap label. The kind and counts still come from the verified
// scope, and the report keeps its bounded presentation.
func TestLongLimitationsAndGapLabelsKeepGapCounts(t *testing.T) {
	t.Parallel()
	scope := prScope{Requested: target{Action: operationReview, Repository: "octo/project", Number: 42}, URL: "https://github.com/octo/project/pull/42",
		HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40), ResponseLanguage: "zh-TW"}
	addEvidenceGap(&scope, "evidence_redaction", "Evidence was redacted in 2 of 5 sections.", 2, 5)
	longLabel := strings.Repeat("缺", 228)
	labels := map[string]string{}
	for _, key := range []string{"head", "base", "old", "source_paths", "actionable", "no_actionable", "low_priority",
		"inconclusive", "refuted", "limitations", "trigger", "impact", "evidence", "readiness"} {
		labels[key] = key
	}
	labels["limitations"] = "證據限制"
	discovery := discoveryResults{
		Labels:      labels,
		GapLabels:   map[string]string{"evidence_redaction": longLabel},
		Limitations: []string{strings.Repeat("路徑", 296) + "。"},
	}
	limits, err := reviewLimitations(scope, discovery)
	if err != nil || len(limits) != 2 || limits[0] != longLabel+" · 2 · 5" || limits[1] != discovery.Limitations[0] {
		t.Fatalf("limitations = %q, %v; want the complete label with its verified counts and the complete limitation", limits, err)
	}
	report, err := renderFindingReview(scope, discovery, map[string]findingDecision{})
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(report, "\n") {
		if strings.HasPrefix(line, "- ") && len(line) > 440+len("- ")+len("\"\"") {
			t.Errorf("report line exceeds the presentation budget: %d bytes", len(line))
		}
	}
	if !strings.Contains(report, "## 證據限制") || !strings.Contains(report, "缺缺缺") {
		t.Fatalf("report lost its limitations section: %s", report)
	}
}

// TestFinalReportKeepsGapCountsOnTheGapBullet asserts on the rendered
// Markdown, not on the structured limitations: the verified counts stay on
// the same bullet as the label whatever the label and impact text look like.
func TestFinalReportKeepsGapCountsOnTheGapBullet(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		label   string
		counts  []int
		effects []string
	}{
		{name: "short label", label: "部分證據已遮蔽", counts: []int{2, 5}},
		{name: "long label", label: strings.Repeat("缺", 228), counts: []int{2, 5}},
		{name: "multi-digit counts", label: strings.Repeat("缺", 228), counts: []int{1234, 56789}},
		{name: "escaped characters", label: strings.Repeat("<缺>&\"", 120), counts: []int{2, 5}},
		{name: "block marker label", label: "- " + strings.Repeat("缺", 228), counts: []int{2, 5}},
		{name: "long label with impact", label: strings.Repeat("缺", 228), counts: []int{2, 5},
			effects: []string{"無法比對字面值", strings.Repeat("影響", 150)}},
		{name: "short label with long impact", label: "遮蔽", counts: []int{2, 5}, effects: []string{strings.Repeat("影響", 300)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			scope := prScope{Requested: target{Action: operationReview, Repository: "octo/project", Number: 42}, URL: "https://github.com/octo/project/pull/42",
				HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40), ResponseLanguage: "zh-TW"}
			addEvidenceGap(&scope, "evidence_redaction", "Evidence was redacted.", tt.counts...)
			labels := map[string]string{}
			for _, key := range []string{"head", "base", "old", "source_paths", "actionable", "no_actionable", "low_priority",
				"inconclusive", "refuted", "limitations", "trigger", "impact", "evidence", "readiness"} {
				labels[key] = key
			}
			labels["limitations"] = "證據限制"
			discovery := discoveryResults{
				Labels:    labels,
				GapLabels: map[string]string{"evidence_redaction": tt.label},
				Impacts:   map[string][]string{"evidence_redaction": tt.effects},
			}
			report, err := renderFindingReview(scope, discovery, map[string]findingDecision{})
			if err != nil {
				t.Fatal(err)
			}
			var counts string
			for _, count := range tt.counts {
				counts += " · " + strconv.Itoa(count)
			}
			var bullets []string
			for _, line := range strings.Split(report, "\n") {
				if strings.HasPrefix(line, "- ") {
					bullets = append(bullets, strings.TrimPrefix(line, "- "))
				}
			}
			if len(bullets) != 1 || !strings.Contains(bullets[0], counts) {
				t.Fatalf("gap bullet lost its counts %q: %q", counts, bullets)
			}
			if encoded, _ := json.Marshal(bullets[0]); len(encoded) > 440 {
				t.Errorf("gap bullet is %d bytes encoded, want at most 440", len(encoded))
			}
			if len(tt.effects) > 0 && !strings.Contains(bullets[0], counts+" · ") {
				t.Errorf("gap bullet lost its impact text: %q", bullets[0])
			}
		})
	}
}

// A long impact must not hide the ones after it: the summary counts what it
// leaves out and the detail record lists every distinct impact in full.
func TestMergedImpactsStayReadable(t *testing.T) {
	t.Parallel()
	const kind = "patch_redaction"
	prepareStep := "PrepareStep 的部分欄位被遮蔽，無法確認准入與結算是否使用相同估算值。"
	long := "測試數值被遮蔽：" + strings.Repeat("無法核對預算上限與預期用量，", 20) + "測試結論未經驗證。"
	longEnglish := "Test values are masked: " + strings.Repeat("the expected usage cannot be compared, ", 15) + "so the assertions are unverified."
	tests := []struct {
		name     string
		language string
		label    string
		impacts  []string
		want     []string // distinct impacts in the detail record
		hidden   int
	}{
		{name: "short impacts", language: "zh-TW", impacts: []string{"測試數值被遮蔽。", prepareStep}, want: []string{"測試數值被遮蔽。", prepareStep}},
		{name: "long multibyte impact first", language: "zh-TW", impacts: []string{long, prepareStep}, want: []string{long, prepareStep}, hidden: 2},
		{name: "long impact last", language: "zh-TW", impacts: []string{prepareStep, long}, want: []string{prepareStep, long}, hidden: 1},
		{name: "repeated impacts", language: "zh-TW", impacts: []string{long, prepareStep, long, " " + prepareStep + "\n"}, want: []string{long, prepareStep}, hidden: 2},
		{name: "repeated short impact", language: "zh-TW", impacts: []string{prepareStep, prepareStep}, want: []string{prepareStep}},
		{name: "long label", language: "zh-TW", label: strings.Repeat("缺", 228), impacts: []string{"測試數值被遮蔽。", long}, want: []string{"測試數值被遮蔽。", long}, hidden: 1},
		{name: "English long impact first", language: "en", impacts: []string{longEnglish, "Fields in PrepareStep are masked."}, want: []string{longEnglish, "Fields in PrepareStep are masked."}, hidden: 2},
		{name: "English short impacts", language: "en", impacts: []string{"Test values are masked.", "Fields in PrepareStep are masked."}, want: []string{"Test values are masked.", "Fields in PrepareStep are masked."}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			scope := prScope{Requested: target{Action: operationReview, Repository: "kjelly/hufu", Number: 263}, URL: "https://github.com/kjelly/hufu/pull/263",
				HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40), ResponseLanguage: tt.language}
			addEvidenceGap(&scope, kind, "Recognizable credentials were masked in 2 patches.", 2, 0)
			label := tt.label
			if label == "" {
				label = "部分修補檔已遮蔽"
			}
			discovery := discoveryResults{Labels: map[string]string{}, GapLabels: map[string]string{kind: label}}
			for name, text := range reviewLabels {
				discovery.Labels[name] = text
			}
			var notes []reviewLimitation
			for _, impact := range tt.impacts {
				notes = append(notes, reviewLimitation{Kind: kind, Impact: impact})
			}
			discovery.addLimitations(scope, notes)

			report, err := renderFindingReviewForRun(scope, discovery, map[string]findingDecision{}, "run-263")
			if err != nil {
				t.Fatal(err)
			}
			_, limits, _ := strings.Cut(report, "## Evidence limitations\n\n")
			lines := strings.Split(strings.TrimSpace(limits), "\n")
			if encoded := jsonString(strings.TrimPrefix(lines[0], "- ")); len(encoded) > maxLimitationLineBytes {
				t.Errorf("summary line is %d bytes encoded, want at most %d", len(encoded), maxLimitationLineBytes)
			}
			wantLines := 1
			if tt.hidden > 0 {
				wantLines = 2
				want := "  - Impacts not shown in full: " + strconv.Itoa(tt.hidden) + " of " + strconv.Itoa(len(tt.want)) +
					" · `hufu results report --team hufu-pr --all-branches --run run-263`"
				if len(lines) < 2 || lines[1] != want {
					t.Errorf("summary lacks %q:\n%s", want, limits)
				}
			}
			if len(lines) != wantLines {
				t.Errorf("summary has %d limitation lines, want %d:\n%s", len(lines), wantLines, limits)
			}
			visible := 0
			for _, impact := range tt.want {
				if strings.Contains(lines[0], impact) {
					visible++
				}
			}
			if visible != len(tt.want)-tt.hidden {
				t.Errorf("summary shows %d impacts in full, want %d:\n%s", visible, len(tt.want)-tt.hidden, limits)
			}

			detail, err := renderFindingReviewDetail(scope, discovery, map[string]findingDecision{})
			if err != nil {
				t.Fatal(err)
			}
			var rows []string
			for _, line := range strings.Split(detail, "\n") {
				if row, found := strings.CutPrefix(line, "  - "); found {
					rows = append(rows, row)
				}
			}
			if !slices.Equal(rows, tt.want) {
				t.Errorf("detail impacts = %q, want %q", rows, tt.want)
			}
		})
	}
}

func TestReviewReasonUsesCharactersAndSeparatesUnconfirmedDetails(t *testing.T) {
	scope := prScope{Requested: target{Action: operationReview}}
	discovery := discoveryResults{Candidates: []reviewCandidate{{ID: "1", Model: "m", Item: finding{Summary: "unconfirmed claim"}}}}
	reason := strings.Repeat("證", 1900) + "結論"
	decisions := map[string]findingDecision{"1": {Disposition: "inconclusive", Reason: reason}}
	report, err := renderFindingReview(scope, discovery, decisions)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(report, "No actionable findings confirmed.") ||
		!strings.Contains(report, "Inconclusive candidates: 1") ||
		strings.Contains(report, "<details>") || strings.Contains(report, "</details>") ||
		strings.Contains(report, "unconfirmed claim") || strings.Contains(report, reason) {
		t.Fatalf("default report did not keep unconfirmed details out of default output:\n%s", report)
	}
	detail, err := renderFindingReviewDetail(scope, discovery, decisions)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(detail, "Inconclusive candidates (1)") ||
		!strings.Contains(detail, "unconfirmed claim") || !strings.Contains(detail, reason) ||
		strings.Contains(detail, "<details>") {
		t.Fatalf("detail report missing candidate or reason:\n%s", detail)
	}
	if reviewReason(strings.Repeat("證", 2001), 2000) != strings.Repeat("證", 1999)+"…" {
		t.Fatal("incorrect character budget")
	}
}

func TestDefaultAndDetailFindingReports(t *testing.T) {
	t.Parallel()
	zhLabels := map[string]string{
		"head": "Head", "base": "Base", "old": "old", "source_paths": "來源路徑",
		"actionable": "值得修正的問題", "no_actionable": "未確認任何需修正的問題。",
		"low_priority": "低優先觀察", "inconclusive": "證據不足的候選問題",
		"refuted": "已排除的候選問題", "limitations": "證據限制",
		"trigger": "觸發條件", "impact": "影響", "evidence": "查證依據", "readiness": "就緒",
	}
	t.Run("pr197 three inconclusive candidates", func(t *testing.T) {
		t.Parallel()
		scope := prScope{
			Requested:        target{Action: operationReview, Repository: "kjelly/hufu", Number: 197},
			URL:              "https://github.com/kjelly/hufu/pull/197",
			HeadSHA:          "ebb6f63a" + strings.Repeat("0", 32),
			BaseSHA:          strings.Repeat("b", 40),
			UnavailableFiles: []string{"internal/team/runtime_outputs.go"},
		}
		addEvidenceGap(&scope, "patch_budget", "1 complete file patches exceeded the review evidence budget.", 1)
		discovery := discoveryResults{
			Candidates: []reviewCandidate{
				{ID: "a/0", Model: "ollama/minimax-m3:cloud", Item: finding{Path: "internal/team/result_candidate.go", Line: "142", Side: "new", Severity: "error", Summary: "Nil base dereference"}},
				{ID: "a/1", Model: "ollama/minimax-m3:cloud", Item: finding{Path: "internal/tools/submit.go", Line: "88", Side: "new", Severity: "warning", Summary: "Truncated input bypasses guard"}},
				{ID: "a/2", Model: "ollama/minimax-m3:cloud", Item: finding{Path: "internal/team/repair.go", Line: "51", Side: "new", Severity: "error", Summary: "Split repair drops provenance"}},
			},
			Limitations: []string{"Patch for internal/team/runtime_outputs.go exceeded evidence budget."},
		}
		decisions := map[string]findingDecision{
			"a/0": {ID: "a/0", Disposition: "inconclusive", Reason: "Caller context missing for base initialization.", Evidence: []string{"sha256-ev0"}},
			"a/1": {ID: "a/1", Disposition: "inconclusive", Reason: "Helper truncation path could not be read.", Evidence: []string{"sha256-ev1"}},
			"a/2": {ID: "a/2", Disposition: "inconclusive", Reason: "No matching changed line in frozen diff.", Evidence: []string{"sha256-ev2"}},
		}
		report, err := renderFindingReviewForRun(scope, discovery, decisions, "run-197")
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{
			"No actionable findings confirmed.",
			"Inconclusive candidates: 3",
			"hufu results report --team hufu-pr --all-branches --run run-197",
			"## Evidence limitations",
			"exceeded the review evidence budget",
			"## Missing or incomplete patches",
			"internal/team/runtime_outputs.go",
		} {
			if !strings.Contains(report, want) {
				t.Errorf("default report missing %q:\n%s", want, report)
			}
		}
		for _, forbidden := range []string{
			"<details>", "Nil base dereference", "Truncated input bypasses guard", "Split repair drops provenance",
			"minimax-m3:cloud", "Caller context missing", "sha256-ev0",
		} {
			if strings.Contains(report, forbidden) {
				t.Errorf("default report must not contain %q:\n%s", forbidden, report)
			}
		}

		detail, err := renderFindingReviewDetail(scope, discovery, decisions)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{
			"### Inconclusive candidates (3)",
			"Nil base dereference", "Truncated input bypasses guard", "Split repair drops provenance",
			"ollama/minimax-m3:cloud", "Caller context missing for base initialization.",
			"Helper truncation path could not be read.", "No matching changed line in frozen diff.",
			"sha256-ev0", "sha256-ev1", "sha256-ev2",
			"### Evidence limitations", "### Missing or incomplete patches",
		} {
			if !strings.Contains(detail, want) {
				t.Errorf("detail report missing %q:\n%s", want, detail)
			}
		}
		if strings.Contains(detail, "<details>") {
			t.Errorf("detail report must not contain <details>:\n%s", detail)
		}
	})

	for _, lang := range []string{"en", "zh-TW"} {
		t.Run("mixed four dispositions/"+lang, func(t *testing.T) {
			t.Parallel()
			scope := prScope{
				Requested:        target{Action: operationReview, Repository: "kjelly/hufu", Number: 217},
				URL:              "https://github.com/kjelly/hufu/pull/217",
				HeadSHA:          strings.Repeat("a", 40),
				BaseSHA:          strings.Repeat("b", 40),
				ResponseLanguage: lang,
			}
			discovery := discoveryResults{
				Candidates: []reviewCandidate{
					{ID: "c1", Model: "ollama/model-a", Item: finding{Path: "a.go", Line: "10", Side: "new", Severity: "error", Summary: "Raw actionable summary"}},
					{ID: "c2", Model: "ollama/model-b", Item: finding{Path: "b.go", Line: "20", Side: "new", Severity: "info", Summary: "Minor naming drift"}},
					{ID: "c3", Model: "ollama/model-a", Item: finding{Path: "c.go", Line: "30", Side: "new", Severity: "warning", Summary: "Unverified nil path"}},
					{ID: "c4", Model: "ollama/model-b", Item: finding{Path: "d.go", Line: "40", Side: "new", Severity: "error", Summary: "False positive race"}},
				},
			}
			if lang != "en" {
				discovery.Labels = zhLabels
			}
			decisions := map[string]findingDecision{
				"c1": {ID: "c1", Disposition: "actionable", Title: "Confirmed crash", Trigger: "bad input", Impact: "panic", Reason: "Verified in handler", Evidence: []string{"sha256-c1"}},
				"c2": {ID: "c2", Disposition: "low_priority", Trigger: "reading log", Impact: "minor confusion", Reason: "Confirmed minor note", Evidence: []string{"sha256-c2"}},
				"c3": {ID: "c3", Disposition: "inconclusive", Reason: "Caller missing", Evidence: []string{"sha256-c3"}},
				"c4": {ID: "c4", Disposition: "refuted", Reason: "Mutex held by caller", Evidence: []string{"sha256-c4"}},
			}
			report, err := renderFindingReviewForRun(scope, discovery, decisions, "run-217")
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"Confirmed crash", "Minor naming drift", "hufu results report --team hufu-pr --all-branches --run run-217"} {
				if !strings.Contains(report, want) {
					t.Errorf("default report missing %q:\n%s", want, report)
				}
			}
			if lang == "en" {
				if !strings.Contains(report, "Inconclusive candidates: 1 · Refuted candidates: 1") {
					t.Errorf("default report missing English unconfirmed summary:\n%s", report)
				}
			} else {
				if !strings.Contains(report, "證據不足的候選問題: 1 · 已排除的候選問題: 1") {
					t.Errorf("default report missing localized unconfirmed summary:\n%s", report)
				}
			}
			for _, forbidden := range []string{"<details>", "Unverified nil path", "False positive race", "Caller missing", "Mutex held by caller", "sha256-c3", "sha256-c4"} {
				if strings.Contains(report, forbidden) {
					t.Errorf("default report leaked %q:\n%s", forbidden, report)
				}
			}

			detail, err := renderFindingReviewDetail(scope, discovery, decisions)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{
				"Confirmed crash", "Minor naming drift", "Unverified nil path", "False positive race",
				"ollama/model-a", "ollama/model-b",
				"Verified in handler", "Confirmed minor note", "Caller missing", "Mutex held by caller",
				"sha256-c1", "sha256-c2", "sha256-c3", "sha256-c4",
			} {
				if !strings.Contains(detail, want) {
					t.Errorf("detail report missing %q:\n%s", want, detail)
				}
			}
		})
	}

	for _, lang := range []string{"en", "zh-TW"} {
		t.Run("same claim from two models keeps each decision in detail/"+lang, func(t *testing.T) {
			t.Parallel()
			scope := prScope{
				Requested:        target{Action: operationReview, Repository: "kjelly/hufu", Number: 219},
				URL:              "https://github.com/kjelly/hufu/pull/219",
				HeadSHA:          strings.Repeat("a", 40),
				BaseSHA:          strings.Repeat("b", 40),
				ResponseLanguage: lang,
			}
			discovery := discoveryResults{Candidates: []reviewCandidate{
				{ID: "c1", Model: "ollama/model-a", Item: finding{Path: "a.go", Line: "10", Side: "new", Severity: "error", Summary: "Crash summary"}},
				{ID: "c2", Model: "ollama/model-b", Item: finding{Path: "a.go", Line: "10", Side: "new", Severity: "error", Summary: "Crash summary"}},
			}}
			if lang != "en" {
				discovery.Labels = zhLabels
			}
			decisions := map[string]findingDecision{
				"c1": {ID: "c1", Disposition: "actionable", Title: "Confirmed crash", Trigger: "bad input", Impact: "panic", Reason: "Verified in the handler", Evidence: []string{"sha256-c1"}},
				"c2": {ID: "c2", Disposition: "actionable", Title: "Confirmed crash", Trigger: "bad input", Impact: "panic", Reason: "Reproduced by the caller test", Evidence: []string{"sha256-c2"}},
			}
			report, err := renderFindingReviewForRun(scope, discovery, decisions, "run-219")
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"ollama/model-a", "ollama/model-b", "sha256-c1", "sha256-c2"} {
				if !strings.Contains(report, want) {
					t.Errorf("default report missing %q from the shared claim:\n%s", want, report)
				}
			}
			if got := strings.Count(report, "**Confirmed crash**"); got != 1 {
				t.Errorf("default report lists the shared claim %d times, want 1:\n%s", got, report)
			}

			detail, err := renderFindingReviewDetail(scope, discovery, decisions)
			if err != nil {
				t.Fatal(err)
			}
			var rows []string
			lines := strings.Split(detail, "\n")
			for i, line := range lines {
				if strings.HasPrefix(line, "- **Confirmed crash**") {
					rows = append(rows, line+"\n"+lines[i+1])
				}
			}
			want := [][]string{
				{"ollama/model-a", "Verified in the handler", "sha256-c1"},
				{"ollama/model-b", "Reproduced by the caller test", "sha256-c2"},
			}
			if len(rows) != len(want) {
				t.Fatalf("detail report lists the shared claim %d times, want %d:\n%s", len(rows), len(want), detail)
			}
			for i, own := range want {
				for _, part := range own {
					if !strings.Contains(rows[i], part) {
						t.Errorf("detail row %d missing %q:\n%s", i+1, part, rows[i])
					}
				}
				for _, part := range want[1-i] {
					if strings.Contains(rows[i], part) {
						t.Errorf("detail row %d mixes in %q from the other decision:\n%s", i+1, part, rows[i])
					}
				}
			}
		})
	}

	t.Run("zero candidates", func(t *testing.T) {
		t.Parallel()
		scope := prScope{
			Requested: target{Action: operationReview, Repository: "kjelly/hufu", Number: 218},
			URL:       "https://github.com/kjelly/hufu/pull/218",
			HeadSHA:   strings.Repeat("a", 40),
			BaseSHA:   strings.Repeat("b", 40),
		}
		discovery := discoveryResults{Limitations: []string{"No diff gaps observed."}}
		report, err := renderFindingReviewForRun(scope, discovery, map[string]findingDecision{}, "run-218")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(report, "No actionable findings confirmed.") || strings.Contains(report, "Inconclusive") || strings.Contains(report, "Refuted") {
			t.Fatalf("unexpected zero-candidate default report:\n%s", report)
		}
		detail, err := renderFindingReviewDetail(scope, discovery, map[string]findingDecision{})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(detail, "No actionable findings confirmed.") || !strings.Contains(detail, "Candidates verified: 0") || !strings.Contains(detail, "No diff gaps observed.") {
			t.Fatalf("unexpected zero-candidate detail report:\n%s", detail)
		}
	})
}
