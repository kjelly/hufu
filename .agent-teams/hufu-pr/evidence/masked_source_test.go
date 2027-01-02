package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The shapes come from provider_request.go and review_size_test.go at the
// revision where issue #183 was reproduced.
func TestMaskedSourceExcerptScope(t *testing.T) {
	const secret = "synthetic-private-value-4321"
	counting := "package test\n\n" +
		"func usage(s state, chunk chunk) error {\n" + // 3
		"\tif chunk.Usage.Output > 0 {\n" + // 4
		"\t\ts.tokens = chunk.Usage.Output\n" + // 5
		"\t}\n" + // 6
		"\tif s.finish == \"\" || s.tokens == 0 {\n" + // 7
		"\t\treturn fmt.Errorf(\"missing terminal usage\")\n" + // 8
		"\t}\n" + // 9
		"\treturn nil\n" + // 10
		"}\n" // 11
	call := "package test\n\nfunc build(o call) {\n" + // 3
		"\tcall := &Call{\n" + // 4
		"\t\tMaxOutputTokens: o.MaxOutputTokens,\n" + // 5
		"\t}\n" + // 6
		"\t_ = call\n" + // 7
		"}\n" + // 8
		"\nfunc admit(ctx context.Context) any {\n" + // 10
		"\treturn ctx.Value(key{}).(*observation)\n" + // 11
		"}\n" // 12
	tests := []struct {
		name       string
		source     string
		line       string
		wantFile   string // non-empty: the whole file is withheld
		wantGap    bool
		wantFirst  int
		wantLast   int
		wantMasked string
	}{
		{name: "counter assignment is masked but a clean line in the function is readable", source: counting, line: "10",
			wantFirst: 3, wantLast: 11, wantMasked: "5"},
		// Issue #327: a comparison assigns nothing and is delivered as written.
		{name: "counting comparison is readable and is an anchor", source: counting, line: "7",
			wantFirst: 3, wantLast: 11, wantMasked: "5"},
		{name: "masked counter assignment is not an anchor", source: counting, line: "5", wantGap: true,
			wantFirst: 3, wantLast: 11, wantMasked: "5"},
		{name: "token field assignment keeps original line numbers", source: call, line: "11",
			wantFirst: 10, wantLast: 12},
		{name: "token field assignment is masked but a clean line in the function is readable", source: call, line: "7",
			wantFirst: 3, wantLast: 8, wantMasked: "5"},
		{name: "masked field assignment is not an anchor", source: call, line: "5", wantGap: true,
			wantFirst: 3, wantLast: 8, wantMasked: "5"},
		{name: "file-wide request with masked lines records a gap", source: counting, line: "", wantGap: true,
			wantFirst: 1, wantLast: 11, wantMasked: "5"},
		{name: "repeated sensitive value elsewhere in the file is masked everywhere",
			source: "package test\n\nfunc a() string {\n\tpassword = \"" + secret + "\"\n\treturn \"ok\"\n}\n\nfunc b() string {\n\treturn \"" + secret + "\"\n}\n\nfunc c() int {\n\treturn 1\n}\n",
			line:   "13", wantFirst: 12, wantLast: 14},
		{name: "repeated sensitive value in the anchor function is masked and listed",
			source: "package test\n\nfunc a() string {\n\tpassword = \"" + secret + "\"\n\treturn \"" + secret + "\"\n}\n",
			line:   "3", wantFirst: 3, wantLast: 6, wantMasked: "4,5"},
		{name: "anchor on a repeated sensitive value is refused",
			source: "package test\n\nfunc a() string {\n\tpassword = \"" + secret + "\"\n\treturn \"" + secret + "\"\n}\n",
			line:   "5", wantGap: true, wantFirst: 3, wantLast: 6, wantMasked: "4,5"},
		{name: "credential spanning lines withholds the file",
			source: "package test\nvar key = `-----BEGIN PRIVATE KEY-----\n" + secret + "\n-----END PRIVATE KEY-----`\nfunc f() {}\n",
			line:   "5", wantFile: "Source file withheld because it contains a recognizable credential."},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			const path = "source.go"
			key := contextFileKey{path: path, sha: fixtureHead}
			file := parseContextFile(fixtureFileResponse(path, tc.source), key)
			if tc.wantFile != "" {
				if file.gap != tc.wantFile || file.text != "" {
					t.Fatalf("file = gap %q text %q, want gap %q", file.gap, file.text, tc.wantFile)
				}
				return
			}
			if file.gap != "" || strings.Contains(file.text, secret) {
				t.Fatalf("unsafe or unusable source: gap=%q", file.gap)
			}
			reader := contextReader{scope: prScope{HeadSHA: fixtureHead}, files: map[contextFileKey]contextFile{key: file}}
			e := reader.excerpt(t.Context(), codeLocation{Path: path, Side: "new", Line: json.Number(tc.line)})
			if strings.Contains(e.Text, secret) {
				t.Fatalf("excerpt leaked a sensitive value: %q", e.Text)
			}
			if (e.Gap != "") != tc.wantGap || e.First != tc.wantFirst || e.Last != tc.wantLast || e.MaskedLines != tc.wantMasked {
				t.Fatalf("excerpt = %+v, want gap=%t lines %d-%d masked %q", e, tc.wantGap, tc.wantFirst, tc.wantLast, tc.wantMasked)
			}
			for _, field := range strings.FieldsFunc(e.MaskedLines, func(r rune) bool { return r == ',' }) {
				n, err := strconv.Atoi(field)
				if err != nil {
					t.Fatal(err)
				}
				if got := strings.Split(e.Text, "\n")[n-e.First]; got != "// [REDACTED]" {
					t.Fatalf("line %d = %q, want the redaction marker", n, got)
				}
			}
		})
	}
}

