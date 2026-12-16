package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	fixtureHead      = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	fixtureBase      = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	fixtureMergeBase = "cccccccccccccccccccccccccccccccccccccccc"
)

func fixtureFileResponse(path, content string) []byte {
	raw, _ := json.Marshal(map[string]any{
		"path": path, "type": "file", "encoding": "base64",
		"content": base64.StdEncoding.EncodeToString([]byte(content)), "size": len(content),
	})
	return raw
}

func fixtureComparison(base, mergeBase string) []byte {
	return []byte(fmt.Sprintf(`{"base":%q,"merge_base":%q}`, base, mergeBase))
}

func fixtureServerError(status int) error {
	return fmt.Errorf("fixture request: %w", githubRequestError(errors.New("exit status 1"), status))
}

// fixtureReader answers each query kind from its own scripted responses.
// The last response of a script repeats.
type sourceStep struct {
	raw []byte
	err error
	// block holds the request until its own deadline ends it.
	block bool
}

func fixtureReader(compare, files []sourceStep, limits sourceLimits) (*contextReader, *[2]int) {
	calls := &[2]int{}
	reader := &contextReader{
		scope: prScope{Requested: target{Action: operationReview, Repository: "owner/repo", Number: 7},
			HeadSHA: fixtureHead, BaseSHA: fixtureBase},
		files: map[contextFileKey]contextFile{}, limits: &limits,
	}
	reader.run = func(request context.Context, _ string, args []string) ([]byte, error) {
		script, kind := files, 1
		if strings.Contains(args[len(args)-1], "/compare/") {
			script, kind = compare, 0
		}
		calls[kind]++
		step := script[min(calls[kind], len(script))-1]
		if step.block {
			<-request.Done()
			return nil, fmt.Errorf("fixture request: %w", request.Err())
		}
		return step.raw, step.err
	}
	return reader, calls
}

