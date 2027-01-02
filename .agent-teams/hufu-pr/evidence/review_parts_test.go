package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/kjelly/hufu/internal/tools"
)

func TestReviewEvidencePartsKeepCoordinatesAndCoverage(t *testing.T) {
	pr := target{Action: operationReview, Repository: "example/project", Number: 53}
	metadata := pullRequest{
		URL: "https://github.com/example/project/pull/53", BaseSHA: strings.Repeat("a", 40),
		HeadSHA: strings.Repeat("b", 40), ChangedFiles: 2,
	}
	scope := newScope(pr, metadata)
	const longLine = 12000
	patch := "@@ -101,2 +201,5 @@\n unchanged\n-one\n" +
		"+" + strings.Repeat("a", longLine) + "\n" +
		"+" + strings.Repeat("b", longLine) + "\n" +
		"+" + strings.Repeat("c", longLine) + "\n" +
		"+" + strings.Repeat("d", longLine) + "\n\\ No newline at end of file\n" +
		"@@ -111,0 +216 @@\n+next hunk"
	pages := [][]changedFile{{
		{Path: "new.go", PreviousPath: "old.go", Status: "renamed", Additions: 5, Deletions: 1, Patch: patch},
		{Path: "large.txt", Status: "added", Additions: 2, Patch: "@@ -0,0 +1,2 @@\n+" + strings.Repeat("e", maxReviewPartBytes) + "\n+kept line"},
	}}
	header, files, changes, err := prepareReviewEvidence(&scope, metadata, pages)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	models := []string{"ollama/primary", "ollama/secondary"}
	got, err := writeReviewEvidence(dir, scope, string(header), files, changes, models)
	if err != nil {
		t.Fatal(err)
	}
	if unavailable := got.Outputs["scope"].(prScope).UnavailableFiles; !reflect.DeepEqual(unavailable, []string{"large.txt"}) {
		t.Fatalf("unavailable files = %v", unavailable)
	}
	var combined strings.Builder
	parts := got.Artifacts[:len(got.Artifacts)-2]
	if len(parts) < 2 {
		t.Fatal("large diff was not split")
	}
	for _, ref := range parts {
		data, err := os.ReadFile(filepath.Join(dir, ref.Path))
		if err != nil || len(data) != ref.Bytes || ref.Bytes > maxReviewPartBytes || !utf8.Valid(data) ||
			!strings.HasPrefix(string(data), evidenceIdentity(scope)) {
			t.Fatalf("invalid review evidence part %s (%d bytes): %v", ref.Path, len(data), err)
		}
		combined.Write(data)
	}
	for _, want := range []string{
		"@@ -101,2 +201,3 @@\n[old 101 new 201]  unchanged\n[old 102] -one\n[new 202] +a",
		"@@ -102,0 +204,2 @@\n[new 204] +c", "+" + strings.Repeat("d", longLine) + "\n\\ No newline at end of file\n",
		"@@ -111,0 +216 @@\n[new 216] +next hunk", "Previous path \"old.go\"",
		"@@ -0,0 +1,2 @@\n+[diff line omitted: exceeds evidence part budget]\n[new 2] +kept line",
	} {
		if !strings.Contains(combined.String(), want) {
			t.Errorf("review evidence missing %.120q", want)
		}
	}
	for _, marker := range []string{"a", "b", "c", "d"} {
		if strings.Count(combined.String(), "+"+strings.Repeat(marker, longLine)+"\n") != 1 {
			t.Errorf("diff line %s was lost or duplicated", marker)
		}
	}
	manifest, err := os.ReadFile(filepath.Join(dir, got.Artifacts[len(parts)].Path))
	if err != nil {
		t.Fatal(err)
	}
	var workset struct {
		Items []struct {
			Key           string                       `json:"key"`
			Bindings      map[string]string            `json:"bindings"`
			Inputs        []artifact                   `json:"inputs"`
			RequiredReads []tools.ArtifactReadCoverage `json:"required_reads"`
		} `json:"items"`
	}
	if err := json.Unmarshal(manifest, &workset); err != nil || len(workset.Items) != len(parts)*len(models) {
		t.Fatalf("workset has %d items: %v", len(workset.Items), err)
	}
	for index, item := range workset.Items {
		part, model := index/len(models), index%len(models)
		ref := parts[part]
		want := tools.ArtifactReadCoverage{
			ArtifactID: ref.ID, SHA256: ref.SHA256, ByteSize: int64(ref.Bytes),
			Ranges: []tools.ArtifactByteRange{{Start: 0, End: int64(ref.Bytes)}},
		}
		if item.Key != fmt.Sprintf("example/project#53/part-%d/model-%d", part+1, model+1) ||
			item.Bindings["review_model"] != models[model] || item.Bindings["evidence_part"] != fmt.Sprintf("%d of %d", part+1, len(parts)) ||
			!reflect.DeepEqual(item.Inputs, []artifact{ref}) || !reflect.DeepEqual(item.RequiredReads, []tools.ArtifactReadCoverage{want}) {
			t.Errorf("incorrect workset binding for part %d, model %s: %+v", part+1, models[model], item)
		}
	}
}

