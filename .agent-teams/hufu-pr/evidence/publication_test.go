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
		lookupResponse, wantLookupError                                string
		stale, writeFails                                              bool
	}{
		{name: "open PR adds comment", state: "OPEN", kind: "pr_comment", url: commentURL, method: "POST", endpoint: comments, wantLookups: []string{commentList}},
		{name: "closed unmerged PR updates comment", state: "CLOSED", existing: "pr_comment", kind: "pr_comment", url: commentURL, method: "PATCH", endpoint: issues + "/comments/1234", wantLookups: []string{commentList}},
		{name: "merged PR opens issue", state: "MERGED", kind: "issue", url: issueURL, method: "POST", endpoint: issues, wantLookups: []string{issueList}},
		{name: "merged PR reuses issue", state: "MERGED", existing: "issue", kind: "issue", url: issueURL, method: "PATCH", endpoint: issues + "/99", wantLookups: []string{issueList}},
		{name: "merged PR finds multiple issues", state: "MERGED", wantLookups: []string{issueList}, lookupResponse: "{\"id\":1234,\"number\":99}\n{\"id\":1235,\"number\":100}\n", wantLookupError: "multiple existing"},
		{name: "merged PR receives invalid issue", state: "MERGED", wantLookups: []string{issueList}, lookupResponse: "{\"id\":1234,\"number\":99}\n{\"id\":1235}\n", wantLookupError: "invalid existing"},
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
					if tc.lookupResponse != "" {
						return []byte(tc.lookupResponse), nil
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
			if tc.wantLookupError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantLookupError) || writes != 0 {
					t.Fatalf("lookup rejection = %v, writes = %d, want %q and zero writes", err, writes, tc.wantLookupError)
				}
				return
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
	passes := []reviewPass{{model: models[0]}, {model: models[1]}}
	got := renderReview(scope, passes, map[reviewPass]reviewReport{passes[0]: first, passes[1]: {Report: "Reviewed another path."}})
	for _, text := range []string{scope.URL, scope.HeadSHA, scope.BaseSHA, "### ollama/first", "### ollama/second", "old.go:12 (old)", "Empty input skips the fallback.", "patch:old.go", "No logs", "Reviewed another path."} {
		if !strings.Contains(got, text) {
			t.Errorf("published review missing %q", text)
		}
	}
}

// reviewSources builds a verified fetch-pr source and one verified analyze-pr
// source per review model for the same PR snapshot.
func reviewSources(t *testing.T, pr target, models []string, parts int) []publicationSource {
	t.Helper()
	scope := prScope{EvidenceParts: parts, Requested: pr, RequestedHash: "request-hash", ReviewModels: models, ReviewModelsHash: "models-hash", PublishReview: true, PublishHash: canonicalBoolHash(true), Satisfied: true,
		URL: "https://github.com/octo/project/pull/42", BaseSHA: strings.Repeat("b", 40), HeadSHA: strings.Repeat("a", 40)}
	fetch := publicationSource{ContractID: "fetch-pr", VerifiedOutputs: true}
	fetch.Result.Outputs.Scope = scope
	sources := []publicationSource{fetch}
	bindings := models
	if len(bindings) == 0 {
		bindings = []string{""}
	}
	for part := range parts {
		for _, model := range bindings {
			source := publicationSource{ContractID: "analyze-pr", VerifiedOutputs: true, VerifiedResult: true}
			source.Workset = &struct {
				ID       string            `json:"workset_id"`
				Bindings map[string]string `json:"bindings"`
			}{ID: "workset", Bindings: map[string]string{"review_model": model, "evidence_part": evidencePartBinding(part+1, parts)}}
			rawReport, err := json.Marshal(reviewReport{Scope: scope, Status: "delivered", Report: "Report from " + model})
			if err != nil {
				t.Fatal(err)
			}
			source.Result.Payload.Value = rawReport
			sources = append(sources, source)
		}
	}
	finish := publicationSource{ContractID: "finish-finding-review", VerifiedOutputs: true}
	finish.Result.Outputs.ReviewCompletion = &reviewCompletion{Passed: true, Report: "Verified review report."}
	sources = append(sources, finish)
	return sources
}

