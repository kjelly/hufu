package main

import (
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
	if got, gap := reader.resolveSymbol(loc, fixtureMergeBase); gap != "" || got.Path != "pkg/old.go" {
		t.Fatalf("%+v %s", got, gap)
	}
	loc.Side = "new"
	if got, _ := reader.resolveSymbol(loc, fixtureHead); got != loc {
		t.Fatal(got)
	}
	loc.Match = "func Shared("
	if got := reader.excerpt(t.Context(), loc); got.Gap == "" || calls[1] != 0 {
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
