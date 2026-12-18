package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestEvidenceGapNotesNameGapLabelKeys covers issue #199: a reviewer in another
// language must be told the exact gap_labels keys instead of deriving them.
func TestEvidenceGapNotesNameGapLabelKeys(t *testing.T) {
	const keyPrefix = "gap_labels keys"
	tests := []struct {
		name     string
		language string
		gaps     []evidenceGap
		want     string
		wantNone bool
	}{
		{name: "english lists no keys", language: "en", gaps: []evidenceGap{{Kind: "patch_redaction"}}},
		{name: "english with no gaps adds nothing", language: "en"},
		{name: "empty language is english", language: "", gaps: []evidenceGap{{Kind: "patch_redaction"}}},
		{name: "no gaps omits labels", language: "zh-TW", wantNone: true},
		{name: "single gap", language: "zh-TW", gaps: []evidenceGap{{Kind: "patch_redaction", Counts: []int{2, 1}}}, want: "patch_redaction"},
		{
			name: "repeated kind is listed once", language: "zh-TW",
			gaps: []evidenceGap{{Kind: "patch_budget"}, {Kind: "github_patch_gaps"}, {Kind: "patch_budget"}},
			want: "patch_budget, github_patch_gaps",
		},
		{
			name: "local and global gaps keep only global kinds", language: "ja",
			gaps: []evidenceGap{{Kind: "no_checks"}, {Kind: "thread_coverage"}}, want: "no_checks, thread_coverage",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scope := prScope{ResponseLanguage: tt.language}
			for _, gap := range tt.gaps {
				addEvidenceGap(&scope, gap.Kind, "English description of "+gap.Kind, gap.Counts...)
			}
			notes := evidenceGapNotes(scope)
			var keyLines []string
			for _, line := range strings.Split(notes, "\n") {
				if strings.HasPrefix(line, keyPrefix) {
					keyLines = append(keyLines, line)
				}
			}
			switch {
			case tt.want != "":
				wantLine := keyPrefix + " (one entry per key, no other keys): " + tt.want
				if len(keyLines) != 1 || keyLines[0] != wantLine {
					t.Fatalf("key lines = %q, want %q\n%s", keyLines, wantLine, notes)
				}
			case tt.wantNone:
				if len(keyLines) != 1 || !strings.Contains(keyLines[0], "none. Omit gap_labels.") {
					t.Fatalf("key lines = %q, want a none line\n%s", keyLines, notes)
				}
			case len(keyLines) != 0:
				t.Fatalf("english notes carry a gap_labels line: %q", keyLines)
			}
			if strings.Contains(notes, "missing_context") {
				t.Fatalf("notes mention a limitation kind: %s", notes)
			}
		})
	}
}

// TestSplitReviewPartsEachListTheSameGapLabelKeys checks that every part and
// model pass carries the keys derived from the whole scope, including the gap
// recorded only after the parts were cut.
func TestSplitReviewPartsEachListTheSameGapLabelKeys(t *testing.T) {
	pr := target{Action: operationReview, Repository: "example/project", Number: 53}
	metadata := pullRequest{
		URL: "https://github.com/example/project/pull/53", BaseSHA: strings.Repeat("a", 40),
		HeadSHA: strings.Repeat("b", 40), ChangedFiles: 2,
	}
	scope := newScope(pr, metadata)
	scope.ResponseLanguage = "zh-TW"
	pages := [][]changedFile{{
		{Path: "a.go", Status: "added", Additions: 6, Patch: "@@ -0,0 +1,6 @@\n" + strings.Repeat("+"+strings.Repeat("x", 12000)+"\n", 6)},
		{Path: "large.txt", Status: "added", Additions: 2, Patch: "@@ -0,0 +1,2 @@\n+" + strings.Repeat("e", maxReviewPartBytes) + "\n+kept line"},
	}}
	header, files, changes, err := prepareReviewEvidence(&scope, metadata, pages)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	got, err := writeReviewEvidence(dir, scope, string(header), files, changes, []string{"ollama/primary", "ollama/secondary"})
	if err != nil {
		t.Fatal(err)
	}
	parts := got.Artifacts[:len(got.Artifacts)-2]
	if len(parts) < 2 {
		t.Fatal("review evidence was not split")
	}
	const want = "gap_labels keys (one entry per key, no other keys): oversized_diff_line\n"
	for _, ref := range parts {
		data, err := os.ReadFile(filepath.Join(dir, ref.Path))
		if err != nil || len(data) > maxReviewPartBytes || !strings.HasSuffix(string(data), want) {
			t.Fatalf("part %s (%d bytes) does not end with %q: %v", ref.Path, len(data), want, err)
		}
	}
}