func TestVerifiedReviewReportsRequiresEveryDeliveredPass(t *testing.T) {
	t.Parallel()
	pr := target{Action: operationReview, Repository: "octo/project", Number: 42}
	dual := []string{"ollama/first", "ollama/second"}
	for _, tc := range []struct {
		name        string
		models      []string
		mutate      func([]publicationSource) []publicationSource
		want        string
		wantReports int
		parts       int
	}{
		{name: "single model pass", wantReports: 1},
		{name: "dual model passes", models: dual, wantReports: 2},
		{name: "all parts and models", models: dual, parts: 2, wantReports: 4},
		{name: "structured reports for all parts and models", models: dual, parts: 2, wantReports: 4, mutate: func(s []publicationSource) []publicationSource {
			for i := 1; i < len(s); i++ {
				if s[i].ContractID != "analyze-pr" {
					continue
				}
				var r reviewReport
				if err := json.Unmarshal(s[i].Result.Payload.Value, &r); err != nil {
					t.Fatal(err)
				}
				r.Status = ""
				raw, err := json.Marshal(r)
				if err != nil {
					t.Fatal(err)
				}
				s[i].Result.Payload.Contract.ID = "schemas/pr-report-v2.json"
				s[i].Result.Payload.Value = raw
			}
			slices.Reverse(s)
			return s
		}},
		{name: "legacy report missing its declaration", mutate: func(s []publicationSource) []publicationSource {
			s[1].Result.Payload.Value = replaceReportField(t, s[1].Result.Payload.Value, func(r *reviewReport) { r.Status = "" })
			return s
		}, want: "same PR snapshot"},
		{name: "report for another language", mutate: func(s []publicationSource) []publicationSource {
			s[1].Result.Payload.Value = replaceReportField(t, s[1].Result.Payload.Value, func(r *reviewReport) { r.Scope.ResponseLanguage = "fr" })
			return s
		}, want: "same PR snapshot"},
		{name: "missing one part and model", models: dual, parts: 2, mutate: func(s []publicationSource) []publicationSource { return s[:4] }, want: "all verified PR review passes"},
		{name: "missing pass", models: dual, mutate: func(s []publicationSource) []publicationSource { return s[:2] }, want: "all verified PR review passes"},
		{name: "undelivered report", mutate: func(s []publicationSource) []publicationSource {
			s[1].Result.Payload.Value = replaceReportField(t, s[1].Result.Payload.Value, func(r *reviewReport) { r.Status = "incomplete" })
			return s
		}, want: "same PR snapshot"},
		{name: "unverified report", mutate: func(s []publicationSource) []publicationSource {
			s[1].VerifiedResult = false
			return s
		}, want: "same PR snapshot"},
		{name: "report for another head", mutate: func(s []publicationSource) []publicationSource {
			s[1].Result.Payload.Value = replaceReportField(t, s[1].Result.Payload.Value, func(r *reviewReport) { r.Scope.HeadSHA = strings.Repeat("c", 40) })
			return s
		}, want: "same PR snapshot"},
		{name: "duplicate pass", models: dual, mutate: func(s []publicationSource) []publicationSource {
			s[2].Workset.Bindings["review_model"] = dual[0]
			return s
		}, want: "multiple reports"},
		{name: "unverified evidence", mutate: func(s []publicationSource) []publicationSource {
			s[0].VerifiedOutputs = false
			return s
		}, want: "expected one verified fetch-pr source"},
		{name: "evidence collected without publication", mutate: func(s []publicationSource) []publicationSource {
			s[0].Result.Outputs.Scope.PublishReview = false
			return s
		}, want: "not collected for publication"},
		{name: "evidence for another PR", mutate: func(s []publicationSource) []publicationSource {
			s[0].Result.Outputs.Scope.Requested.Number = 43
			return s
		}, want: "does not match the requested PR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sources := reviewSources(t, pr, tc.models, max(1, tc.parts))
			if tc.mutate != nil {
				sources = tc.mutate(sources)
			}
			_, _, reports, err := verifiedReviewReports(pr, sources)
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("error = %v, want %q", err, tc.want)
				}
				return
			}
			if err != nil || len(reports) != tc.wantReports {
				t.Fatalf("reports = %d, %v, want %d", len(reports), err, tc.wantReports)
			}
		})
	}
}