func TestReviewLineLabelsUseOnlySpareBytes(t *testing.T) {
	const patch = "@@ -4 +7,3 @@\n-old\n+[REDACTED]\n+first\n+second\n"
	for _, tc := range []struct {
		spare int
		want  string
	}{
		{0, patch},
		{len("[old 4] "), "@@ -4 +7,3 @@\n[old 4] -old\n+[REDACTED]\n+first\n+second\n"},
		{100, "@@ -4 +7,3 @@\n[old 4] -old\n+[REDACTED]\n[new 8] +first\n[new 9] +second\n"},
	} {
		if got := numberReviewLines(patch, tc.spare); got != tc.want {
			t.Errorf("spare %d: %q", tc.spare, got)
		}
	}
}

func TestReviewLocatorsExcludeMaskedRows(t *testing.T) {
	const patch = "@@ -41,2 +71,3 @@\n-func prior() {}\n+func next() {\n+  [REDACTED:token]\n func hidden() { /* [REDACTED] */ }\n"
	const want = "@@ -41,2 +71,3 @@\n[old 41] -func prior() {}\n[new 71] +func next() {\n+  [REDACTED:token]\n func hidden() { /* [REDACTED] */ }\n"
	if got := numberReviewLines(patch, maxReviewPartBytes); got != want {
		t.Error("only the visible deletion and addition have a usable side and line")
	}
	index := crossFileIndex([]changedFile{
		{Path: "source.go", Patch: patch},
		{Path: "[REDACTED]/other.go", Patch: "@@ -0,0 +1 @@\n+func other() {}\n"},
	})
	if !strings.Contains(index, "func next(") || strings.Contains(index, "hidden") || strings.Contains(index, "other") {
		t.Error("cross-file hints must exclude masked rows and paths")
	}
}

func TestReviewHunkFitsLineUsingExactFragmentHeader(t *testing.T) {
	const budget = 256
	const original = "@@ -9 +9 @@ func update()"
	const first = "Fragment of " + original + "\n@@ -9,1 +8,0 @@\n"
	const replacement = "+updated code for a second step that needs separate review\n"
	const rest = "Fragment of " + original + "\n@@ -9,0 +9,1 @@\n" + replacement
	line := "-" + strings.Repeat("x", budget-len(first)-2) + "\n"
	got, omitted, err := reviewPatchParts(original+"\n"+line+replacement, budget)
	if err != nil || omitted || !reflect.DeepEqual(got, []string{first + line, rest}) {
		t.Fatalf("exact-size line and replacement hunk were not preserved: %+v, omitted=%t, err=%v", got, omitted, err)
	}
}

func TestReviewMetadataExcerptsAreIndependentQuotedRecords(t *testing.T) {
	requested := target{Action: operationReview, Repository: "example/project", Number: 53}
	metadata := pullRequest{URL: "https://github.com/example/project/pull/53", Body: strings.Repeat("\x01", 4095) + "尾" + strings.Repeat("\x01\\\n\"", 2900)}
	scope := newScope(requested, metadata)
	header, _, changes, err := prepareReviewEvidence(&scope, metadata, nil)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	got, err := writeReviewEvidence(dir, scope, string(header), nil, changes, nil)
	if err != nil || len(got.Artifacts) < 4 {
		t.Fatalf("escaped description was not sent in bounded parts: %+v (%v)", got.Artifacts, err)
	}
	var body strings.Builder
	index := 0
	for _, ref := range got.Artifacts[:len(got.Artifacts)-2] {
		data, err := os.ReadFile(filepath.Join(dir, ref.Path))
		if err != nil || len(data) > maxReviewPartBytes || !utf8.Valid(data) {
			t.Fatalf("invalid metadata part: %d bytes (%v)", len(data), err)
		}
		for _, line := range strings.Split(string(data), "\n") {
			if !strings.HasPrefix(line, "Description (") {
				continue
			}
			index++
			label := fmt.Sprintf("Description (excerpt %d): ", index)
			value, err := strconv.Unquote(strings.TrimPrefix(line, label))
			if err != nil || !utf8.ValidString(value) {
				t.Fatalf("excerpt %d lost its label, quoting, or UTF-8 boundary: %v", index, err)
			}
			body.WriteString(value)
		}
	}
	if index < 2 || body.String() != metadata.Body {
		t.Fatalf("reassembled description lost data (%d excerpts, %d bytes)", index, body.Len())
	}
}

