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
			if !strings.Contains(got, "high-sev") {
				t.Errorf("report missing the severity:\n%s", got)
			}
			for _, bad := range []string{"@octocat", "@team", "@someone"} {
				if strings.Contains(got, bad) {
					t.Errorf("report leaves mention %q active:\n%s", bad, got)
				}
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
			decisions := map[string]findingDecision{"1": {ID: "1", Disposition: "inconclusive", Reason: tt.text}}
			got, err := renderFindingReview(scope, discovery, decisions)
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range []string{"\n  " + tt.want + " (", "\n- " + tt.want + "\n"} {
				if !strings.Contains(got, line) {
					t.Errorf("report missing %q:\n%s", line, got)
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

func TestReviewReasonUsesCharactersAndCollapsesUnconfirmedClaims(t *testing.T) {
	scope := prScope{Requested: target{Action: operationReview}}
	discovery := discoveryResults{Candidates: []reviewCandidate{{ID: "1", Item: finding{Summary: "candidate"}}}}
	reason := strings.Repeat("證", 1900) + "結論"
	decisions := map[string]findingDecision{"1": {Disposition: "inconclusive", Reason: reason}}
	report, err := renderFindingReview(scope, discovery, decisions)
	if err != nil || !strings.Contains(report, reason) || !strings.Contains(report, "<details>") || !strings.Contains(report, "</details>") {
		t.Fatalf("missing details: %v", err)
	}
	if reviewReason(strings.Repeat("證", 2001), 2000) != strings.Repeat("證", 1999)+"…" {
		t.Fatal("incorrect character budget")
	}
}