func TestPublicationActionsHonorTheRunInput(t *testing.T) {
	t.Parallel()
	pr := target{Action: operationReview, Repository: "octo/project", Number: 42}
	published := &publication{Published: true, Kind: "pr_comment", URL: "https://github.com/octo/project/pull/42#issuecomment-1"}
	withPublication := func(p *publication) []publicationSource {
		source := publicationSource{ContractID: "publish-pr-review", VerifiedOutputs: true}
		source.Result.Outputs.Publication = p
		return []publicationSource{source}
	}
	for _, tc := range []struct {
		name    string
		sources []publicationSource
		enabled bool
		wantErr bool
	}{
		{name: "disabled publication verifies", sources: withPublication(&publication{}), enabled: false},
		{name: "enabled publication verifies", sources: withPublication(published), enabled: true},
		{name: "write missing for enabled run", sources: withPublication(&publication{}), enabled: true, wantErr: true},
		{name: "write present for disabled run", sources: withPublication(published), enabled: false, wantErr: true},
		{name: "enabled write without URL", sources: withPublication(&publication{Published: true}), enabled: true, wantErr: true},
		{name: "missing publication output", sources: withPublication(nil), enabled: false, wantErr: true},
		{name: "missing publication source", enabled: false, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := verifiedPublication(pr, tc.sources, tc.enabled)
			if (err != nil) != tc.wantErr || (err == nil && got.Published != tc.enabled) {
				t.Fatalf("verifiedPublication = %+v, %v, wantErr %t", got, err, tc.wantErr)
			}
		})
	}

	t.Run("disabled publication reads nothing and writes nothing", func(t *testing.T) {
		t.Parallel()
		read := func(context.Context) ([]publicationSource, error) {
			t.Fatal("disabled publication read review sources")
			return nil, nil
		}
		run := func(_ context.Context, _ string, args []string, _ io.Reader) ([]byte, error) {
			t.Fatalf("disabled publication ran gh %v", args)
			return nil, nil
		}
		got, err := publishReviewAction(t.Context(), pr, false, t.TempDir(), read, run)
		if err != nil || got.Outputs["publication"] != (publication{}) {
			t.Fatalf("disabled publication = %+v, %v", got, err)
		}
	})

	t.Run("undelivered review writes nothing", func(t *testing.T) {
		t.Parallel()
		sources := reviewSources(t, pr, nil, 1)
		sources[1].Result.Payload.Value = replaceReportField(t, sources[1].Result.Payload.Value, func(r *reviewReport) { r.Status = "incomplete" })
		read := func(context.Context) ([]publicationSource, error) { return sources, nil }
		run := func(_ context.Context, _ string, args []string, _ io.Reader) ([]byte, error) {
			t.Fatalf("undelivered review ran gh %v", args)
			return nil, nil
		}
		if got, err := publishReviewAction(t.Context(), pr, true, t.TempDir(), read, run); err == nil {
			t.Fatalf("undelivered review published %+v", got)
		}
	})

	t.Run("missing verified finding review writes nothing", func(t *testing.T) {
		t.Parallel()
		sources := reviewSources(t, pr, nil, 1)
		sources = sources[:len(sources)-1]
		read := func(context.Context) ([]publicationSource, error) { return sources, nil }
		run := func(_ context.Context, _ string, args []string, _ io.Reader) ([]byte, error) {
			t.Fatalf("unverified finding review ran gh %v", args)
			return nil, nil
		}
		if got, err := publishReviewAction(t.Context(), pr, true, t.TempDir(), read, run); err == nil || !strings.Contains(err.Error(), "finish-finding-review") {
			t.Fatalf("missing finding review published %+v (%v)", got, err)
		}
	})
}

func replaceReportField(t *testing.T, raw json.RawMessage, update func(*reviewReport)) json.RawMessage {
	t.Helper()
	var r reviewReport
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatal(err)
	}
	update(&r)
	encoded, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func TestPublishRequiresReviewBeforeAnyAction(t *testing.T) {
	// Run reads PATH and HUFU_WORKSPACE, so this test cannot run in parallel.
	t.Setenv("PATH", t.TempDir())
	t.Setenv("HUFU_WORKSPACE", t.TempDir())
	for _, kind := range []string{"fetch_github_pr", "publish_github_pr_review", "verify_pr_publication"} {
		payload, err := json.Marshal(map[string]any{
			"target":  map[string]any{"action": operationSummary, "repository": "octo/project", "number": 42},
			"publish": true,
		})
		if err != nil {
			t.Fatal(err)
		}
		req, err := json.Marshal(request{Type: kind, Payload: string(payload)})
		if err != nil {
			t.Fatal(err)
		}
		var out strings.Builder
		err = Run(t.Context(), strings.NewReader(string(req)), &out)
		if err == nil || !strings.Contains(err.Error(), "requires the review action") || out.Len() != 0 {
			t.Fatalf("%s with publish for summarize = %q, %v", kind, out.String(), err)
		}
	}
}