// Issue #276: the first rewrite of a Go short variable declaration happens
// when the reviewer evidence is prepared, before any model reads it. The
// declaration is named like a credential key, so masking replaces its `=` and
// the reviewer never sees the original statement. A real key and value next to
// it stay masked, and the patch keeps its line ranges.
func TestReviewEvidenceMasksGoShortDeclarationBeforeTheReviewerReadsIt(t *testing.T) {
	const (
		secret      = "synthetic-private-value-4321"
		declaration = "token := strings.ReplaceAll(strings.ReplaceAll(part, \"~\", \"~0\"), \"/\", \"~1\")"
		delivered   = "token :[REDACTED] strings.ReplaceAll(strings.ReplaceAll(part, \"~\", \"~0\"), \"/\", \"~1\")"
	)
	tests := []struct {
		name        string
		lines       []string
		wantLines   []string
		wantPatches int
	}{
		{name: "declaration alone", lines: []string{"func escapePointer(part string) string {", "\t" + declaration, "\treturn token", "}"},
			wantLines: []string{"+func escapePointer(part string) string {", "+\t" + delivered, "+\treturn token", "+}"}, wantPatches: 1},
		{name: "declaration beside a real key and value",
			lines:     []string{"func escapePointer(part string) string {", "\t" + declaration, "\tapi_token = \"" + secret + "\"", "\treturn token", "}"},
			wantLines: []string{"+func escapePointer(part string) string {", "+\t" + delivered, "+\tapi_token = \"[REDACTED]\"", "+\treturn token", "+}"}, wantPatches: 1},
		{name: "neighbouring code without a credential name is delivered as written",
			lines:     []string{"func escapePointer(part string) string {", "\tescaped := strings.ReplaceAll(part, \"~\", \"~0\")", "\treturn escaped", "}"},
			wantLines: []string{"+func escapePointer(part string) string {", "+\tescaped := strings.ReplaceAll(part, \"~\", \"~0\")", "+\treturn escaped", "+}"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			patch := fmt.Sprintf("@@ -0,0 +1,%d @@\n+%s", len(tc.lines), strings.Join(tc.lines, "\n+"))
			scope := prScope{Requested: target{Action: operationReview}, ChangedFiles: 1, ResponseLanguage: "en"}
			_, files, _, err := prepareReviewEvidence(&scope, pullRequest{}, [][]changedFile{{
				{Path: "internal/team/accepted_result_repair.go", Status: "added", Additions: len(tc.lines), Patch: patch},
			}})
			if err != nil {
				t.Fatal(err)
			}
			if len(files) != 1 || len(scope.UnavailableFiles) != 0 {
				t.Fatalf("patch was withheld: %d files, unavailable %v", len(files), scope.UnavailableFiles)
			}
			if strings.Contains(files[0].patch, secret) {
				t.Fatalf("delivered patch keeps the synthetic credential: %q", files[0].patch)
			}
			got := strings.Split(strings.TrimSuffix(files[0].patch, "\n"), "\n")
			if len(got) != len(tc.wantLines)+1 || !slices.Equal(got[1:], tc.wantLines) {
				t.Fatalf("delivered patch = %q, want lines %q", got, tc.wantLines)
			}
			if tc.wantPatches == 0 {
				if len(scope.GapFacts) != 0 {
					t.Fatalf("unmasked patch recorded gaps %+v", scope.GapFacts)
				}
				return
			}
			if len(scope.GapFacts) != 1 || scope.GapFacts[0].Kind != gapPatchRedaction || !slices.Equal(scope.GapFacts[0].Counts, []int{tc.wantPatches, 0}) {
				t.Fatalf("gap facts = %+v, want one %s for %d patches with intact line ranges", scope.GapFacts, gapPatchRedaction, tc.wantPatches)
			}
		})
	}
}

func TestMaskedLookupStopsBeforeReadingSource(t *testing.T) {
	const path = "source.txt"
	key := contextFileKey{path: path, sha: fixtureHead}
	reader := contextReader{scope: prScope{HeadSHA: fixtureHead}, files: map[contextFileKey]contextFile{key: {text: "first\nunique target\n[REDACTED]\n"}}}
	for _, tc := range []struct {
		match string
		gap   bool
	}{{"unique target", false}, {"missing", true}, {"[REDACTED]", true}} {
		e := reader.excerpt(t.Context(), codeLocation{Path: path, Side: "new", Match: tc.match})
		if (e.Gap != "") != tc.gap || !tc.gap && !strings.Contains(e.Text, tc.match) {
			t.Errorf("match %q: gap %q", tc.match, e.Gap)
		}
	}
	for _, loc := range []codeLocation{
		{Path: path, Side: "old", Match: "part [REDACTED:token]"},
		{Path: "[REDACTED]/file", Side: "new", Line: "1"},
	} {
		prior := sourceExcerpt{Location: loc, SHA: fixtureHead, First: 1, Last: 1, Text: "prior"}
		reader.inherited = []sourceExcerpt{prior}
		reader.comparisonChecked, reader.comparisonBaseSHA = true, fixtureHead
		if _, ok := reader.reuseShownExcerpt(t.Context(), loc, reader.inherited); ok {
			t.Error("masked locator reused shown evidence")
		}
		if e, done := reader.resolveExcerpt(t.Context(), loc); !done || e.Gap == "" || e.Text != "" {
			t.Error("masked locator reached source resolution")
		}
	}
}