func TestSourceLookupRetriesTransientFailures(t *testing.T) {
	file := sourceStep{raw: fixtureFileResponse("source.go", "line 1\nline 2\n")}
	comparison := sourceStep{raw: fixtureComparison(fixtureBase, fixtureMergeBase)}
	timeout := sourceStep{err: fmt.Errorf("fixture request: %w", context.DeadlineExceeded)}
	badGateway := sourceStep{err: fixtureServerError(502)}
	notFound := sourceStep{err: fixtureServerError(404)}
	wide := sourceLimits{requests: 16, total: time.Minute}
	for _, test := range []struct {
		name         string
		compare      []sourceStep
		files        []sourceStep
		limits       sourceLimits
		side         string
		wantSHA      string
		wantGap      string
		wantCompares int
		wantFiles    int
		// wantRepeat is the number of extra requests a second identical excerpt makes.
		wantRepeat int
	}{
		{name: "merge base succeeds after a server error", compare: []sourceStep{badGateway, comparison}, files: []sourceStep{file},
			limits: wide, side: "old", wantSHA: fixtureMergeBase, wantCompares: 2, wantFiles: 1},
		{name: "merge base succeeds after a timeout", compare: []sourceStep{timeout, timeout, comparison}, files: []sourceStep{file},
			limits: wide, side: "old", wantSHA: fixtureMergeBase, wantCompares: 3, wantFiles: 1},
		{name: "merge base exhausts its attempts", compare: []sourceStep{badGateway}, files: []sourceStep{file},
			limits: wide, side: "old", wantGap: "every allowed merge-base attempt", wantCompares: sourceAttempts},
		{name: "merge base of another base is rejected without a retry", compare: []sourceStep{{raw: fixtureComparison(fixtureHead, fixtureMergeBase)}},
			files: []sourceStep{file}, limits: wide, side: "old", wantGap: comparisonRejectedGap, wantCompares: 1},
		{name: "merge base without a commit SHA is rejected without a retry", compare: []sourceStep{{raw: fixtureComparison(fixtureBase, "main")}},
			files: []sourceStep{file}, limits: wide, side: "old", wantGap: comparisonRejectedGap, wantCompares: 1},
		{name: "merge base client error is rejected without a retry", compare: []sourceStep{notFound, comparison}, files: []sourceStep{file},
			limits: wide, side: "old", wantGap: comparisonRejectedGap, wantCompares: 1},
		{name: "merge base stops at the request budget", compare: []sourceStep{badGateway}, files: []sourceStep{file},
			limits: sourceLimits{requests: 2, total: time.Minute}, side: "old", wantGap: "source lookup budget ended", wantCompares: 2},
		{name: "file succeeds after a server error", files: []sourceStep{badGateway, file},
			limits: wide, side: "new", wantSHA: fixtureHead, wantFiles: 2},
		{name: "file succeeds after a timeout", files: []sourceStep{timeout, file},
			limits: wide, side: "new", wantSHA: fixtureHead, wantFiles: 2},
		{name: "file exhausts its attempts", files: []sourceStep{badGateway},
			limits: wide, side: "new", wantSHA: fixtureHead, wantGap: "every allowed attempt to read the file", wantFiles: sourceAttempts},
		{name: "file client error is rejected without a retry", files: []sourceStep{notFound, file},
			limits: wide, side: "new", wantSHA: fixtureHead, wantGap: "GitHub did not return the file at the frozen revision.", wantFiles: 1},
		{name: "file of another path is rejected without a retry", files: []sourceStep{{raw: fixtureFileResponse("other.go", "line 1\n")}, file},
			limits: wide, side: "new", wantSHA: fixtureHead, wantGap: "supported text file", wantFiles: 1},
		{name: "file stops at the request budget", files: []sourceStep{timeout},
			limits: sourceLimits{requests: 2, total: time.Minute}, side: "new", wantSHA: fixtureHead, wantGap: "source lookup budget ended", wantFiles: 2},
		{name: "file stops at the time budget", files: []sourceStep{badGateway},
			limits: sourceLimits{requests: 16, total: 30 * time.Millisecond, retryDelay: 40 * time.Millisecond},
			side:   "new", wantSHA: fixtureHead, wantGap: "source lookup budget ended", wantFiles: 1},
		{name: "file's last attempt is cut short by the time budget", files: []sourceStep{badGateway, badGateway, {block: true}},
			limits: sourceLimits{requests: 16, total: 200 * time.Millisecond},
			side:   "new", wantSHA: fixtureHead, wantGap: "source lookup budget ended", wantFiles: sourceAttempts},
		{name: "merge base's last attempt is cut short by the time budget", compare: []sourceStep{badGateway, badGateway, {block: true}},
			files: []sourceStep{file}, limits: sourceLimits{requests: 16, total: 200 * time.Millisecond},
			side: "old", wantGap: "source lookup budget ended", wantCompares: sourceAttempts},
		{name: "merge base keeps its gap after every attempt failed", compare: []sourceStep{badGateway, badGateway, badGateway, comparison},
			files: []sourceStep{file}, limits: wide, side: "old", wantGap: "every allowed merge-base attempt", wantCompares: sourceAttempts},
	} {
		t.Run(test.name, func(t *testing.T) {
			reader, calls := fixtureReader(test.compare, test.files, test.limits)
			location := codeLocation{Path: "source.go", Side: test.side, Line: "2"}
			got := reader.excerpt(t.Context(), location)
			if got.SHA != test.wantSHA || (test.wantGap == "") != (got.Gap == "") || !strings.Contains(got.Gap, test.wantGap) {
				t.Fatalf("excerpt = %+v, want SHA %q and gap containing %q", got, test.wantSHA, test.wantGap)
			}
			if test.wantGap == "" && got.Text != "line 1\nline 2" {
				t.Fatalf("excerpt text = %q", got.Text)
			}
			if *calls != [2]int{test.wantCompares, test.wantFiles} {
				t.Fatalf("requests (compare, file) = %v, want [%d %d]", *calls, test.wantCompares, test.wantFiles)
			}
			// A lookup that the shared budget ended is not recorded as a finished query.
			if strings.Contains(got.Gap, "source lookup budget ended") && (len(reader.files) != 0 || reader.comparisonChecked) {
				t.Fatalf("budget-ended lookup was cached: %d files, comparison checked %v", len(reader.files), reader.comparisonChecked)
			}
			before := calls[0] + calls[1]
			again := reader.excerpt(t.Context(), location)
			if extra := calls[0] + calls[1] - before; extra != test.wantRepeat {
				t.Fatalf("repeated excerpt made %d requests, want %d", extra, test.wantRepeat)
			}
			if (again.Gap == "") != (got.Gap == "") {
				t.Fatalf("repeated excerpt = %+v, first = %+v", again, got)
			}
		})
	}
}