func TestResolverRejectsPublicationOutsideReviewBeforeGitHub(t *testing.T) {
	t.Parallel()
	summarize := json.RawMessage(`{"action":"summarize","repository":"octo/project","number":42}`)
	for _, tc := range []struct {
		name, context, want string
		explicit, candidate json.RawMessage
		wantGitHub          bool
	}{
		{name: "explicit summarize with publication", context: "true", explicit: summarize, want: "requires the review action"},
		{name: "candidate triage with publication", context: "true", candidate: json.RawMessage(`{"action":"triage_ci","number":42}`), want: "requires the review action"},
		{name: "malformed context value", context: `"yes"`, explicit: summarize, want: "must be a boolean"},
		{name: "summarize without publication", context: "false", explicit: summarize, wantGitHub: true},
		{name: "review with publication", context: "true", explicit: json.RawMessage(`{"action":"review","repository":"octo/project","number":42}`), wantGitHub: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := request{InputName: "pr.target", ResolverID: "github-pr-v3", ExplicitValue: tc.explicit, CandidateValue: tc.candidate,
				InvocationDir: t.TempDir(), ContextInputs: map[string]json.RawMessage{"pr.publish-review": json.RawMessage(tc.context)}}
			calls := 0
			got := resolve(t.Context(), req, func(context.Context, string, []string) ([]byte, error) {
				calls++
				return nil, errors.New("test GitHub unavailable")
			})
			if tc.wantGitHub {
				if calls == 0 {
					t.Fatalf("resolution = %+v, want a GitHub lookup", got)
				}
				return
			}
			if calls != 0 || got.Status != "invalid" || !strings.Contains(got.Diagnostic, tc.want) {
				t.Fatalf("resolution = %+v after %d gh calls, want invalid %q", got, calls, tc.want)
			}
		})
	}
}

func TestRenderReviewStructuresLiteralModelText(t *testing.T) {
	t.Parallel()
	var report reviewReport
	raw, err := json.Marshal(map[string]any{
		"report": "Line one\n# not a heading\n@octocat <script>alert(1)</script>\n```fence```",
		"findings": []map[string]any{
			{"path": "a.go", "line": 3, "side": "new", "severity": "error", "summary": "**bold** @team", "detail": "multi\nline <b>x</b>\n```\n#### Limitations", "evidence": []string{"patch:a.go", "`tick`"}},
			{"path": "b.go", "line": 0, "side": "old", "severity": "warning", "summary": "second", "detail": "d2", "evidence": []string{}},
		},
		"limitations": []string{"first\n- item", "second"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatal(err)
	}
	scope := prScope{URL: "https://github.com/octo/project/pull/42", BaseSHA: strings.Repeat("b", 40), HeadSHA: strings.Repeat("a", 40)}
	pass := reviewPass{model: "ollama/first"}
	got := renderReview(scope, []reviewPass{pass}, map[reviewPass]reviewReport{pass: report})
	for _, want := range []string{
		"#### Report", "#### Findings", "##### Finding 1: `error` at `a.go:3 (new)`", "##### Finding 2: `warning` at `b.go`",
		"#### Limitations", "**Summary:** `**bold** @team`", "`patch:a.go`, `` `tick` ``",
		"Line one\n# not a heading\n@octocat <script>alert(1)</script>", "multi\nline <b>x</b>", "first\n- item", "second",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("rendered review missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "\n    ") {
		t.Errorf("rendered review still indents lines:\n%s", got)
	}
	// The report containing a 3-backtick run must be fenced with a longer fence.
	if !strings.Contains(got, "````text\nLine one") || !strings.Contains(got, "````text\nmulti") {
		t.Errorf("fences do not outgrow embedded backticks:\n%s", got)
	}
}
