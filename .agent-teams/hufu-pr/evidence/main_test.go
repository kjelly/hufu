package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/kjelly/hufu/internal/golangruntime"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 4 && os.Args[1] == golangruntime.ChildArg {
		os.Exit(golangruntime.RunChild(os.Args[2], os.Args[3], os.Stdin, os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

func TestEmbeddedPullRequestEvidence(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake GitHub CLI uses a Unix shell script")
	}
	bin, workspace := t.TempDir(), t.TempDir()
	fakeGH := `#!/bin/sh
case "$1" in
pr)
  printf '%s\n' '{"number":53,"url":"https://github.com/example/project/pull/53","baseRefOid":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","headRefOid":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","changedFiles":1,"state":"OPEN","body":"Fixture","statusCheckRollup":[{"name":"CI","conclusion":"FAILURE","detailsUrl":"https://github.com/example/project/actions/runs/100/job/123"}]}'
  ;;
api)
  case "$*" in
    *graphql*) printf '%s\n' '{"data":{"repository":{"pullRequest":{"number":53,"baseRefOid":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","headRefOid":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","reviewThreads":{"totalCount":0,"pageInfo":{"hasNextPage":false},"nodes":[]}}}}}' ;;
    *jobs/123/logs) printf '%s\n' 'FAIL: fixture-test' ;;
    *jobs/123) printf '%s\n' '{"id":123,"html_url":"https://github.com/example/project/actions/runs/100/job/123","name":"CI","conclusion":"failure"}' ;;
    */files*) printf '%s\n' '[[{"filename":"source.go","status":"added","additions":1,"patch":"@@ -0,0 +1 @@\n+package example"}]]' ;;
    *) exit 1 ;;
  esac
  ;;
*) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(fakeGH), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HUFU_WORKSPACE", workspace)
	program, err := golangruntime.Prepare("..", "./evidence")
	if err != nil {
		t.Fatal(err)
	}
	for action, wanted := range map[string]string{
		operationReview: "+package example", operationSummary: "Author-provided description",
		operationCI: "FAIL: fixture-test", operationReadiness: "Review threads: 0 read out of 0",
	} {
		t.Run(action, func(t *testing.T) {
			payload := []byte(`{"type":"fetch_github_pr","payload":"{\"target\":{\"action\":\"ACTION\",\"repository\":\"example/project\",\"number\":53}}"}`)
			payload = []byte(strings.ReplaceAll(string(payload), "ACTION", action))
			child, err := golangruntime.Execute(t.Context(), "", program, payload, os.Environ(), 1<<20, 16<<10)
			if err != nil {
				t.Fatalf("execute embedded provider: %v: %s", err, child.Stderr)
			}
			wantArtifacts := 2
			if action == operationReview {
				wantArtifacts++ // The verifier also receives the frozen patches.
			}
			var published result
			if err := json.Unmarshal(child.Stdout, &published); err != nil || len(published.Artifacts) != wantArtifacts {
				t.Fatalf("publication: %s, %v", child.Stdout, err)
			}
			if action == operationReview {
				changes := assertFrozenChangesArtifact(t, workspace, published)
				if len(changes.Files) != 1 || changes.Files[0].Path != "source.go" || !strings.Contains(changes.Files[0].Patch, wanted) {
					t.Fatalf("embedded adapter did not freeze the complete patch: %+v", changes)
				}
			}
			evidence, manifest := published.Artifacts[0], published.Artifacts[1]
			raw, err := os.ReadFile(filepath.Join(workspace, manifest.Path))
			if err != nil || !strings.Contains(string(raw), evidence.ID) ||
				!strings.Contains(string(raw), `"required_reads":[`) {
				t.Fatalf("workset did not bind the evidence: %s, %v", raw, err)
			}
			data, err := os.ReadFile(filepath.Join(workspace, evidence.Path))
			if err != nil || !strings.Contains(string(data), wanted) {
				t.Fatalf("embedded adapter evidence lacks %q: %s, %v", wanted, data, err)
			}
		})
	}
}

func TestResolveRejectsInvalidSelectors(t *testing.T) {
	for _, candidate := range []string{
		`{"action":"merge","repository":"kjelly/hufu","number":53}`,
		`{"action":"review","repository":"kjelly/hufu","number":53,"unexpected":true}`,
		`{"action":"review","repository":"evil.example/kjelly/hufu","number":53}`,
		`{"action":"review","repository":"kjelly/..","number":53}`,
		`{"action":"review","repository":"--help/hufu","number":53}`,
		`{"action":"review","repository":"kjelly/hufu","number":0}`,
		`{"action":"review","repository":"kjelly/hufu","number":53,"search_terms":["build"]}`,
		`{"action":"review","repository":"kjelly/hufu","search_terms":["repo:other/project"]}`,
	} {
		got := resolve(t.Context(), request{
			InputName: "pr.target", ResolverID: "github-pr-v3", CandidateValue: json.RawMessage(candidate),
		}, func(context.Context, string, []string) ([]byte, error) {
			t.Fatal("invalid selector reached GitHub")
			return nil, nil
		})
		if got.Status != "invalid" {
			t.Errorf("resolve(%s) = %+v", candidate, got)
		}
	}
}

func TestReviewMasksCredentialsBeforePublishingEvidence(t *testing.T) {
	const patchToken = "gho_" + "abcdefghijklmnopqrstuvwx0123456789ABCDEF"
	file := changedFile{Path: "file.txt", Status: "modified", Additions: 1, Patch: "@@ -0,0 +1 @@\n+" + patchToken}
	privateKey := changedFile{
		Path: "key.txt", Status: "added", Additions: 3,
		Patch: "@@ -0,0 +1,3 @@\n+-----BEGIN PRIVATE KEY-----\n+fixture-private-material\n+-----END PRIVATE KEY-----",
	}
	scope := prScope{Requested: target{Action: operationReview}, ChangedFiles: 2}
	header, diff, changes, err := prepareReviewEvidence(&scope, pullRequest{Title: "URL https://example:fixture-pass@example.test/", Body: `{"api_key":"fixture-body-secret"}`}, [][]changedFile{{file, privateKey}})
	if err != nil {
		t.Fatal(err)
	}
	workspace := t.TempDir()
	got, err := writeReviewEvidence(workspace, scope, string(header), diff, changes, nil)
	if err != nil {
		t.Fatal(err)
	}
	artifact := got.Artifacts[0]
	contents, err := os.ReadFile(filepath.Join(workspace, artifact.Path))
	if err != nil {
		t.Fatal(err)
	}
	for _, hidden := range []string{patchToken, "fixture-pass", "fixture-body-secret", "fixture-private-material"} {
		if strings.Contains(string(contents), hidden) {
			t.Fatal("published evidence contains a recognizable credential")
		}
	}
	if !strings.Contains(string(contents), "@@ -0,0 +1 @@\n+[REDACTED]") || !strings.Contains(string(contents), "Patch unavailable.") {
		t.Fatalf("patch coordinates or omission marker missing: %s", contents)
	}
	finalScope := got.Outputs["scope"].(prScope)
	if len(finalScope.UnavailableFiles) != 1 || finalScope.UnavailableFiles[0] != privateKey.Path || len(finalScope.Gaps) == 0 {
		t.Fatalf("redaction gap was not recorded: %+v", finalScope)
	}
}

func TestCompletePatch(t *testing.T) {
	for _, tc := range []struct {
		name string
		file changedFile
		want bool
	}{
		{"complete hunk", changedFile{Additions: 1, Deletions: 1, Patch: "@@ -1,2 +1,2 @@\n-old\n+new\n context"}, true},
		{"truncated context", changedFile{Additions: 1, Deletions: 1, Patch: "@@ -1,2 +1,2 @@\n-old\n+new"}, false},
		{"rename without a patch", changedFile{Status: "renamed"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if completePatch(tc.file) != tc.want {
				t.Fatalf("completePatch = %t, want %t", !tc.want, tc.want)
			}
		})
	}
}

func TestResolveReportLanguage(t *testing.T) {
	for _, tc := range []struct {
		name, candidate, explicit, status, value string
	}{
		{name: "semantic candidate", candidate: `"zh-TW"`, explicit: "null", status: "matched", value: `"zh-TW"`},
		{name: "explicit value", candidate: "null", explicit: `"ja"`, status: "matched", value: `"ja"`},
		{name: "default", candidate: "null", explicit: "null", status: "no_match"},
		{name: "invalid tag", candidate: `"not a language"`, status: "invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveReportLanguage(request{CandidateValue: json.RawMessage(tc.candidate), ExplicitValue: json.RawMessage(tc.explicit)})
			if got.Status != tc.status || string(got.Value) != tc.value {
				t.Fatalf("language resolution = %s/%s, want %s/%s", got.Status, got.Value, tc.status, tc.value)
			}
		})
	}
}

func TestFetchPullRequestEvidence(t *testing.T) {
	pr := target{Action: operationReview, Repository: "example/project", Number: 53, ResponseLanguage: "zh-TW"}
	metadata := pullRequest{
		Number: 53, URL: "https://github.com/example/project/pull/53",
		BaseSHA: strings.Repeat("a", 40), HeadSHA: strings.Repeat("b", 40),
		ChangedFiles: 2, State: "OPEN",
		Checks: []githubCheck{{Name: "lint", Conclusion: "SUCCESS"}, {Name: "tests", Status: "IN_PROGRESS"}},
	}
	files := `[[{"filename":"a.go","status":"modified","additions":1,"deletions":1,"patch":"@@ -1 +1 @@\n-old\n+new"}],[{"filename":"truncated.go","status":"modified","additions":2,"deletions":0,"patch":"@@ -0,0 +1,2 @@\n+only one"}]]`
	overLimit := make([]changedFile, maxFiles+1)
	for i := range overLimit {
		overLimit[i].Path = fmt.Sprintf("file-%d.go", i)
	}
	overLimitPages, err := json.Marshal([][]changedFile{overLimit})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, filePages, movedRef, wantErr string
	}{
		{name: "multiple pages and incomplete patch", filePages: files},
		{name: "head moved", filePages: files, movedRef: "head", wantErr: "changed during"},
		{name: "base moved", filePages: files, movedRef: "base", wantErr: "changed during"},
		{name: "incomplete inventory", filePages: `[[]]`, wantErr: "delivered 0"},
		{name: "duplicate path", filePages: `[[{"filename":"a.go"}],[{"filename":"a.go"}]]`, wantErr: `duplicate PR file path "a.go"`},
		{name: "missing path", filePages: `[[{}]]`, wantErr: "without a path"},
		{name: "listing exceeds file limit", filePages: string(overLimitPages), wantErr: "allowed PR files"},
		{name: "malformed pages", filePages: `{"files":[]}`, wantErr: "invalid PR file pages"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := t.TempDir()
			calls := 0
			runner := func(_ context.Context, dir string, args []string) ([]byte, error) {
				t.Helper()
				calls++
				if dir != workspace {
					t.Fatalf("command ran in %q, want action workspace", dir)
				}
				if calls == 2 {
					want := []string{"api", "--hostname", "github.com", "--method", "GET", "--paginate", "--slurp", "repos/example/project/pulls/53/files?per_page=100"}
					if !reflect.DeepEqual(args, want) {
						t.Fatalf("files command = %q, want %q", args, want)
					}
					return []byte(tc.filePages), nil
				}
				if calls > 3 || !reflect.DeepEqual(args[:5], []string{"pr", "view", "53", "--repo", "github.com/example/project"}) {
					t.Fatalf("unexpected metadata command %q", args)
				}
				observed := metadata
				if calls == 3 && tc.movedRef == "head" {
					observed.HeadSHA = strings.Repeat("c", 40)
				}
				if calls == 3 && tc.movedRef == "base" {
					observed.BaseSHA = strings.Repeat("c", 40)
				}
				return json.Marshal(observed)
			}
			got, err := fetchPR(t.Context(), pr, workspace, runner, nil, "en", false)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected %q, got %v", tc.wantErr, err)
				}
				entries, readErr := os.ReadDir(workspace)
				if readErr != nil || len(entries) != 0 {
					t.Fatalf("failed acquisition published evidence: %v, %v", entries, readErr)
				}
				return
			}
			if err != nil || calls != 3 || len(got.Artifacts) != 3 {
				t.Fatalf("fetch = %+v, %v, calls=%d", got, err, calls)
			}
			scope, ok := got.Outputs["scope"].(prScope)
			if !ok || scope.Requested != pr || scope.HeadSHA != metadata.HeadSHA ||
				scope.RequestedLanguage != "en" || scope.ResponseLanguage != "zh-TW" ||
				!reflect.DeepEqual(scope.UnavailableFiles, []string{"truncated.go"}) ||
				scope.Checks != (checkCounts{Passed: 1, Pending: 1}) {
				t.Fatalf("incorrect frozen scope: %+v", scope)
			}
			changes := assertFrozenChangesArtifact(t, workspace, got)
			if changes.BaseSHA != scope.BaseSHA || changes.HeadSHA != scope.HeadSHA ||
				len(changes.Files) != 2 || changes.Files[0].Path != "a.go" || changes.Files[0].PatchGap != "" ||
				changes.Files[1] != (changedFile{Path: "truncated.go", Status: "modified", PatchGap: gapGitHubPatch}) {
				t.Fatalf("frozen changes included incomplete patches, lost a gap reason or lost snapshot identity: %+v", changes)
			}
			ref := got.Artifacts[0]
			data, err := os.ReadFile(filepath.Join(workspace, ref.Path))
			sum := sha256.Sum256(data)
			if err != nil || ref.Kind != "github_pr_evidence" || ref.Bytes != len(data) ||
				ref.SHA256 != hex.EncodeToString(sum[:]) || !strings.Contains(string(data), "\n[old 1] -old\n[new 1] +new\n") ||
				!strings.Contains(string(data), "Response language: zh-TW") ||
				strings.Contains(string(data), "+only one") {
				t.Fatalf("bad evidence artifact: %+v, %v\n%s", ref, err, data)
			}
		})
	}
}

func assertFrozenChangesArtifact(t *testing.T, workspace string, published result) frozenChanges {
	t.Helper()
	ref := published.Artifacts[2]
	bound, err := json.Marshal(published.Outputs["frozen_changes"])
	if err != nil {
		t.Fatal(err)
	}
	var boundRef artifact
	if err := json.Unmarshal(bound, &boundRef); err != nil || ref != boundRef || ref.Kind != frozenChangesKind {
		t.Fatalf("frozen changes are not bound to the published artifact: %+v, %v", boundRef, err)
	}
	data, err := os.ReadFile(filepath.Join(workspace, ref.Path))
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(data)
	if len(data) != ref.Bytes || hex.EncodeToString(digest[:]) != ref.SHA256 {
		t.Fatalf("frozen changes do not match their artifact identity: %+v", ref)
	}
	var changes frozenChanges
	if err := json.Unmarshal(data, &changes); err != nil {
		t.Fatal(err)
	}
	return changes
}

func TestReviewPublishesEvidenceWhenPatchExceedsBudget(t *testing.T) {
	pr := target{Action: operationReview, Repository: "example/project", Number: 53}
	metadata := pullRequest{
		Number: 53, URL: "https://github.com/example/project/pull/53",
		BaseSHA: strings.Repeat("a", 40), HeadSHA: strings.Repeat("b", 40), ChangedFiles: 3, State: "OPEN",
		Body:   strings.Repeat("description\n", maxDescriptionBytes/12+1),
		Checks: []githubCheck{{Status: "COMPLETED", Conclusion: "SUCCESS", Name: strings.Repeat("x", maxCheckDetail)}},
	}
	files := [][]changedFile{{
		{Path: "big.json", Status: "added", Additions: 1, Patch: "@@ -0,0 +1 @@\n+" + strings.Repeat("large", maxEvidenceBytes/5)},
		{Path: "small.go", Status: "added", Additions: 1, Patch: "@@ -0,0 +1 @@\n+package example"},
		{Path: "binary.dat", Status: "modified"},
	}}
	run := func(_ context.Context, _ string, args []string) ([]byte, error) {
		if args[0] == "api" {
			return json.Marshal(files)
		}
		return json.Marshal(metadata)
	}
	workspace := t.TempDir()
	got, err := fetchPR(t.Context(), pr, workspace, run, nil, "", false)
	if err != nil {
		t.Fatal(err)
	}
	scope := got.Outputs["scope"].(prScope)
	if !reflect.DeepEqual(scope.UnavailableFiles, []string{"big.json", "binary.dat"}) || len(scope.Gaps) != 4 || scope.Checks != (checkCounts{Passed: 1}) {
		t.Fatalf("unexpected evidence gaps: %+v", scope)
	}
	data, err := os.ReadFile(filepath.Join(workspace, got.Artifacts[0].Path))
	if err != nil || len(data) > maxEvidenceBytes || !strings.Contains(string(data), `File "big.json"`) ||
		!strings.Contains(string(data), `File "binary.dat"`) || !strings.Contains(string(data), "+package example") ||
		!strings.Contains(string(data), "Recorded GitHub checks: 1 passed, 0 failed, 0 pending, 0 other") ||
		strings.Contains(string(data), "largelargelarge") {
		t.Fatalf("bounded review evidence = %d bytes, read error = %v", len(data), err)
	}
}

func TestReviewModelSelection(t *testing.T) {
	for _, test := range []struct {
		name   string
		action string
		models []string
		want   []string
		valid  bool
	}{
		{name: "default", action: operationReview, valid: true},
		{name: "two targets", action: operationReview, models: []string{"LOCAL/a", "ollama/b"}, want: []string{"ollama/a", "ollama/b"}, valid: true},
		{name: "one target", action: operationReview, models: []string{"ollama/a"}},
		{name: "alias duplicate", action: operationReview, models: []string{"local/a", "ollama/a"}},
		{name: "ollama case variant", action: operationReview, models: []string{"ollama/Primary", "ollama/primary"}},
		{name: "alias case variant", action: operationReview, models: []string{"LOCAL/Qwen3:8B", "ollama/qwen3:8b"}},
		{name: "ollama default tag", action: operationReview, models: []string{"ollama/qwen3", "ollama/qwen3:latest"}},
		{name: "ollama default namespace", action: operationReview, models: []string{"ollama/library/qwen3", "ollama/Registry.Ollama.AI/library/qwen3:latest"}},
		{name: "ollama explicit local source", action: operationReview, models: []string{"ollama/qwen3", "ollama/qwen3:local"}},
		{name: "ollama local source with tag", action: operationReview, models: []string{"local/qwen3:8b:LOCAL", "ollama/qwen3:8b"}},
		{name: "ollama cloud source", action: operationReview, models: []string{"ollama/gpt-oss:120b:cloud", "ollama/gpt-oss:120b"}},
		{name: "ollama legacy cloud tag", action: operationReview, models: []string{"ollama/gpt-oss:120b-cloud", "ollama/gpt-oss:120b:local"}},
		{name: "ollama protocol scheme", action: operationReview, models: []string{"ollama/qwen3", "ollama/https://registry.ollama.ai/library/qwen3:latest"}},
		{name: "ollama canonical host", action: operationReview, models: []string{"ollama/http://Ollama.com/library/qwen3", "ollama/qwen3:latest"}},
		{name: "ollama conflicting sources", action: operationReview, models: []string{"ollama/qwen3:cloud:local", "ollama/llama3"}},
		{name: "ollama digest reference", action: operationReview, models: []string{"ollama/sha256-0123456789ab", "ollama/llama3"}},
		{name: "ollama qualified digest", action: operationReview, models: []string{"ollama/library/sha256-" + strings.Repeat("ab", 32) + ":latest", "ollama/llama3"}},
		{name: "ollama canonical host digest", action: operationReview, models: []string{"ollama/https://Ollama.com/Library/" + strings.Repeat("AB", 32) + ":LATEST", "ollama/llama3"}},
		{name: "ollama digest prefix", action: operationReview, models: []string{"ollama/0123456789ab:local", "ollama/llama3"}},
		{name: "ollama runner digest", action: operationReview, models: []string{"ollama/llama.cpp:sha256-0123456789ab", "ollama/llama3"}},
		{name: "ollama name digest", action: operationReview, models: []string{"ollama/qwen3@sha256:0123456789ab", "ollama/llama3"}},
		{name: "ollama invalid namespace", action: operationReview, models: []string{"ollama/team.x/qwen3", "ollama/llama3"}},
		{name: "ollama empty tag", action: operationReview, models: []string{"ollama/qwen3:", "ollama/llama3"}},
		{name: "distinct ollama sources and tags", action: operationReview, models: []string{"ollama/qwen3:8b:local", "ollama/qwen3:14b-cloud"}, want: []string{"ollama/qwen3:8b:local", "ollama/qwen3:14b-cloud"}, valid: true},
		{name: "hex-named model with explicit tag", action: operationReview, models: []string{"ollama/0123456789ab:q4", "ollama/team/0123456789ab"}, want: []string{"ollama/0123456789ab:q4", "ollama/team/0123456789ab"}, valid: true},
		{name: "distinct ollama hosts", action: operationReview, models: []string{"ollama/qwen3", "ollama/https://mirror.example:5000/library/qwen3"}, want: []string{"ollama/qwen3", "ollama/https://mirror.example:5000/library/qwen3"}, valid: true},
		{name: "distinct ollama tags", action: operationReview, models: []string{"ollama/qwen3:8b", "ollama/Qwen3:14b"}, want: []string{"ollama/qwen3:8b", "ollama/Qwen3:14b"}, valid: true},
		{name: "distinct ollama namespaces", action: operationReview, models: []string{"ollama/qwen3", "ollama/team/qwen3"}, want: []string{"ollama/qwen3", "ollama/team/qwen3"}, valid: true},
		{name: "case-sensitive provider", action: operationReview, models: []string{"openrouter/Primary", "openrouter/primary"}, want: []string{"openrouter/Primary", "openrouter/primary"}, valid: true},
		{name: "provider exact duplicate", action: operationReview, models: []string{"openrouter/primary", "OpenRouter/primary"}},
		{name: "bare model", action: operationReview, models: []string{"a", "ollama/b"}},
		{name: "summarize", action: operationSummary, models: []string{"ollama/a", "ollama/b"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := reviewModelTargets(test.action, test.models)
			if (err == nil) != test.valid || !reflect.DeepEqual(got, test.want) {
				t.Fatalf("reviewModelTargets(%s, %v) = %v, %v", test.action, test.models, got, err)
			}
		})
	}
}

func TestSameReviewModelRejectedBeforeEvidence(t *testing.T) {
	digest := strings.Repeat("0123456789abcdef", 4)
	for _, test := range []struct {
		name   string
		models []string
		want   []string
	}{
		{name: "case and alias", models: []string{"local/Primary", "ollama/primary"}, want: []string{`"local/Primary"`, `"ollama/primary"`}},
		{
			name:   "default-qualified digests",
			models: []string{"ollama/library/sha256-" + digest + ":latest", "ollama/ollama.com/library/" + digest + ":latest"},
			want:   []string{`"library/sha256-` + digest + `:latest"`, "digest reference"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			pr := target{Action: operationReview, Repository: "example/project", Number: 53}
			runner := func(context.Context, string, []string) ([]byte, error) {
				t.Fatal("PR evidence was requested for review models that cannot be told apart")
				return nil, nil
			}
			_, err := fetchPR(t.Context(), pr, t.TempDir(), runner, test.models, "en", false)
			for _, want := range test.want {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("fetchPR error = %v, want it to contain %s", err, want)
				}
			}
		})
	}
}