func TestSourceLookupBackoffStaysWithinTimeBudget(t *testing.T) {
	const budget, backoff = 150 * time.Millisecond, 5 * time.Second
	for _, side := range []string{"new", "old"} {
		t.Run(side, func(t *testing.T) {
			failing := []sourceStep{{err: fixtureServerError(502)}}
			reader, calls := fixtureReader(failing, failing, sourceLimits{requests: 16, total: budget, retryDelay: backoff})
			started := time.Now()
			got := reader.excerpt(t.Context(), codeLocation{Path: "source.go", Side: side, Line: "1"})
			if elapsed := time.Since(started); elapsed >= backoff/2 {
				t.Fatalf("lookup with a %v budget returned after %v", budget, elapsed)
			}
			if !strings.Contains(got.Gap, "source lookup budget ended") || calls[0]+calls[1] != 1 ||
				len(reader.files) != 0 || reader.comparisonChecked {
				t.Fatalf("excerpt %+v after %v requests, %d cached files, comparison checked %v",
					got, *calls, len(reader.files), reader.comparisonChecked)
			}
			// The ended budget stays ended for the next candidate.
			if again := reader.excerpt(t.Context(), codeLocation{Path: "source.go", Side: side, Line: "1"}); calls[0]+calls[1] != 1 ||
				!strings.Contains(again.Gap, "source lookup budget ended") {
				t.Fatalf("repeated excerpt %+v after %v requests", again, *calls)
			}
		})
	}
}

func TestSourceLookupEndsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	reader, calls := fixtureReader(nil, []sourceStep{{err: fixtureServerError(503)}}, sourceLimits{requests: 16, total: time.Minute})
	run := reader.run
	reader.run = func(request context.Context, workspace string, args []string) ([]byte, error) {
		cancel()
		return run(request, workspace, args)
	}
	got := reader.excerpt(ctx, codeLocation{Path: "source.go", Side: "new", Line: "1"})
	if got.Gap == "" || calls[1] != 1 || len(reader.files) != 0 {
		t.Fatalf("canceled lookup: excerpt %+v, %d requests, %d cached files", got, calls[1], len(reader.files))
	}
	_, _, err := reader.writeCandidate(ctx, reviewCandidate{ID: "2/0", Item: finding{Path: "source.go", Side: "new", Line: "1"}}, 1)
	if !errors.Is(err, context.Canceled) || calls[1] != 1 {
		t.Fatalf("canceled candidate: error %v, %d requests", err, calls[1])
	}
}

func TestGitHubStatusFromDiagnostics(t *testing.T) {
	for _, test := range []struct {
		name      string
		output    string
		status    int
		transient bool
	}{
		{name: "bad gateway", output: "gh: Bad Gateway (HTTP 502)\n", status: 502, transient: true},
		{name: "service unavailable", output: "gh: Service Unavailable (HTTP 503)\n", status: 503, transient: true},
		{name: "not found", output: "gh: Not Found (HTTP 404)\n", status: 404},
		{name: "no status", output: "gh: authentication required\n"},
		{name: "bad gateway without a JSON body", output: "gh: HTTP 502\n", status: 502, transient: true},
		{name: "client error without a JSON body", output: "gh: HTTP 404\n", status: 404},
		{name: "message that quotes another status", output: "gh: upstream said HTTP 502 (HTTP 422)\n", status: 422},
		{name: "status past the kept prefix", output: strings.Repeat("x", maxStatusOutputBytes) + "(HTTP 502)"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var output statusOutput
			for _, chunk := range []string{test.output[:len(test.output)/2], test.output[len(test.output)/2:]} {
				if n, err := output.Write([]byte(chunk)); n != len(chunk) || err != nil {
					t.Fatalf("Write = %d, %v", n, err)
				}
			}
			if got := output.httpStatus(); got != test.status {
				t.Fatalf("status = %d, want %d", got, test.status)
			}
			if got := transientSourceError(fixtureServerError(output.httpStatus()), t.Context()); got != test.transient {
				t.Fatalf("transient = %v, want %v", got, test.transient)
			}
		})
	}
}

