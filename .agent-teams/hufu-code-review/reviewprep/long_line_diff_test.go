package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

// longJSONLine returns a single-line JSON document without a trailing newline.
// The multi-byte rune forces cuts to respect UTF-8 boundaries.
func longJSONLine(seed string, runes int) string {
	return `{"schema":"` + strings.Repeat(seed, runes) + `"}`
}

func TestPrepareBoundsOversizedSingleLineDiff(t *testing.T) {
	const path = "testdata/policy_schema.json"
	long := longJSONLine("政a", 17_000) // about 66 KB, far above 16,000 tokens
	other := longJSONLine("b終", 16_000)
	tests := []struct {
		name         string
		before, head string // empty means the file does not exist
		wantMinus    string
		wantPlus     string
	}{
		{"addition", "", long, "", long},
		{"deletion", long, "", long, ""},
		{"modification", long, other, long, other},
		{"addition with trailing newline", "", long + "\n", "", long},
		{"modification with trailing newline", long + "\n", other + "\n", long, other},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := newFixtureRepo(t)
			if tt.before != "" {
				writeAndCommit(t, repo, path, tt.before, "add schema", "2025-01-02T00:00:00Z")
			}
			if tt.head == "" {
				gitRun(t, repo, "rm", "-q", path)
				commit(t, repo, "delete schema", "2025-01-03T00:00:00Z")
			} else {
				writeAndCommit(t, repo, path, tt.head, "change schema", "2025-01-03T00:00:00Z")
			}
			config := sourceBudgetFixtureConfig(repo, "out")
			config.MaxReviewInputTokens = defaultMaxReviewInputTokens
			config.MaxSourceSnapshotBytes = defaultMaxSourceSnapshotBytes
			config.MaxDiffBytes = 1 << 20
			if _, err := Prepare(t.Context(), config); err != nil {
				t.Fatalf("prepare oversized single-line change: %v", err)
			}
			manifest := readManifest(t, filepath.Join(repo, "out", "workset-manifest.json"))
			if len(manifest.Items) < 2 {
				t.Fatalf("want several bounded items, got %d", len(manifest.Items))
			}
			var diffs [][]byte
			rebuilt := make(map[string][]byte)
			covered := int64(0)
			for _, entry := range manifest.Items {
				assertReviewInputBudget(t, repo, entry, config)
				collectBudgetedPrimary(t, repo, entry, rebuilt)
				covered += primarySpanBytes(t, repo, entry)
				data := mustReadFile(t, filepath.Join(repo, "out", entry.DiffPath))
				diffs = append(diffs, data)
			}
			minus, plus := reconstructFragmentedLines(t, diffs)
			if minus != tt.wantMinus || plus != tt.wantPlus {
				t.Fatalf("reconstructed change differs: minus=%d/%d plus=%d/%d bytes", len(minus), len(tt.wantMinus), len(plus), len(tt.wantPlus))
			}
			if tt.head != "" && !bytes.Equal(rebuilt[path], []byte(tt.head)) {
				t.Fatal("primary source coverage is not exact")
			}
			// Deleted-line fragments keep the parent interval, so a modification
			// may carry it a second time; additions never overlap.
			if covered < int64(len(tt.head)) || (tt.before == "" && covered != int64(len(tt.head))) || covered > 2*int64(len(tt.head)) {
				t.Fatalf("primary source spans cover %d bytes across items, want %d", covered, len(tt.head))
			}
		})
	}
}

