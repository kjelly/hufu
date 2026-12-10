package main

import (
	"slices"
	"strings"
	"testing"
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
	if !strings.Contains(got, "````text\n"+raw+"\n````\n") {
		t.Errorf("model report is not a literal fenced block:\n%s", got)
	}
	if strings.Contains(got, "\n    ") {
		t.Errorf("report is indented:\n%s", got)
	}
}

func TestLiteralSpanPreservesSpaces(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ in, want string }{
		{"dir/a  b.go", "`dir/a  b.go`"},
		{"a\nb", "`a b`"},
		{"`x`", "`` `x` ``"},
		{"  ", "(none)"},
	} {
		if got := literalSpan(test.in); got != test.want {
			t.Errorf("literalSpan(%q) = %q, want %q", test.in, got, test.want)
		}
	}
}
