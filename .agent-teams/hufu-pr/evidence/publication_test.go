package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
)

func TestPublishReviewRoutesByCurrentPRState(t *testing.T) {
	t.Parallel()
	const repository = "octo/project"
	const prURL = "https://github.com/" + repository + "/pull/42"
	const issueURL = "https://github.com/" + repository + "/issues/99"
	const commentURL = prURL + "#issuecomment-1234"
	const issues = "repos/" + repository + "/issues"
	const comments = issues + "/42/comments"
	const issueList = issues + "?state=all&per_page=100&creator=fixture"
	const commentList = comments + "?per_page=100"
	for _, tc := range []struct {
		name, state, finalState, existing, kind, url, method, endpoint string
		wantLookups                                                    []string
		stale, writeFails                                              bool
	}{
		{name: "open PR adds comment", state: "OPEN", kind: "pr_comment", url: commentURL, method: "POST", endpoint: comments, wantLookups: []string{commentList}},
		{name: "closed unmerged PR updates comment", state: "CLOSED", existing: "pr_comment", kind: "pr_comment", url: commentURL, method: "PATCH", endpoint: issues + "/comments/1234", wantLookups: []string{commentList}},
		{name: "merged PR opens issue", state: "MERGED", kind: "issue", url: issueURL, method: "POST", endpoint: issues, wantLookups: []string{issueList}},
		{name: "merged PR reuses issue", state: "MERGED", existing: "issue", kind: "issue", url: issueURL, method: "PATCH", endpoint: issues + "/99", wantLookups: []string{issueList}},
		{name: "PR merges while looking up its comment", state: "OPEN", finalState: "MERGED", kind: "issue", url: issueURL, method: "POST", endpoint: issues, wantLookups: []string{commentList, issueList}},
		{name: "head changes before write", state: "OPEN", stale: true, wantLookups: []string{commentList}},
		{name: "write error has no retry", state: "OPEN", kind: "pr_comment", url: commentURL, method: "POST", endpoint: comments, wantLookups: []string{commentList}, writeFails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			scope := prScope{Requested: target{Action: operationReview, Repository: repository, Number: 42}, URL: prURL,
				HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40)}
			var writes, stateReads int
			var lookups []string
			run := func(_ context.Context, _ string, args []string, stdin io.Reader) ([]byte, error) {
				endpoint := args[len(args)-1]
				if args[0] == "pr" {
					stateReads++
					state, head, base := tc.state, scope.HeadSHA, scope.BaseSHA
					if stateReads > 1 && tc.finalState != "" {
						state = tc.finalState
					}
					if stateReads > 1 && tc.stale {
						head = strings.Repeat("c", 40)
					}
					if state == "MERGED" {
						base = strings.Repeat("d", 40)
					}
					return json.Marshal(pullRequest{Number: 42, URL: prURL, BaseSHA: base, HeadSHA: head, State: state})
				}
				if endpoint == "user" {
					return []byte(`{"login":"fixture"}`), nil
				}
				if stdin == nil {
					lookups = append(lookups, endpoint)
					if !strings.Contains(strings.Join(args, " "), `select(.user.login == "fixture"`) || !slices.Contains(args, "--paginate") {
						t.Fatalf("lookup did not restrict match to caller and read all pages: %v", args)
					}
					switch tc.existing {
					case "pr_comment":
						return json.Marshal(githubPublication{ID: 1234, URL: commentURL})
					case "issue":
						return json.Marshal(githubPublication{ID: 1234, Number: 99, URL: issueURL})
					default:
						return nil, nil
					}
				}
				writes++
				if args[4] != tc.method || endpoint != tc.endpoint {
					t.Fatalf("write = %v, want %s %s", args, tc.method, tc.endpoint)
				}
				var payload map[string]string
				if err := json.NewDecoder(stdin).Decode(&payload); err != nil {
					t.Fatal(err)
				}
				if payload["body"] != "<!-- hufu-pr-review:42 -->\n\nReviewed behavior." {
					t.Fatalf("wrong publication body: %q", payload["body"])
				}
				if wantTitle := tc.kind == "issue" && tc.method == "POST"; wantTitle != (payload["title"] == "Code review follow-up for PR #42") {
					t.Fatalf("unexpected issue title: %q", payload["title"])
				}
				if tc.writeFails {
					return nil, errors.New("test GitHub write failed")
				}
				return json.Marshal(githubPublication{ID: 1234, Number: 99, URL: tc.url})
			}
			got, err := publishReview(t.Context(), scope, "Reviewed behavior.", t.TempDir(), run)
			if !slices.Equal(lookups, tc.wantLookups) {
				t.Fatalf("lookups = %v, want %v", lookups, tc.wantLookups)
			}
			if tc.stale {
				if err == nil || writes != 0 {
					t.Fatalf("stale publication = %+v, %v, writes = %d", got, err, writes)
				}
				return
			}
			if tc.writeFails {
				if err == nil || got.Published || writes != 1 {
					t.Fatalf("failed publication = %+v, %v, writes = %d", got, err, writes)
				}
				return
			}
			want := publication{Published: true, Kind: tc.kind, URL: tc.url}
			if err != nil || writes != 1 || got != want {
				t.Fatalf("publication = %+v, %v, writes = %d, want %+v", got, err, writes, want)
			}
		})
	}
}

func TestRenderPublishedReviewPreservesFindings(t *testing.T) {
	t.Parallel()
	var first reviewReport
	if err := json.Unmarshal([]byte(`{"report":"Observed behavior.","findings":[{"path":"old.go","line":12,"side":"old","severity":"warning","summary":"Missing fallback","detail":"Empty input skips the fallback.","evidence":["patch:old.go"]}],"limitations":["No logs"]}`), &first); err != nil {
		t.Fatal(err)
	}
	scope := prScope{URL: "https://github.com/octo/project/pull/42", BaseSHA: strings.Repeat("b", 40), HeadSHA: strings.Repeat("a", 40)}
	models := []string{"ollama/first", "ollama/second"}
	got := renderReview(scope, models, map[string]reviewReport{models[0]: first, models[1]: {Report: "Reviewed another path."}})
	for _, text := range []string{scope.URL, scope.HeadSHA, scope.BaseSHA, "### ollama/first", "### ollama/second", "old.go:12 (old)", "Empty input skips the fallback.", "patch:old.go", "No logs", "Reviewed another path."} {
		if !strings.Contains(got, text) {
			t.Errorf("published review missing %q", text)
		}
	}
}