func TestReviewPartsSizePatchesAfterDiscoveryAcrossFiles(t *testing.T) {
	const token = "z7QV3nX4"
	const lines = 3200
	const start = 301
	metadata := pullRequest{URL: "https://github.com/example/project/pull/53", ChangedFiles: 2}
	scope := newScope(target{Action: operationReview, Repository: "example/project", Number: 53}, metadata)
	header, files, changes, err := prepareReviewEvidence(&scope, metadata, [][]changedFile{{
		{Path: "references.txt", Status: "added", Additions: lines,
			Patch: fmt.Sprintf("@@ -0,0 +%d,%d @@\n", start, lines) + strings.Repeat("+"+token+"\n", lines)},
		{Path: "config.txt", Status: "added", Additions: 1,
			Patch: "@@ -0,0 +1 @@\n+password = \"" + token + "\"\n"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	got, err := writeReviewEvidence(dir, scope, string(header), files, changes, nil)
	if err != nil {
		t.Fatal(err)
	}
	next := start
	for _, ref := range got.Artifacts[:len(got.Artifacts)-2] {
		data, err := os.ReadFile(filepath.Join(dir, ref.Path))
		if err != nil || len(data) > maxReviewPartBytes || strings.Contains(string(data), token) {
			t.Fatalf("invalid or unmasked part %s (%d bytes): %v", ref.Path, len(data), err)
		}
		for _, line := range strings.Split(string(data), "\n") {
			if !strings.HasPrefix(line, "@@ ") {
				continue
			}
			hunk := hunkHeader.FindStringSubmatch(line)
			if len(hunk) != 5 {
				t.Fatalf("invalid hunk header %q", line)
			}
			coordinate, err := strconv.Atoi(hunk[3])
			if coordinate == 1 {
				continue // The credential declaration in config.txt.
			}
			if err != nil || coordinate != next || hunkCount(hunk[2]) != 0 {
				t.Fatalf("unexpected hunk coordinates %q, wanted new start %d", line, next)
			}
			next += hunkCount(hunk[4])
		}
	}
	if next != start+lines || len(got.Artifacts) < 3 {
		t.Fatalf("expected split masked patch with all %d lines, got %d lines", lines, next-start)
	}
}

func TestReviewInventoryWithoutPatchesSpansBoundedParts(t *testing.T) {
	// An inventory whose every patch is unavailable still splits into bounded
	// parts that each carry complete file entries and omission markers.
	const files = 96
	metadata := pullRequest{URL: "https://github.com/example/project/pull/53", ChangedFiles: files}
	scope := newScope(target{Action: operationReview, Repository: "example/project", Number: 53}, metadata)
	pages := make([][]changedFile, 1)
	for i := range files {
		pages[0] = append(pages[0], changedFile{
			Path: fmt.Sprintf("unavailable-%03d-%s.bin", i, strings.Repeat("long-subdirectory/", 52)), Status: "modified",
		})
	}
	header, review, changes, err := prepareReviewEvidence(&scope, metadata, pages)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	got, err := writeReviewEvidence(dir, scope, string(header), review, changes, nil)
	if err != nil {
		t.Fatal(err)
	}
	parts := got.Artifacts[:len(got.Artifacts)-2]
	if len(parts) < 2 || len(parts) > maxReviewParts {
		t.Fatalf("inventory of %d unavailable files used %d parts", files, len(parts))
	}
	var combined strings.Builder
	for _, ref := range parts {
		data, err := os.ReadFile(filepath.Join(dir, ref.Path))
		if err != nil || len(data) != ref.Bytes || ref.Bytes > maxReviewPartBytes || !utf8.Valid(data) ||
			!strings.HasPrefix(string(data), evidenceIdentity(scope)) {
			t.Fatalf("invalid review evidence part %s (%d bytes): %v", ref.Path, len(data), err)
		}
		if !strings.Contains(string(data), reviewDiffHeading) || !strings.Contains(string(data), "GitHub omitted or truncated") {
			t.Errorf("part %s lost its diff heading or gap notes", ref.Path)
		}
		combined.Write(data)
	}
	body := combined.String()
	if strings.Count(body, reviewDiffHeading) != len(parts) || strings.Count(body, missingPatch) != files {
		t.Fatalf("parts carry %d headings and %d omission markers for %d files in %d parts",
			strings.Count(body, reviewDiffHeading), strings.Count(body, missingPatch), files, len(parts))
	}
	gap := fmt.Sprintf("omitted or truncated %d file patches", files)
	if len(scope.UnavailableFiles) != files || !slices.ContainsFunc(scope.Gaps, func(note string) bool { return strings.Contains(note, gap) }) {
		t.Fatalf("scope lost its unavailable inventory or gap note: %d paths, gaps %v", len(scope.UnavailableFiles), scope.Gaps)
	}
	for i, path := range scope.UnavailableFiles {
		if path != pages[0][i].Path || strings.Count(body, fmt.Sprintf("File %q", path)) != 1 {
			t.Fatalf("inventory entry %d (%q) was lost, reordered or duplicated", i, path)
		}
	}
}
