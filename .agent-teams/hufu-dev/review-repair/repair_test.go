package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReviewRepairResolverPreservesLocalAndRejectsInvalidTargets(t *testing.T) {
	for _, tc := range []struct {
		name   string
		input  request
		status string
	}{
		{"ordinary", request{CandidateValue: []byte(`{"operation":"local_development"}`)}, "matched"},
		{"preview", request{Preview: true}, "no_match"},
		{"ambiguous", request{CandidateValue: []byte("null")}, "invalid"},
		{"missing ID", request{CandidateValue: []byte(`{"operation":"repair_review"}`)}, "invalid"},
		{"wrong repo", request{CandidateValue: []byte(`{"operation":"repair_review","repository":"other/repo","number":17}`)}, "invalid"},
		{"operator-assigned evidence", request{ExplicitValue: []byte(`{"operation":"repair_review","repository":"kjelly/hufu","number":17,"feedback":[]}`)}, "invalid"},
		{"network disabled", request{NoNet: true, CandidateValue: []byte(`{"operation":"repair_review","number":17}`)}, "invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// No GitHub client should run for these requests.
			t.Setenv("PATH", t.TempDir())
			result := resolveReviewFixture(t, tc.input)
			if result.Status != tc.status ||
				(result.Value != nil && result.Value.Operation != localOperation) {
				t.Fatalf("lookup = %#v", result)
			}
		})
	}
}

