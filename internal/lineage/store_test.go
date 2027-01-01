package lineage

import (
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/kjelly/hufu/internal/runtimestore"
)

func openStore(t *testing.T, dir string) (*runtimestore.Store, Store) {
	t.Helper()
	db, err := runtimestore.Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s, err := New(db)
	if err != nil {
		t.Fatal(err)
	}
	return db, s
}

func version(t *testing.T, s Store, k Kind, id, body string) Version {
	t.Helper()
	v, err := s.Version(k, id, sha256.Sum256([]byte(body)))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func record(t *testing.T, s Store, v Version, labels Labels, sources ...Version) {
	t.Helper()
	if err := s.Record(t.Context(), Result{Target: v, Outcome: Confirmed, Labels: labels, Sources: sources}); err != nil {
		t.Fatal(err)
	}
}

func check(t *testing.T, s Store, v Version, state State, labels Labels, sources ...Version) {
	t.Helper()
	got, err := s.Revalidate(t.Context(), v)
	if err != nil || got.State != state || got.Labels != labels || !slices.Equal(got.Sources, sources) {
		t.Fatalf("revalidation = %+v, %v, want state %v labels %+v sources %v", got, err, state, labels, sources)
	}
}

var public = Labels{Trusted, Public}

func TestDerivedVersionsAfterRestart(t *testing.T) {
	dir := t.TempDir()
	db, s := openStore(t, dir)
	original := version(t, s, File, "input", "private")
	external := version(t, s, Artifact, "external", "issue")
	summary := version(t, s, Summary, "brief", "summary")
	copyID := version(t, s, Artifact, "copy", "summary")
	renamed := version(t, s, File, "out", "summary")
	record(t, s, original, Labels{Trusted, Sensitive})
	record(t, s, external, Labels{Untrusted, Public})
	record(t, s, summary, public, original, external)
	record(t, s, copyID, public, summary)
	record(t, s, renamed, public, copyID)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	_, next := openStore(t, dir)
	check(t, next, version(t, next, File, "out", "summary"), Verified, Labels{Untrusted, Sensitive}, copyID)
	check(t, next, summary, Verified, Labels{Untrusted, Sensitive}, original, external)
	check(t, next, copyID, Verified, Labels{Untrusted, Sensitive}, summary)
	check(t, next, external, Verified, Labels{Untrusted, Public})
	replacement := version(t, next, File, "out", "new")
	check(t, next, replacement, Missing, Labels{})
	record(t, next, replacement, public)
	check(t, next, replacement, Verified, public)
	check(t, next, renamed, Verified, Labels{Untrusted, Sensitive}, copyID)
}

func TestResultOutcomes(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name    string
		outcome Outcome
		state   State
	}{
		{"denied", Denied, Missing}, {"partial", Partial, Pending}, {"unknown", Unknown, Pending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			db, s := openStore(t, dir)
			target := version(t, s, File, "target", "bytes")
			event := Result{Target: target, Outcome: tc.outcome, Labels: public}
			if err := s.Record(ctx, event); err != nil {
				t.Fatal(err)
			}
			if tc.outcome == Denied {
				if exists, err := db.HasDocumentPrefix(ctx, "resource_lineage/"); err != nil || exists {
					t.Fatalf("denial created state: %t %v", exists, err)
				}
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			_, s = openStore(t, dir)
			check(t, s, target, tc.state, Labels{})
			derived := version(t, s, Summary, "report", "derived")
			record(t, s, derived, public, target)
			record(t, s, target, public)
			check(t, s, target, Verified, public)
			check(t, s, derived, Verified, Labels{}, target)
			record(t, s, target, Labels{Trusted, Sensitive})
			if err := s.Record(ctx, event); err != nil {
				t.Fatal(err)
			}
			if tc.outcome == Denied {
				check(t, s, target, Verified, Labels{Trusted, Sensitive})
			} else {
				check(t, s, target, Pending, Labels{})
			}
			record(t, s, target, public)
			check(t, s, target, Verified, Labels{Trusted, Sensitive})
		})
	}
}

