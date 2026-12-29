package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"unicode/utf8"
)

// publishThroughStub runs the publication step for report against a GitHub
// stand-in and returns the body of every create request it received.
func publishThroughStub(t *testing.T, report string, unavailable []string) ([]string, error) {
	t.Helper()
	pr := target{Action: operationReview, Repository: "octo/project", Number: 42}
	sources := reviewSources(t, pr, nil, 1)
	sources[0].Result.Outputs.Scope.UnavailableFiles = unavailable
	sources[len(sources)-1].Result.Outputs.ReviewCompletion.Report = report
	scope := sources[0].Result.Outputs.Scope
	var bodies []string
	run := func(_ context.Context, _ string, args []string, stdin io.Reader) ([]byte, error) {
		switch {
		case args[0] == "pr":
			return json.Marshal(pullRequest{Number: 42, URL: scope.URL, BaseSHA: scope.BaseSHA, HeadSHA: scope.HeadSHA, State: "OPEN"})
		case args[len(args)-1] == "user":
			return []byte(`{"login":"fixture"}`), nil
		case stdin == nil:
			return nil, nil
		}
		var payload map[string]string
		if err := json.NewDecoder(stdin).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, payload["body"])
		return json.Marshal(githubPublication{ID: 1, URL: scope.URL + "#issuecomment-1"})
	}
	read := func(context.Context) (publicationSources, error) {
		return publicationSources{InputRunID: "run-review-fixture", Tasks: append(sources, publicationTask())}, nil
	}
	_, err := publishReviewAction(t.Context(), pr, true, t.TempDir(), "11", read, run)
	return bodies, err
}

const testMarker = "<!-- hufu-pr-review:42 -->\n\n"

// TestPublicationOfLargeFindingReviewFitsGitHubLimit reproduces issue #132:
// 60 actionable findings on 24 paths of about 942 characters render a report
// that GitHub would reject as a whole.
func TestPublicationOfLargeFindingReviewFitsGitHubLimit(t *testing.T) {
	t.Parallel()
	rawSecret := "ghp_123456789012345678901234567890123456"
	scope := prScope{Requested: target{Action: operationReview, Repository: "octo/project", Number: 42}, URL: "https://github.com/octo/project/pull/42",
		HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40),
		UnavailableFiles: []string{"omitted-probe.go", rawSecret + "/secret.go"}}
	var discovery discoveryResults
	decisions := map[string]findingDecision{}
	for i := range 60 {
		id := fmt.Sprintf("f%02d", i)
		path := fmt.Sprintf("p%02d/", i%24)
		for len(path) < 935 {
			path += "segment/"
		}
		path += "file.go"
		discovery.Candidates = append(discovery.Candidates, reviewCandidate{ID: id,
			Item: finding{Path: path, Line: json.Number(fmt.Sprint(10 + i)), Summary: "summary " + id, Severity: "high"}})
		decisions[id] = findingDecision{ID: id, Disposition: "actionable",
			Title:    fmt.Sprintf("Finding %s title ", id) + strings.Repeat("t", 160),
			Reason:   "Reason " + strings.Repeat("r", 293),
			Trigger:  "Trigger " + strings.Repeat("g", 252),
			Impact:   "Impact " + strings.Repeat("i", 233),
			Evidence: []string{fmt.Sprintf("artifact:sha256:%064d", i)}}
	}
	report, err := renderFindingReview(scope, discovery, decisions)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(report, "## Missing or incomplete patches") != 1 || !strings.Contains(report, "- omitted-probe.go\n") {
		t.Fatalf("saved report did not include missing patches once: %q", report[len(report)-400:])
	}
	if strings.Contains(report, rawSecret) {
		t.Fatal("saved report leaked raw secret in unavailable file path")
	}
	if utf8.RuneCountInString(testMarker+report) <= maxPublicationRunes {
		t.Fatalf("fixture report has %d characters and does not exceed the limit", utf8.RuneCountInString(report))
	}
	bodies, err := publishThroughStub(t, report, scope.UnavailableFiles)
	if err != nil || len(bodies) != 1 {
		t.Fatalf("publication = %d create requests, %v; want one", len(bodies), err)
	}
	body := bodies[0]
	if utf8.RuneCountInString(body) > maxPublicationRunes || !strings.HasPrefix(body, testMarker) {
		t.Fatalf("body has %d characters, marker prefix %t", utf8.RuneCountInString(body), strings.HasPrefix(body, testMarker))
	}
	published, notice, found := strings.Cut(strings.TrimPrefix(body, testMarker), "\n\n## Report truncated\n\n")
	if !found {
		t.Fatal("published body has no truncation notice")
	}
	kept := strings.Count(published, "\n- **")
	t.Logf("report %d characters; published body %d characters with %d of 60 findings", utf8.RuneCountInString(report), utf8.RuneCountInString(body), kept)
	if kept == 0 || kept == 60 {
		t.Fatalf("kept %d of 60 findings", kept)
	}
	if want := fmt.Sprintf("shows %d of %d characters of the review report and omits %d findings.", utf8.RuneCountInString(published), utf8.RuneCountInString(strings.TrimSpace(report)), 60-kept); !strings.Contains(notice, want) {
		t.Fatalf("notice %q does not contain %q", notice, want)
	}
	if !strings.Contains(notice, "`hufu results final --team hufu-pr --all-branches --run run-review-fixture`") {
		t.Fatalf("notice %q does not point to the full report", notice)
	}
	if strings.Contains(body, rawSecret) {
		t.Fatal("published body leaked raw secret")
	}
	if !strings.HasPrefix(report, published) {
		t.Fatal("published part is not a leading part of the report")
	}
	last := published[strings.LastIndex(published, "\n- **")+1:]
	if !strings.Contains(last, "Verification evidence `artifact:sha256:") || !strings.Contains(last, "Impact "+strings.Repeat("i", 233)) {
		t.Fatalf("last kept finding is incomplete: %q", last)
	}
}