func TestFrozenChangeKeepsPatchGapReason(t *testing.T) {
	const token = "gho_" + "abcdefghijklmnopqrstuvwx0123456789ABCDEF"
	scope := prScope{Requested: target{Action: operationReview}, ChangedFiles: 5}
	pages := [][]changedFile{{
		{Path: "match.go", Status: "modified", Additions: 1, Patch: "@@ -1 +1,2 @@\n+added()\n keep()"},
		{Path: "omitted.bin", Status: "modified"},
		{Path: "truncated.go", Status: "modified", Additions: 1, Deletions: 1, Patch: "@@ -1,2 +1,2 @@\n-old\n+new"},
		{Path: "key.txt", Status: "added", Additions: 3,
			Patch: "@@ -0,0 +1,3 @@\n+-----BEGIN PRIVATE KEY-----\n+fixture-private-material\n+-----END PRIVATE KEY-----"},
		{Path: "big.go", Status: "added", Additions: 1, Patch: "@@ -0,0 +1 @@\n+" + strings.Repeat("large", maxEvidenceBytes/5)},
	}}
	_, _, changes, err := prepareReviewEvidence(&scope, pullRequest{}, pages)
	if err != nil {
		t.Fatal(err)
	}
	// A masked credential that keeps its line ranges stays usable for matching.
	masked, err := renderMaskedChange(token)
	if err != nil {
		t.Fatal(err)
	}
	changes = append(changes, masked...)
	encoded, err := json.Marshal(changes)
	if err != nil || strings.Contains(string(encoded), "fixture-private-material") || strings.Contains(string(encoded), token) {
		t.Fatalf("frozen changes kept a credential or failed to encode: %v", err)
	}
	for _, test := range []struct {
		name     string
		anchor   sourceExcerpt
		wantKind string
		wantGap  string
		wantLine int
	}{
		{name: "matching changed line", anchor: fixtureAnchor("match.go", "new", "1", "added()\nkeep()"), wantLine: 1},
		{name: "available patch with another line", anchor: fixtureAnchor("match.go", "new", "2", "added()\nkeep()"),
			wantKind: gapNoMatchingLine, wantGap: "patch for this file is available"},
		{name: "available patch with other content", anchor: fixtureAnchor("match.go", "new", "1", "different()\nkeep()"),
			wantKind: gapNoMatchingLine, wantGap: "patch for this file is available"},
		{name: "patch omitted by GitHub", anchor: fixtureAnchor("omitted.bin", "new", "1", "data"),
			wantKind: gapGitHubPatch, wantGap: "GitHub omitted or truncated"},
		{name: "patch truncated by GitHub", anchor: fixtureAnchor("truncated.go", "new", "1", "new"),
			wantKind: gapGitHubPatch, wantGap: "GitHub omitted or truncated"},
		{name: "patch excluded by masking", anchor: fixtureAnchor("key.txt", "new", "2", "one\ntwo\nthree"),
			wantKind: gapPatchRedaction, wantGap: "masking a recognizable credential"},
		{name: "patch excluded by the budget", anchor: fixtureAnchor("big.go", "new", "1", "large"),
			wantKind: gapPatchBudget, wantGap: "exceeded the review evidence budget"},
		{name: "masked patch that keeps its lines", anchor: fixtureAnchor("masked.txt", "new", "1", "[REDACTED]"), wantLine: 1},
		{name: "path outside the change", anchor: fixtureAnchor("elsewhere.go", "new", "1", "added()"),
			wantKind: gapNoAnchorPatch, wantGap: "records no patch for the anchor path"},
		{name: "withheld anchor source of a patch excluded by masking",
			anchor:   sourceExcerpt{Location: codeLocation{Path: "key.txt", Side: "new"}, Gap: "Source file withheld because it contains a recognizable credential."},
			wantKind: gapPatchRedaction, wantGap: "masking a recognizable credential"},
		{name: "anchor source gap", anchor: sourceExcerpt{Location: codeLocation{Path: "match.go", Side: "new"}, Gap: "missing"},
			wantKind: gapAnchorSource, wantGap: "anchor source could not be checked"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := relevantChange(changes, test.anchor)
			if got.GapKind != test.wantKind || got.Line != test.wantLine || (test.wantGap == "") != (got.Gap == "") ||
				!strings.Contains(got.Gap, test.wantGap) || (got.Gap == "") != (got.Patch != "") {
				t.Fatalf("change = %+v, want kind %q, line %d and gap containing %q", got, test.wantKind, test.wantLine, test.wantGap)
			}
		})
	}
}