func TestReviewRepairResolverBindsCheckoutAndAllFeedback(t *testing.T) {
	ctx := t.Context()
	project, bin := t.TempDir(), t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		output, err := command(ctx, project, nil, "git", args...)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(output))
	}
	git("init", "--quiet", "--template=")
	git("-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "--quiet", "-m", "PR")
	head := git("rev-parse", "HEAD")
	base := strings.Repeat("b", 40)
	identity := fmt.Sprintf(`{"number":17,"url":"https://github.com/kjelly/hufu/pull/17","baseRefOid":%q,"headRefOid":%q,"state":"OPEN","isCrossRepository":false,"headRepository":{"id":"R_hufu","name":"hufu"},"headRepositoryOwner":{"id":"U_kjelly","login":"kjelly"}}`, base, head)
	t.Setenv("HUFU_REPOSITORY", project)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("REVISION", identity)
	gh := `#!/bin/sh
set -eu
case "$1 $2" in
  "pr view")
    test "$3 $4 $5" = "17 --repo github.com/kjelly/hufu"
    test "$6 $7" = "--json number,url,baseRefOid,headRefOid,state,isCrossRepository,headRepository,headRepositoryOwner"
    printf '%s' "$REVISION" ;;
  "api graphql")
    if [ "${FIXTURE-empty}" = empty ]; then
      printf '%s' '{"data":{"repository":{"pullRequest":{"reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[]}}}}}'
      exit 0
    fi
    case "${FIXTURE-}" in
      missing_page) printf '%s' '{"data":{"repository":{"pullRequest":{"reviewThreads":{"pageInfo":{},"nodes":[]}}}}}'; exit 0 ;;
      missing_comment_page) printf '%s' '{"data":{"repository":{"pullRequest":{"reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[{"id":"T1","path":"code.go","comments":{"nodes":[{"id":"C1","url":"https://github.com/1","body":"text"}]}}]}}}}}'; exit 0 ;;
    esac
    case "$*" in
      *cursor=more) printf '%s' '{"data":{"repository":{"pullRequest":{"reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[{"id":"T2","path":"code.go","isOutdated":true,"comments":{"pageInfo":{"hasNextPage":false},"nodes":[{"id":"C2","url":"https://github.com/2","body":"old report"}]}}]}}}}}' ;;
      *) printf '%s' '{"data":{"repository":{"pullRequest":{"reviewThreads":{"pageInfo":{"hasNextPage":true,"endCursor":"more"},"nodes":[{"id":"T0","isResolved":true},{"id":"T1","path":"code.go","line":1,"comments":{"pageInfo":{"hasNextPage":false},"nodes":[{"id":"C1","url":"https://github.com/1","body":"literal #canary @other-team"},{"id":"reply","url":"https://github.com/reply","body":"reply ghp_0123456789abcdefghijklmnopqrstuvwxyz"}]}}]}}}}}' ;;
    esac ;;
  "api --hostname")
    test "$3 $4 $5 $6" = "github.com --paginate --slurp repos/kjelly/hufu/pulls/17/reviews?per_page=100"
    if [ "${FIXTURE-empty}" = empty ]; then
      printf '%s' '[[]]'
    else
      printf '%s' '[[{"node_id":"P1","html_url":"https://github.com/pending","body":"draft","state":"PENDING"}],[{"node_id":"R1","html_url":"https://github.com/review","body":"summary","state":"CHANGES_REQUESTED"}]]'
    fi ;;
  *) exit 9 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(gh), 0700); err != nil {
		t.Fatal(err)
	}
	input := request{CandidateValue: []byte(`{"operation":"repair_review","repository":"KJelly/Hufu","number":17}`)}
	t.Setenv("FIXTURE", "normal")
	result := resolveReviewFixture(t, input)
	if result.Status != "matched" || result.Value.Head != head || result.Value.Base != base || result.Value.Feedback == nil {
		t.Fatalf("lookup = %#v", result)
	}
	items := *result.Value.Feedback
	if len(items) != 3 || items[0].ID != "T1" || len(items[0].Comments) != 2 ||
		items[0].Comments[0].Body != "literal #canary @other-team" || items[0].Comments[1].Body != "reply [REDACTED]" ||
		!items[1].Outdated || items[2].ID != "R1" {
		t.Fatalf("feedback = %#v", items)
	}
	t.Setenv("REVISION", strings.Replace(identity, `"login":"kjelly"`, `"login":"another-owner"`, 1))
	result = resolveReviewFixture(t, input)
	if result.Status != "invalid" || !strings.Contains(result.Diagnostic, "open PR with a branch in") {
		t.Fatalf("mismatched head repository owner was accepted: %#v", result)
	}
	t.Setenv("REVISION", identity)
	for _, fixture := range []string{"missing_page", "missing_comment_page"} {
		t.Setenv("FIXTURE", fixture)
		result = resolveReviewFixture(t, input)
		if result.Status != "invalid" || !strings.Contains(result.Diagnostic, "complete") {
			t.Fatalf("incomplete pagination %s lookup = %#v", fixture, result)
		}
	}
	t.Setenv("FIXTURE", "empty")
	result = resolveReviewFixture(t, input)
	if result.Status != "matched" || result.Value.Feedback == nil || len(*result.Value.Feedback) != 0 {
		t.Fatalf("empty lookup = %#v", result)
	}
	subdir := filepath.Join(project, "subdir")
	if err := os.Mkdir(subdir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HUFU_REPOSITORY", subdir)
	t.Setenv("FIXTURE", "missing_page")
	result = resolveReviewFixture(t, input)
	if result.Status != "invalid" || !strings.Contains(result.Diagnostic, "worktree root") {
		t.Fatalf("subdirectory reached review collection: %#v", result)
	}
	t.Setenv("HUFU_REPOSITORY", project)
	t.Setenv("FIXTURE", "empty")
	git("-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "--quiet", "-m", "switched")
	result = resolveReviewFixture(t, input)
	if result.Status != "invalid" || !strings.Contains(result.Diagnostic, "checkout") {
		t.Fatalf("mismatched lookup = %#v", result)
	}
}

func resolveReviewFixture(t *testing.T, req request) lookupResult {
	t.Helper()
	req.Type = "resolve_run_input"
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if err := Run(t.Context(), bytes.NewReader(raw), &output); err != nil {
		t.Fatal(err)
	}
	var result lookupResult
	if err := json.Unmarshal(output.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return result
}