func TestPublicationOfFindingReviewWithMissingPatchesDoesNotDuplicate(t *testing.T) {
	t.Parallel()
	const rawSecret = "ghp_123456789012345678901234567890123456"
	scope := prScope{
		Requested:        target{Action: operationReview, Repository: "octo/project", Number: 42},
		URL:              "https://github.com/octo/project/pull/42",
		HeadSHA:          strings.Repeat("a", 40),
		BaseSHA:          strings.Repeat("b", 40),
		UnavailableFiles: []string{"omitted-probe.go", rawSecret + "/secret.go"},
	}
	discovery := discoveryResults{
		Candidates: []reviewCandidate{{ID: "f01", Item: finding{Path: "a.go", Line: json.Number("10"), Summary: "summary", Severity: "high"}}},
	}
	decisions := map[string]findingDecision{
		"f01": {ID: "f01", Disposition: "actionable", Title: "Title", Reason: "Reason", Trigger: "Trigger", Impact: "Impact", Evidence: []string{"e1"}},
	}
	report, err := renderFindingReview(scope, discovery, decisions)
	if err != nil {
		t.Fatal(err)
	}
	bodies, err := publishThroughStub(t, report, scope.UnavailableFiles)
	if err != nil || len(bodies) != 1 {
		t.Fatalf("publication = %d create requests, %v; want one", len(bodies), err)
	}
	body := bodies[0]
	if utf8.RuneCountInString(body) > maxPublicationRunes {
		t.Fatalf("body exceeds GitHub limit: %d characters", utf8.RuneCountInString(body))
	}
	if want := testMarker + strings.TrimSpace(report); body != want {
		t.Fatalf("published body does not match saved report:\ngot:  %q\nwant: %q", body, want)
	}
	if strings.Count(body, "## Missing or incomplete patches") != 1 || !strings.Contains(body, "- omitted-probe.go") {
		t.Fatalf("published body missing or duplicated unavailable patches: %q", body)
	}
	if strings.Contains(body, rawSecret) {
		t.Fatal("published body leaked raw secret")
	}
}

func TestPublicationFitsAtGitHubLimitBoundary(t *testing.T) {
	t.Parallel()
	const header = "https://github.com/octo/project/pull/42\n\n## Actionable findings\n\n"
	finding := func(id string) string {
		return "- **" + id + "** · high · ` a.go `:1\n  reason (Verification evidence `e`)\n"
	}
	room := maxPublicationRunes - utf8.RuneCountInString(testMarker)
	// sized returns a report of exactly runes characters whose second finding
	// holds the padding. Publication trims the saved report, so it ends in text.
	sized := func(runes int) string {
		fixed := header + finding("first") + "- **second** · "
		return fixed + strings.Repeat("é", runes-utf8.RuneCountInString(fixed))
	}
	missing := []string{"missing.go"}
	missingSection := missingPatchesSection(prScope{UnavailableFiles: missing})
	tests := []struct {
		name        string
		report      string
		unavailable []string
		truncated   bool
	}{
		{name: "short report is unchanged", report: strings.TrimSpace(header + finding("first"))},
		{name: "exactly at the limit", report: sized(room)},
		{name: "one character over the limit", report: sized(room + 1), truncated: true},
		{name: "missing patches reach the limit", report: sized(room - utf8.RuneCountInString(missingSection)), unavailable: missing},
		{name: "missing patches already included reach the limit", report: sized(room-utf8.RuneCountInString(missingSection)) + missingSection, unavailable: missing},
		{name: "missing patches exceed the limit", report: sized(room - utf8.RuneCountInString(missingSection) + 1), unavailable: missing, truncated: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			bodies, err := publishThroughStub(t, tt.report, tt.unavailable)
			if err != nil || len(bodies) != 1 {
				t.Fatalf("publication = %d create requests, %v; want one", len(bodies), err)
			}
			body := bodies[0]
			if !tt.truncated {
				if want := testMarker + withMissingPatches(tt.report, prScope{UnavailableFiles: tt.unavailable}); body != want {
					t.Fatalf("body changed: %d characters, want %d", utf8.RuneCountInString(body), utf8.RuneCountInString(want))
				}
				return
			}
			if utf8.RuneCountInString(body) > maxPublicationRunes {
				t.Fatalf("truncated body has %d characters", utf8.RuneCountInString(body))
			}
			if !strings.Contains(body, finding("first")+"\n## Report truncated\n") || !strings.Contains(body, "omits 1 findings.") {
				t.Fatalf("body did not cut before the second finding: %q", body[len(body)-400:])
			}
		})
	}
}