func renderMaskedChange(token string) ([]changedFile, error) {
	scope := prScope{Requested: target{Action: operationReview}, ChangedFiles: 1}
	_, _, changes, err := prepareReviewEvidence(&scope, pullRequest{}, [][]changedFile{{
		{Path: "masked.txt", Status: "added", Additions: 1, Patch: "@@ -0,0 +1 @@\n+" + token},
	}})
	return changes, err
}

func fixtureAnchor(path, side, line, text string) sourceExcerpt {
	return sourceExcerpt{
		Location: codeLocation{Path: path, Side: side, Line: json.Number(line)},
		First:    1, Last: strings.Count(text, "\n") + 1, Text: text,
	}
}

func TestMissingPatchLeavesCandidateIncomplete(t *testing.T) {
	scope := prScope{
		Requested: target{Action: operationReview, Repository: "owner/repo", Number: 7},
		URL:       "https://github.com/owner/repo/pull/7", HeadSHA: fixtureHead, BaseSHA: fixtureBase,
	}
	changes := []changedFile{
		{Path: "source.go", Status: "modified", PatchGap: gapPatchBudget},
		{Path: "other.go", Status: "modified", Patch: "@@ -1 +1,2 @@\n+added()\n keep()"},
	}
	candidates := []reviewCandidate{
		{ID: "2/0", Model: "ollama/primary", Item: finding{Path: "source.go", Side: "new", Line: "1", Severity: "warning", Summary: "missing patch"}},
		{ID: "2/1", Model: "ollama/primary", Item: finding{Path: "other.go", Side: "new", Line: "2", Severity: "warning", Summary: "mismatch"}},
		{ID: "2/2", Model: "ollama/primary", Item: finding{Path: "other.go", Side: "new", Line: "1", Severity: "warning", Summary: "match"}},
	}
	workspace := t.TempDir()
	got, err := prepareFindingContext(t.Context(), workspace, scope, changes, candidates, "ollama/verifier",
		func(_ context.Context, _ string, args []string) ([]byte, error) {
			path := "source.go"
			if strings.Contains(args[len(args)-1], "other.go") {
				path = "other.go"
			}
			return fixtureFileResponse(path, "added()\nkeep()\n"), nil
		}, lookupBudget{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	batches := got.Outputs["finding_plan"].(findingPlan).Batches
	if len(batches) != len(candidates) {
		t.Fatalf("expected one verification per candidate, got %d", len(batches))
	}
	batch := map[string]plannedFinding{}
	for _, single := range batches {
		if len(single) != 1 {
			t.Fatal("multiple evidence keys exposed to the same verifier")
		}
		for id, item := range single {
			batch[id] = item
		}
	}
	if validFindingDecision(findingDecision{ID: "2/2", Disposition: "refuted", Reason: "guard", Evidence: []string{batch["2/0"].ArtifactID}}, batch["2/2"]) {
		t.Fatal("accepted another candidate's evidence")
	}
	for _, test := range []struct {
		id       string
		complete bool
		kind     string
	}{
		{id: "2/0", kind: gapPatchBudget},
		{id: "2/1", kind: gapNoMatchingLine},
		{id: "2/2", complete: true},
	} {
		t.Run(test.id, func(t *testing.T) {
			planned := batch[test.id]
			if planned.Complete != test.complete {
				t.Fatalf("planned finding = %+v, want complete %v", planned, test.complete)
			}
			var source findingContext
			for _, evidence := range got.Artifacts {
				if evidence.ID != planned.ArtifactID {
					continue
				}
				data, err := os.ReadFile(filepath.Join(workspace, evidence.Path))
				if err != nil || json.Unmarshal(data, &source) != nil {
					t.Fatalf("read candidate evidence: %v", err)
				}
			}
			if source.Candidate.ID != test.id || source.Change.GapKind != test.kind || (source.Change.Gap == "") != test.complete {
				t.Fatalf("candidate evidence change = %+v, want gap kind %q", source.Change, test.kind)
			}
		})
	}
}

// fakeSourceGH answers source lookups like the GitHub CLI with --include.
// Each query kind fails its first scripted requests with the given status.
const fakeSourceGH = `#!/bin/sh
for last; do :; done
case "$last" in */compare/*) kind=compare ;; *) kind=file ;; esac
count=$(($(cat "$FAKE_GH/$kind.count" 2>/dev/null || echo 0) + 1))
echo "$count" > "$FAKE_GH/$kind.count"
if [ "$count" -le "$(cat "$FAKE_GH/$kind.failures" 2>/dev/null || echo 0)" ]; then
  printf 'HTTP/2.0 %s\nContent-Type: text/html\r\n\r\n' "$(cat "$FAKE_GH/$kind.status")"
  cat "$FAKE_GH/$kind.stderr" >&2
  exit 1
fi
printf 'HTTP/2.0 200 OK\nContent-Type: application/json\r\nX-Fixture: 1\r\n\r\n'
cat "$FAKE_GH/$kind.body"
`

func TestSourceLookupReadsStatusFromGitHubCLI(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(fakeSourceGH), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	type failure struct {
		count          int
		status, stderr string
	}
	for _, test := range []struct {
		name         string
		side         string
		compare      failure
		file         failure
		wantSHA      string
		wantGap      string
		wantCompares int
		wantFiles    int
	}{
		{name: "file read retries a bad gateway without a JSON body", side: "new",
			file:    failure{count: 1, status: "502 Bad Gateway", stderr: "gh: HTTP 502\n"},
			wantSHA: fixtureHead, wantFiles: 2},
		{name: "merge base retries a bad gateway that the jq filter cannot parse", side: "old",
			compare: failure{count: 2, status: "502 Bad Gateway", stderr: "invalid character '<' looking for beginning of value\n"},
			wantSHA: fixtureMergeBase, wantCompares: 3, wantFiles: 1},
		{name: "file read retries a server error with a JSON body", side: "new",
			file:    failure{count: 1, status: "503 Service Unavailable", stderr: "gh: Service Unavailable (HTTP 503)\n"},
			wantSHA: fixtureHead, wantFiles: 2},
		{name: "file read rejects a client error without a retry", side: "new",
			file:    failure{count: 3, status: "404 Not Found", stderr: "gh: Not Found (HTTP 404)\n"},
			wantSHA: fixtureHead, wantGap: "GitHub did not return the file at the frozen revision.", wantFiles: 1},
		{name: "merge base rejects a client error that the jq filter cannot parse", side: "old",
			compare: failure{count: 3, status: "404 Not Found", stderr: "invalid character '<' looking for beginning of value\n"},
			wantGap: comparisonRejectedGap, wantCompares: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			state := t.TempDir()
			t.Setenv("FAKE_GH", state)
			for name, content := range map[string]string{
				"compare.body":     string(fixtureComparison(fixtureBase, fixtureMergeBase)) + "\n",
				"file.body":        string(fixtureFileResponse("source.go", "line 1\nline 2\n")),
				"compare.failures": fmt.Sprint(test.compare.count), "compare.status": test.compare.status, "compare.stderr": test.compare.stderr,
				"file.failures": fmt.Sprint(test.file.count), "file.status": test.file.status, "file.stderr": test.file.stderr,
			} {
				if err := os.WriteFile(filepath.Join(state, name), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			reader := &contextReader{
				scope: prScope{Requested: target{Action: operationReview, Repository: "owner/repo", Number: 7},
					HeadSHA: fixtureHead, BaseSHA: fixtureBase},
				workspace: t.TempDir(), run: runGitHub, files: map[contextFileKey]contextFile{},
				limits: &sourceLimits{requests: 16, total: time.Minute},
			}
			got := reader.excerpt(t.Context(), codeLocation{Path: "source.go", Side: test.side, Line: "2"})
			if got.SHA != test.wantSHA || got.Gap != test.wantGap || (test.wantGap == "" && got.Text != "line 1\nline 2") {
				t.Fatalf("excerpt = %+v, want SHA %q and gap %q", got, test.wantSHA, test.wantGap)
			}
			for kind, want := range map[string]int{"compare": test.wantCompares, "file": test.wantFiles} {
				raw, _ := os.ReadFile(filepath.Join(state, kind+".count"))
				if count := strings.TrimSpace(string(raw)); count != fmt.Sprint(want) && (count != "" || want != 0) {
					t.Fatalf("%s requests = %q, want %d", kind, count, want)
				}
			}
		})
	}
}