// primarySpanBytes totals the primary source bytes an item makes available.
func primarySpanBytes(t *testing.T, root string, entry item) int64 {
	t.Helper()
	total := int64(0)
	for _, artifact := range entry.Inputs {
		if artifact.Kind != "review_evidence_inventory" {
			continue
		}
		var inventory evidenceInventory
		if err := json.Unmarshal(mustReadFile(t, filepath.Join(root, artifact.Path)), &inventory); err != nil {
			t.Fatal(err)
		}
		for _, source := range inventory.Sources {
			if source.Role != "primary" {
				continue
			}
			for _, span := range source.AvailableSpans {
				total += span.End - span.Start
			}
		}
	}
	return total
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// reconstructFragmentedLines joins the hunk bodies carried by every item in
// order, verifying that marked fragments tile their hunk body without gaps or
// overlap, then returns the removed and added line text.
func reconstructFragmentedLines(t *testing.T, diffs [][]byte) (minus, plus string) {
	t.Helper()
	var stream, previous []byte
	covered := 0
	for _, diff := range diffs {
		if bytes.Equal(diff, previous) {
			continue // source-only partitions repeat their diff
		}
		previous = diff
		if !utf8.Valid(diff) {
			t.Fatal("diff item is not valid UTF-8")
		}
		_, afterHeader, ok := bytes.Cut(diff, []byte("\n@@ "))
		if !ok {
			t.Fatal("diff has no hunk header")
		}
		_, body, _ := bytes.Cut(afterHeader, []byte("\n"))
		if bytes.HasPrefix(body, []byte("# review_diff_fragment ")) {
			markerLine, rest, _ := bytes.Cut(body, []byte("\n"))
			from, to, found := 0, 0, false
			for _, field := range strings.Fields(string(markerLine)) {
				if value, ok := strings.CutPrefix(field, "hunk_body_bytes=["); ok {
					low, high, _ := strings.Cut(strings.TrimSuffix(value, ")"), ",")
					from, _ = strconv.Atoi(low)
					to, _ = strconv.Atoi(high)
					found = true
				}
			}
			if !found || to-from != len(rest) || (from != 0 && from != covered) {
				t.Fatalf("fragment marker %q does not tile %d body bytes after %d", markerLine, len(rest), covered)
			}
			covered = to
			body = rest
		} else {
			covered = -1
		}
		stream = append(stream, body...)
	}
	for line := range strings.SplitAfterSeq(string(stream), "\n") {
		switch {
		case strings.HasPrefix(line, "-"):
			minus += strings.TrimSuffix(line[1:], "\n")
		case strings.HasPrefix(line, "+"):
			plus += strings.TrimSuffix(line[1:], "\n")
		}
	}
	return minus, plus
}

func TestOversizedReviewInputErrorNamesComponent(t *testing.T) {
	config := Config{MaxSourceSnapshotBytes: defaultMaxSourceSnapshotBytes, MaxReviewInputTokens: 16_000}
	tests := []struct {
		name        string
		diff        int
		report      int
		wantSummary string
	}{
		{"diff", 12_000, 100, "diff fragment cannot be split"},
		{"reference report", 100, 16_000, "reference report alone"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			current := &batch{paths: []string{"a.json"}}
			current.diff.Write(bytes.Repeat([]byte("x"), tt.diff))
			err := oversizedReviewInputError(current, nil, []byte(`{"sources":[]}`), tt.report, 20_000, config)
			typed := findReviewBudgetError(err)
			if typed == nil || !strings.Contains(typed.diagnosis.Summary, tt.wantSummary) {
				t.Fatalf("diagnosis = %+v", typed)
			}
			facts := make(map[string]string)
			for _, fact := range typed.diagnosis.Evidence {
				facts[fact.Name] = fact.Value
			}
			if facts["diff_bytes"] != strconv.Itoa(tt.diff) || facts["reference_report_bytes"] != strconv.Itoa(tt.report) {
				t.Fatalf("component sizes missing: %v", facts)
			}
		})
	}
}

func TestDiffMidLineCutKeepsRunesAndCoordinates(t *testing.T) {
	header := "diff --git a/a.json b/a.json\n--- a/a.json\n+++ b/a.json\n@@ -3,2 +3,2 @@\n"
	body := " context\n-" + strings.Repeat("舊", 200) + "\n+" + strings.Repeat("新🥾", 200) + "\n\\ No newline at end of file\n"
	b := &batch{paths: []string{"a.json"}, pathSeen: map[string]struct{}{"a.json": {}}}
	b.diff.WriteString(header + body)
	current := b
	for range 4 {
		left, right := splitDiffFragment(current)
		if left == nil || right == nil {
			t.Fatal("fragment was not split")
		}
		for _, side := range []*batch{left, right} {
			if !utf8.Valid(side.diff.Bytes()) || !strings.HasPrefix(side.diff.String(), "diff --git a/a.json b/a.json\n") {
				t.Fatalf("fragment lost UTF-8 validity or identity: %q", side.diff.String())
			}
		}
		current = right
	}
	marker := strings.SplitN(current.diff.String(), "\n", 6)[4]
	if !strings.Contains(marker, "line_origin=+") || !strings.Contains(marker, "new_line=4") || !strings.Contains(marker, "starts_mid_line=true") {
		t.Fatalf("deep fragment lost original coordinates: %s", marker)
	}
}

// A long line inside a larger file must not drop the unchanged source around
// the displayed hunk from the child worksets.
func TestOversizedLineKeepsSurroundingSource(t *testing.T) {
	const path = "testdata/policy_schema.json"
	var before strings.Builder
	for i := range 60 {
		fmt.Fprintf(&before, "unchanged line %02d\n", i)
	}
	prefix := before.String()
	suffix := ""
	for i := 60; i < 120; i++ {
		suffix += fmt.Sprintf("unchanged line %02d\n", i)
	}
	long := longJSONLine("政a", 17_000)
	tests := []struct{ name, base, head string }{
		{"addition", prefix + suffix, prefix + long + "\n" + suffix},
		{"modification", prefix + "old\n" + suffix, prefix + long + "\n" + suffix},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := newFixtureRepo(t)
			writeAndCommit(t, repo, path, tt.base, "add schema", "2025-01-02T00:00:00Z")
			writeAndCommit(t, repo, path, tt.head, "change schema", "2025-01-03T00:00:00Z")
			config := sourceBudgetFixtureConfig(repo, "out")
			config.MaxReviewInputTokens = defaultMaxReviewInputTokens
			config.MaxSourceSnapshotBytes = defaultMaxSourceSnapshotBytes
			config.MaxDiffBytes = 1 << 20
			if _, err := Prepare(t.Context(), config); err != nil {
				t.Fatalf("prepare: %v", err)
			}
			manifest := readManifest(t, filepath.Join(repo, "out", "workset-manifest.json"))
			rebuilt := make(map[string][]byte)
			for _, entry := range manifest.Items {
				assertReviewInputBudget(t, repo, entry, config)
				collectBudgetedPrimary(t, repo, entry, rebuilt)
			}
			if !bytes.Equal(rebuilt[path], []byte(tt.head)) {
				t.Fatalf("primary source coverage lost unchanged lines: got %d of %d bytes", len(rebuilt[path]), len(tt.head))
			}
		})
	}
}
