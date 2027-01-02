package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPinnedGoDeclarationLookup(t *testing.T) {
	for _, tc := range []struct{ match, file, decl string }{
		{"func withProviderUsageObservation(", "provider_usage_observation.go", "func withProviderUsageObservation() {}"},
		{"observedProviderUsage(", "provider_usage_observation.go", "func observedProviderUsage() {}"},
		{"type StreamDiagnostics struct", "stream_diagnostics.go", "type StreamDiagnostics struct{}"},
	} {
		t.Run(tc.match, func(t *testing.T) {
			file := "internal/agent/" + tc.file
			reader, calls := fixtureReader(nil, []sourceStep{{raw: fixtureFileResponse(file, "package agent\n"+tc.decl+"\n")}}, sourceLimits{requests: 5, total: time.Minute})
			reader.changes = []changedFile{{Path: file, Patch: "@@ -1 +1 @@ " + tc.decl + "\n-foo\n+bar"}}
			loc := codeLocation{Path: "internal/agent/provider_request.go", Side: "new", Match: tc.match}
			got := reader.excerpt(t.Context(), loc)
			if got.Declaration == "" || got.Gap != "" || got.Location.Path != file || got.SHA != fixtureHead || !strings.Contains(got.Text, tc.decl) || calls[1] != 1 {
				t.Fatalf("%+v calls=%v", got, *calls)
			}
		})
	}
}

func TestFrozenGoIndexBoundaries(t *testing.T) {
	reader, calls := fixtureReader(nil, []sourceStep{{raw: fixtureFileResponse("pkg/a.go", "package pkg\nvar text = `\nfunc Fake() {}\n`\n")}}, sourceLimits{requests: 5, total: time.Minute})
	reader.changes = []changedFile{
		{Path: "pkg/a.go", PreviousPath: "pkg/old.go", Patch: "-type Before int\n+func Fake() {}\n+func Shared() {}"},
		{Path: "pkg/b.go", Patch: "+func Shared() {}"},
	}
	loc := codeLocation{Path: "pkg/other.go", Side: "old", Match: "type Before"}
	if got, gap := reader.resolveSymbol(t.Context(), loc, fixtureMergeBase); gap != "" || got.Path != "pkg/old.go" {
		t.Fatalf("%+v %s", got, gap)
	}
	loc.Side = "new"
	if got, _ := reader.resolveSymbol(t.Context(), loc, fixtureHead); got != loc {
		t.Fatal(got)
	}
	loc.Match = "func Fake("
	if got := reader.excerpt(t.Context(), loc); got.Gap == "" || calls[1] != 1 {
		t.Fatal(got)
	}
	loc.Path = "../pkg/a.go"
	if got := reader.excerpt(t.Context(), loc); got.Gap == "" || calls[1] != 1 {
		t.Fatal(got)
	}
}

func TestGoDeclarationLookupRejectsMaskedPaths(t *testing.T) {
	const patch = "+func Real() {}"
	for _, paths := range [][]string{{"pkg/[REDACTED].go"}, {"pkg/real.go", "pkg/z[REDACTED:token].go"}} {
		reader, calls := fixtureReader(nil, []sourceStep{{err: fixtureServerError(404)}}, sourceLimits{requests: 5, total: time.Minute})
		for _, path := range paths {
			reader.changes = append(reader.changes, changedFile{Path: path, Patch: patch})
		}
		loc := codeLocation{Path: "pkg/other.go", Side: "new", Match: "func Real("}
		got := reader.excerpt(t.Context(), loc)
		if got.Gap == "" || got.Text != "" || got.Location != loc || calls[1] != 0 {
			t.Errorf("paths %v: excerpt=%+v reads=%d", paths, got, calls[1])
		}
	}
}