func TestPruneAndRevalidate(t *testing.T) {
	ctx := t.Context()
	_, s := openStore(t, t.TempDir())
	a := version(t, s, File, "file", "source")
	b := version(t, s, Artifact, "copy", "source")
	c := version(t, s, Summary, "summary", "derived")
	record(t, s, a, public)
	record(t, s, b, public, a)
	record(t, s, c, public, b)
	check(t, s, c, Verified, public, b)
	record(t, s, a, Labels{Untrusted, Public})
	check(t, s, c, Verified, Labels{Untrusted, Public}, b)
	if err := s.Record(ctx, Result{Target: a, Outcome: Unknown}); err != nil {
		t.Fatal(err)
	}
	check(t, s, c, Verified, Labels{}, b)
	record(t, s, a, public)
	check(t, s, c, Verified, Labels{Untrusted, Public}, b)
	if err := s.Prune(ctx, 2); err != nil {
		t.Fatal(err)
	}
	check(t, s, b, Missing, Labels{})
	check(t, s, c, Verified, Labels{}, b)
	// Re-observing the evicted copy without its original inputs must not
	// promote a retained descendant.
	record(t, s, b, public)
	check(t, s, c, Verified, Labels{}, b)
	if err := s.Prune(ctx, 0); err != nil {
		t.Fatal(err)
	}
	check(t, s, c, Missing, Labels{})
	record(t, s, c, public, b)
	check(t, s, c, Verified, Labels{}, b)
	unknown := version(t, s, Summary, "missing-input", "text")
	record(t, s, unknown, public)
	check(t, s, unknown, Verified, Labels{})
}

func TestBoundedHistory(t *testing.T) {
	_, s := openStore(t, t.TempDir())
	versions := make([]Version, maxVersions+1)
	for i := range versions {
		versions[i] = version(t, s, File, "path", strconv.Itoa(i))
		record(t, s, versions[i], public)
	}
	check(t, s, versions[0], Missing, Labels{})
	check(t, s, versions[1], Verified, public)
	check(t, s, versions[maxVersions], Verified, public)
	target := version(t, s, Summary, "summary", "derived")
	record(t, s, target, public, versions[2:MaxSources+2]...)
	check(t, s, target, Verified, public, versions[2:MaxSources+2]...)
	if err := s.Record(t.Context(), Result{Target: target, Outcome: Confirmed, Labels: public, Sources: versions[2 : MaxSources+3]}); !errors.Is(err, errInvalid) {
		t.Fatalf("oversize: %v", err)
	}
	check(t, s, target, Verified, public, versions[2:MaxSources+2]...)
}

func TestWorkspaceIsolation(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, s := openStore(t, dir)
	const id = "private-path-canary"
	const payload = "private-content-canary"
	src := version(t, s, File, id, payload)
	record(t, s, src, public)
	check(t, s, version(t, s, Artifact, id, payload), Missing, Labels{})
	var name string
	var body []byte
	var decisions, events int
	err := db.DB().QueryRowContext(ctx, "SELECT name,body,(SELECT count(*) FROM task_authorizations),(SELECT count(*) FROM events) FROM runtime_documents").Scan(&name, &body, &decisions, &events)
	if err != nil || decisions != 0 || events != 0 {
		t.Fatalf("unexpected authority or journal writes: %d %d %v", decisions, events, err)
	}
	for _, canary := range []string{id, payload} {
		if strings.Contains(name+string(body), canary) {
			t.Fatal("raw identifier or content persisted")
		}
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	_, same := openStore(t, alias)
	check(t, same, version(t, same, File, id, payload), Verified, public)
	otherDB, other := openStore(t, t.TempDir())
	if err := otherDB.PutDocument(ctx, name, body); err != nil {
		t.Fatal(err)
	}
	local := version(t, other, File, id, payload)
	check(t, other, local, Missing, Labels{})
	if _, err := other.Revalidate(ctx, src); !errors.Is(err, errInvalid) {
		t.Fatalf("foreign version: %v", err)
	}
	if err := other.Record(ctx, Result{Target: local, Outcome: Confirmed, Labels: public, Sources: []Version{src}}); !errors.Is(err, errInvalid) {
		t.Fatalf("foreign source: %v", err)
	}
	check(t, other, local, Missing, Labels{})
	if err := db.PutDocument(ctx, name, []byte("invalid")); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Revalidate(ctx, src); !errors.Is(err, errInvalid) || got.State != Missing || got.Labels != (Labels{}) {
		t.Fatalf("corrupt history: %+v %v", got, err)
	}
}

func TestConcurrentResults(t *testing.T) {
	dir := t.TempDir()
	_, first := openStore(t, dir)
	_, second := openStore(t, dir)
	target := version(t, first, File, "source", "payload")
	results := make(chan error, 2)
	for s, labels := range map[Store]Labels{first: {Trusted, Sensitive}, second: {Untrusted, Public}} {
		go func() { results <- s.Record(t.Context(), Result{Target: target, Outcome: Confirmed, Labels: labels}) }()
	}
	err := errors.Join(<-results, <-results)
	if err != nil {
		t.Fatal(err)
	}
	check(t, first, target, Verified, Labels{Untrusted, Sensitive})
}
