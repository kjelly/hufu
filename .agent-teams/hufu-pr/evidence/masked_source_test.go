package main

import (
	"encoding/json"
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
		{name: "counting comparison is masked but a clean line in the function is readable", source: counting, line: "10",
			wantFirst: 3, wantLast: 11, wantMasked: "5,7"},
		{name: "masked comparison line itself is not an anchor", source: counting, line: "7", wantGap: true,
			wantFirst: 3, wantLast: 11, wantMasked: "5,7"},
		{name: "token field assignment keeps original line numbers", source: call, line: "11",
			wantFirst: 10, wantLast: 12},
		{name: "token field assignment is masked but a clean line in the function is readable", source: call, line: "7",
			wantFirst: 3, wantLast: 8, wantMasked: "5"},
		{name: "masked field assignment is not an anchor", source: call, line: "5", wantGap: true,
			wantFirst: 3, wantLast: 8, wantMasked: "5"},
		{name: "file-wide request with masked lines records a gap", source: counting, line: "", wantGap: true,
			wantFirst: 1, wantLast: 11, wantMasked: "5,7"},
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