func TestCrossFileGoDeclarationDisambiguation(t *testing.T) {
	const real = "package pkg\nfunc Real() {}\n"
	for _, tc := range []struct {
		name, side, competing, gap string
		budget, priorFiles, reads  int
	}{
		{name: "new raw string", side: "new", competing: "package pkg\nvar text = `\nfunc Real() {}\n`\n", budget: 4, reads: 2},
		{name: "old raw string", side: "old", competing: "package pkg\nvar text = `\nfunc Real() {}\n`\n", budget: 4, reads: 2},
		{name: "new block comment", side: "new", competing: "package pkg\n/*\nfunc Real() {}\n*/\n", budget: 4, reads: 2},
		{name: "old block comment", side: "old", competing: "package pkg\n/*\nfunc Real() {}\n*/\n", budget: 4, reads: 2},
		{name: "two real declarations", side: "new", competing: real, gap: "ambiguous", budget: 4, reads: 2},
		{name: "competing declaration without a body", side: "new", competing: "package pkg\nfunc Real()\n", gap: "ambiguous", budget: 4, reads: 2},
		{name: "unavailable source", side: "new", gap: "did not return the file", budget: 4, reads: 2},
		{name: "unparseable source", side: "new", competing: "package pkg\nfunc Real() {\n", gap: "could not be verified", budget: 4, reads: 2},
		{name: "masked competing declaration", side: "new", competing: "package pkg\nfunc Real() {\npassword := \"sensitive-fixture-value\"\n_ = password\n}\n", gap: "could not be verified", budget: 4, reads: 2},
		{name: "request budget", side: "old", competing: real, gap: "budget", budget: 2, reads: 1},
		{name: "file limit", side: "new", competing: real, gap: "budget", budget: 4, priorFiles: maxContextFiles - 1, reads: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sha, textPath, patch := fixtureHead, "pkg/text.go", "+func Real() {}"
			if tc.side == "old" {
				sha, textPath, patch = fixtureMergeBase, "pkg/text_before.go", "-func Real() {}"
			}
			competing := sourceStep{err: fixtureServerError(404)}
			if tc.competing != "" {
				competing = sourceStep{raw: fixtureFileResponse(textPath, tc.competing)}
			}
			reader, calls := fixtureReader([]sourceStep{{raw: fixtureComparison(fixtureBase, fixtureMergeBase)}},
				[]sourceStep{{raw: fixtureFileResponse("pkg/real.go", real)}, competing}, sourceLimits{requests: tc.budget, total: time.Minute})
			reader.priorFiles = tc.priorFiles
			reader.changes = []changedFile{{Path: "pkg/text.go", PreviousPath: "pkg/text_before.go", Patch: patch}, {Path: "pkg/real.go", Patch: patch}}
			// A cached declaration from the other revision must not prove this candidate.
			otherSHA := fixtureMergeBase
			if tc.side == "old" {
				otherSHA = fixtureHead
			}
			reader.files[contextFileKey{path: textPath, sha: otherSHA}] = contextFile{text: real, functions: sourceFunctions(textPath, real, nil)}
			if tc.priorFiles > 0 {
				reader.priorFiles-- // The opposite-side cache entry also counts toward the file cap.
			}
			run := reader.run
			reader.run = func(ctx context.Context, workspace string, args []string) ([]byte, error) {
				endpoint := args[len(args)-1]
				if strings.Contains(endpoint, "/contents/") {
					want := "pkg/real.go"
					if calls[1] > 0 {
						want = textPath
					}
					if !strings.HasSuffix(endpoint, "/contents/"+want+"?ref="+sha) {
						t.Fatalf("unexpected pinned source request: %s", endpoint)
					}
				}
				return run(ctx, workspace, args)
			}
			loc := codeLocation{Path: "pkg/other.go", Side: tc.side, Match: "func Real("}
			got := reader.excerpt(t.Context(), loc)
			if got.SHA != sha || calls[1] != tc.reads {
				t.Errorf("excerpt=%+v calls=%v", got, *calls)
			}
			if tc.gap != "" {
				if !strings.Contains(got.Gap, tc.gap) || got.Text != "" || got.Location != loc {
					t.Fatalf("want gap %q without evidence, got %+v", tc.gap, got)
				}
				return
			}
			if got.Gap != "" || got.Location.Path != "pkg/real.go" || got.Declaration != loc.Match || got.Text != "func Real() {}" {
				t.Fatalf("want real declaration, got %+v", got)
			}
			if again := reader.excerpt(t.Context(), loc); again != got || calls[1] != tc.reads {
				t.Fatalf("repeated lookup did not reuse pinned source: %+v calls=%v", again, *calls)
			}
		})
	}
}

func TestVerifiedDiscoverySourceReuse(t *testing.T) {
	dir := t.TempDir()
	reader, calls := fixtureReader(nil, nil, sourceLimits{requests: 5, total: time.Minute})
	loc := codeLocation{Path: "pkg/actual.go", Side: "new", Match: "func Resolve("}
	src := sourceExcerpt{Declaration: loc.Match, Location: loc, SHA: fixtureHead, First: 8, Last: 8, Text: "func Resolve() {}"}
	data, err := json.Marshal(integrationEvidence{Head: fixtureHead, Base: fixtureBase, Excerpts: []sourceExcerpt{src, {Gap: "unavailable"}}})
	if err != nil {
		t.Fatal(err)
	}
	id := fmt.Sprintf("sha256-%x", sha256.Sum256(data))
	name := filepath.Join(dir, id)
	if err := os.WriteFile(name, data, 0600); err != nil {
		t.Fatal(err)
	}
	plan := discoveryPlan{Evidence: id, SourceCount: 2}
	reader.inherited, err = verifiedDiscoverySources(dir, plan, reader.scope, false)
	if err != nil || len(reader.inherited) != 1 {
		t.Fatalf("%v %v", reader.inherited, err)
	}
	loc.Path = "pkg/guess.go"
	if got := reader.excerpt(t.Context(), loc); got != src || calls[1] != 0 {
		t.Fatal(got)
	}
	if got := inheritSources(reader.inherited, []sourceExcerpt{{Location: loc}}); len(got) != 1 || got[0] != src {
		t.Fatal(got)
	}
	stale := reader.scope
	stale.HeadSHA = fixtureMergeBase
	if _, err := verifiedDiscoverySources(dir, plan, stale, false); err == nil {
		t.Fatal("accepted another head")
	}
	if _, err := verifiedDiscoverySources(dir, plan, reader.scope, true); err == nil {
		t.Fatal("accepted another pass")
	}
	if err := os.WriteFile(name, append(data, ' '), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := verifiedDiscoverySources(dir, plan, reader.scope, false); err == nil {
		t.Fatal("accepted altered content")
	}
}
