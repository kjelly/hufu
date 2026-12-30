package team

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
)

const reviewerGapImpact = "The caller of source.go is outside this patch, so its empty input is unchecked."

// reviewerTurn is what one reviewer request offers the model.
type reviewerTurn struct {
	Messages json.RawMessage `json:"messages"`
	Tools    []struct {
		Function struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			Parameters  struct {
				Properties map[string]struct {
					Description          string          `json:"description"`
					Items                json.RawMessage `json:"items"`
					AdditionalProperties *bool           `json:"additionalProperties"`
					Properties           map[string]struct {
						Description string          `json:"description"`
						Items       json.RawMessage `json:"items"`
					} `json:"properties"`
				} `json:"properties"`
				Required []string `json:"required"`
			} `json:"parameters"`
		} `json:"function"`
	} `json:"tools"`
}

func (r reviewerTurn) only(tool string) bool {
	return len(r.Tools) == 1 && r.Tools[0].Function.Name == tool
}

// statusReview reviews a one-part PR through the provider boundary. The model
// reads the part, submits payload with status, and answers a rejection with
// edits. An empty status makes it apply the rule in the submission tool.
type statusReview struct {
	condenseWorkflow
	expectedRow  string
	status       string
	beforeSubmit func(*TodoItem, reviewerTurn)
	beforeRepair func(reviewerTurn)
	payload      map[string]any
	edits        string
	submissions  int
	repairs      int
}

func startStatusReview(t *testing.T, status string, limitations, findings []map[string]any, edits string) *statusReview {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fixture GitHub CLI uses a POSIX shell")
	}
	contextStatus := "sufficient"
	if slices.ContainsFunc(limitations, func(l map[string]any) bool { return l["kind"] == "missing_context" }) {
		contextStatus = "unlocatable"
	}
	s := &statusReview{status: status, edits: edits, payload: map[string]any{
		"context_status": contextStatus, "requests": []any{}, "report": "Reviewed the assigned patch.",
		"findings": findings, "limitations": limitations,
	}}
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			_, _ = fmt.Fprint(rw, `{"parameters":"num_ctx 131072","capabilities":["completion","tools"]}`)
			return
		}
		var request reviewerTurn
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			http.Error(rw, "invalid request", http.StatusBadRequest)
			return
		}
		if s.payload["context_status"] == "insufficient" && request.only(submitResultToolName) {
			if s.submissions == 0 {
				for _, term := range []string{"verified line", "secret-like", "same location", "Keep every safe request"} {
					if !strings.Contains(string(request.Messages), term) {
						t.Errorf("reviewer missing locator guidance %q", term)
					}
				}
				if len(s.expectedRow) > 0 && !strings.Contains(string(request.Messages), s.expectedRow) {
					t.Error("missing old-side label")
				}
				if !strings.Contains(string(request.Messages), "[new 1] +subprocess()") {
					t.Error("the numbered source location was absent from the reviewer's evidence")
				}
				for _, term := range []string{"insufficient", "unlocatable", "sufficient", "requests=[]"} {
					if !strings.Contains(request.Tools[0].Function.Parameters.Properties["structured_payload"].Properties["context_status"].Description, term) {
						t.Errorf("provider context guidance omitted %q", term)
					}
				}
			} else {
				for _, term := range []string{"context_status=insufficient", "/structured_payload/requests", "/structured_payload/context_status", "unlocatable", "replace", "1-2"} {
					if !strings.Contains(string(request.Messages), term) {
						t.Errorf("repair omitted %q", term)
					}
				}
			}
		}
		s.serve(t, rw, request)
	}))
	t.Cleanup(server.Close)
	checkout, logPath := fakePRLookupCheckout(t, nil)
	pages := filepath.Join(t.TempDir(), "files.json")
	if err := os.WriteFile(pages, []byte(`[[{"filename":"source.go","status":"modified","additions":1,"deletions":1,"patch":"@@ -1,1 +1,1 @@\n-old\n+subprocess()"}]]`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PR_LOOKUP_CHANGED_FILES", "1")
	t.Setenv("PR_LOOKUP_FILE_PAGES", pages)
	s.serverURL, s.logPath = server.URL, logPath
	s.c = newPRReviewCoordinatorForModels(t, checkout, server.URL, 0, 0, nil, []string{}, func(session *TeamSession) {
		session.Config.WorkerModel = "ollama/" + prBudgetModel
	})
	s.ctx, _ = startPRReviewTestRun(t, s.c)
	return s
}

func (s *statusReview) serve(t *testing.T, rw http.ResponseWriter, request reviewerTurn) {
	t.Helper()
	item := s.item("analyze-pr")
	if item == nil {
		t.Error("unexpected provider request before the review")
		http.Error(rw, "unexpected request", http.StatusBadRequest)
		return
	}
	if !request.only(submitResultToolName) {
		s.parts.Add(1)
		writePRCoordinatorTool(t, rw, prBudgetModel, "view_artifact", fmt.Sprintf(`{"artifact_ref":%q,"byte_offset":0,"byte_limit":16384}`, item.WorksetBinding.Inputs[0].ID), 1)
		return
	}
	tool := request.Tools[0].Function
	if s.submissions > 0 {
		s.repairs++
		if s.beforeRepair != nil {
			s.beforeRepair(request)
		}
		if !slices.Equal(tool.Parameters.Required, []string{"edits"}) {
			t.Errorf("repair offered more than edits: %v", tool.Parameters.Required)
		}
		writePRCoordinatorTool(t, rw, prBudgetModel, submitResultToolName, s.edits, int64(10+s.repairs))
		return
	}
	s.submissions++

	status := s.status
	if status == "" {
		status = advertisedStatus(tool.Parameters.Properties["status"].Description, len(s.payload["limitations"].([]map[string]any)))
	}
	for _, finding := range s.payload["findings"].([]map[string]any) {
		finding["evidence"] = []string{item.WorksetBinding.Inputs[0].ID}
	}
	if s.beforeSubmit != nil {
		s.beforeSubmit(item, request)
	}
	raw, err := json.Marshal(map[string]any{"status": status, "summary": "Reviewed the assigned part.", "structured_payload": s.payload})
	if err != nil {
		t.Error(err)
		return
	}
	writePRCoordinatorTool(t, rw, prBudgetModel, submitResultToolName, string(raw), 2)
}

// advertisedStatus is the choice of a model that knows only the submission
// tool. Without a stated rule it reports finished work as a success.
func advertisedStatus(description string, limitations int) string {
	const rule = `"completed_with_gaps" when the array at "/structured_payload/limitations" has any item`
	if limitations > 0 && strings.Contains(description, rule) {
		return TaskResultStatusCompletedWithGaps
	}
	return TaskResultStatusSuccess
}

func gap(kind, impact string) map[string]any { return map[string]any{"kind": kind, "impact": impact} }

func statusEdit(value string) string {
	return fmt.Sprintf(`{"edits":[{"operation":"replace","path":"/status","value":%q}]}`, value)
}

func TestHufuPRReviewerStatusFollowsLimitations(t *testing.T) {
	one := []map[string]any{gap("missing_context", reviewerGapImpact)}
	many := append(slices.Clone(one), gap("patch_redaction", "One masked value in source.go could not be checked."), gap("other", "No integration environment was available."))
	finding := []map[string]any{{"path": "source.go", "line": 1, "side": "new", "severity": "warning", "summary": "Lost value", "detail": "The new value drops the old one."}}
	none := []map[string]any{}
	for _, tc := range []struct {
		name                  string
		status                string
		limitations, findings []map[string]any
		edits                 string
		want                  string
		wantRepairs           int
		wantStop              bool
	}{
		{name: "one missing context without candidates", limitations: one, findings: none, want: TaskResultStatusCompletedWithGaps},
		{name: "several limitations", limitations: many, findings: none, want: TaskResultStatusCompletedWithGaps},
		{name: "complete without limitations", limitations: none, findings: none, want: TaskResultStatusSuccess},
		{name: "candidate without limitations", limitations: none, findings: finding, want: TaskResultStatusSuccess},
		{name: "candidate with a limitation", limitations: one, findings: finding, want: TaskResultStatusCompletedWithGaps},
		// A listed limitation admits one status, so the runtime sets it. It
		// never reports a clean success on its own.
		{name: "success with a limitation is corrected by the runtime", status: TaskResultStatusSuccess, limitations: one, findings: none,
			want: TaskResultStatusCompletedWithGaps},
		{name: "gaps without a limitation are repaired in place", status: TaskResultStatusCompletedWithGaps, limitations: none, findings: none,
			edits: statusEdit(TaskResultStatusSuccess), want: TaskResultStatusSuccess, wantRepairs: 1},
		{name: "repair cannot claim a limitation it did not list", status: TaskResultStatusCompletedWithGaps, limitations: none, findings: none,
			edits: statusEdit(TaskResultStatusCompletedWithGaps), wantRepairs: 1, wantStop: true},
		{name: "unfinished review is blocked", status: TaskResultStatusBlocked, limitations: one, findings: none, wantStop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := startStatusReview(t, tc.status, tc.limitations, tc.findings, tc.edits)
			if err := s.dispatch("fetch-pr"); err != nil {
				t.Fatal(err)
			}
			calls := githubCalls(t, s.logPath)
			err := s.dispatch("analyze-pr")
			item := s.item("analyze-pr")
			if s.submissions != 1 || s.repairs != tc.wantRepairs || s.parts.Load() != 1 {
				t.Fatalf("submissions=%d repairs=%d reads=%d, want 1, %d and 1 (%v)", s.submissions, s.repairs, s.parts.Load(), tc.wantRepairs, err)
			}
			if githubCalls(t, s.logPath) != calls {
				t.Error("the submission repeated a GitHub call")
			}
			result := s.c.GetTaskResult(item.ID)
			if tc.wantStop {
				if err == nil || item.Status != TaskBlocked || result != nil && taskResultStatusIsSuccessful(result.Status) {
					t.Fatalf("stopped review = %s, result %+v, error %v", item.Status, result, err)
				}
				return
			}
			if err != nil || item.Status != TaskDone || result == nil || result.Status != tc.want {
				t.Fatalf("review = %s, result %+v, error %v, want %s", item.Status, result, err, tc.want)
			}
			s.assertPayloadKept(t, result)
		})
	}
}

func TestHufuPRReviewerLimitationEvidence(t *testing.T) {
	for _, tc := range []struct {
		name  string
		count int
		field string
	}{
		{"one citation", 1, "evidence"},
		{"five citations", 5, "evidence"},
		{"undeclared field", 1, "references"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			notes := make([]map[string]any, tc.count)
			for i := range notes {
				notes[i] = gap("other", fmt.Sprintf("Caller %d is outside the patch, so its inputs are unknown.", i))
			}
			s := startStatusReview(t, "", notes, []map[string]any{}, "")
			s.beforeSubmit = func(item *TodoItem, request reviewerTurn) {
				desc := request.Tools[0].Function.Parameters.Properties["structured_payload"].Properties["limitations"].Description
				if !strings.Contains(desc, "one observed key") || !strings.Contains(string(request.Messages), "limitations[].evidence") {
					t.Error("missing limitation citation guidance at submission")
				}
				for _, note := range notes {
					note[tc.field] = []string{item.WorksetBinding.Inputs[0].ID}
				}
			}
			if err := s.dispatch("fetch-pr"); err != nil {
				t.Fatal(err)
			}
			err := s.dispatch("analyze-pr")
			item := s.item("analyze-pr")
			if s.parts.Load() != 1 || s.submissions != 1 || s.repairs != 0 {
				t.Fatalf("reads=%d submissions=%d repairs=%d", s.parts.Load(), s.submissions, s.repairs)
			}
			if err != nil {
				candidate := item.ResultCandidate
				if item.Status != TaskBlocked || candidate == nil || candidate.Prepared || len(candidate.Issues) != tc.count {
					t.Fatalf("unexpected rejection: %v, candidate=%+v", err, candidate)
				}
				proof := item.ExecutionReceipt.RepairProvenance
				if proof == nil || proof.FailureReason != repairFailurePreparation || !strings.Contains(proof.Error, "candidate_requires_review") {
					t.Fatalf("unexpected repair provenance: %+v", proof)
				}
				doc, loadErr := s.c.loadResultCandidate(s.ctx, item, candidate)
				if loadErr != nil {
					t.Fatal(loadErr)
				}
				for i, issue := range candidate.Issues {
					path := fmt.Sprintf("/structured_payload/limitations/%d", i)
					got, lookupErr := resolveJSONPointer(doc, path)
					if issue.Code != "additional_property" || issue.Pointer != path+"/"+tc.field || lookupErr != nil || !sameCanonicalEvidence(got, notes[i]) {
						t.Fatalf("lost rejected field: %+v, got %v", issue, got)
					}
				}
				if tc.field == "evidence" {
					t.Fatalf("verified citations blocked: %v", err)
				}
				return
			}
			if tc.field != "evidence" || item.Status != TaskDone || item.TypedResult.Status != TaskResultStatusCompletedWithGaps {
				t.Fatalf("unexpected acceptance: %s", item.Status)
			}
			s.assertPayloadKept(t, item.TypedResult)
		})
	}
}

// assertPayloadKept checks that the accepted judgments are the submitted ones.
func (s *statusReview) assertPayloadKept(t *testing.T, result *TaskResult) {
	t.Helper()
	raw, err := json.Marshal(s.payload)
	if err != nil {
		t.Fatal(err)
	}
	var want, got map[string]any
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(result.StructuredPayload.Value, &got); err != nil {
		t.Fatal(err)
	}
	for name, value := range want {
		if !reflect.DeepEqual(got[name], value) {
			t.Errorf("accepted %s = %v, want %v", name, got[name], value)
		}
	}
}

// The gap of a first-time submission is still in the delivered report.
func TestHufuPRReviewerLimitationReachesReport(t *testing.T) {
	note := gap("missing_context", reviewerGapImpact)
	s := startStatusReview(t, "", []map[string]any{note}, []map[string]any{}, "")
	s.beforeSubmit = func(item *TodoItem, _ reviewerTurn) {
		note["evidence"] = []string{item.WorksetBinding.Inputs[0].ID}
	}
	for _, step := range []string{"fetch-pr", "analyze-pr"} {
		if err := s.dispatch(step); err != nil {
			t.Fatal(err)
		}
	}
	// A review with a gap is integrated before the report. The integrator adds
	// no limitation, so the report can only take the gap from the reviewer.
	s.integrate = func(*TodoItem, string) (map[string]any, string, error) {
		return map[string]any{"report": "Compared the accepted report.", "requests": []any{}, "findings": []any{}, "limitations": []any{}}, TaskResultStatusSuccess, nil
	}
	s.c.workerAgentOverride = s.worker()
	for _, step := range []string{"prepare-discovery", "integrate-pr"} {
		if err := s.dispatch(step); err != nil {
			t.Fatal(err)
		}
	}
	s.finishAfter(t, "prepare-followup", "collect-finding-context")
	if s.submissions != 1 || s.repairs != 0 {
		t.Errorf("submissions=%d repairs=%d, want one accepted submission", s.submissions, s.repairs)
	}
	if detail := savedReviewDetailSection(t, s.c.session.Workspace, s.c.executionRunID); !strings.Contains(detail, reviewerGapImpact) {
		t.Errorf("saved report omitted the limitation:\n%s", detail)
	}
	assertPRPublicationCalls(t, s.logPath, false)
}

func TestHufuPRReviewerEmptyRequestsRepair(t *testing.T) {
	const edits = `{"edits":[{"operation":"replace","path":"/structured_payload/requests","value":[{"path":"source.go","side":"new","match":"subprocess()"}]}]}`
	s := startStatusReview(t, "", []map[string]any{gap("missing_context", reviewerGapImpact)}, []map[string]any{}, edits)
	s.payload["context_status"] = "insufficient"
	for _, step := range []string{"fetch-pr", "analyze-pr"} {
		if err := s.dispatch(step); err != nil {
			t.Fatal(err)
		}
	}
	if s.submissions != 1 || s.repairs != 1 || s.parts.Load() != 1 {
		t.Fatalf("submissions=%d repairs=%d reads=%d", s.submissions, s.repairs, s.parts.Load())
	}
	s.payload["requests"] = []any{map[string]any{"path": "source.go", "side": "new", "match": "subprocess()"}}
	s.assertPayloadKept(t, s.c.GetTaskResult(s.item("analyze-pr").ID))
	s.checkDiscoveryGap(t, reviewerGapImpact)
}

func TestHufuPRReviewerNumberedRequestsReachIntegration(t *testing.T) {
	old := map[string]any{"path": "old guard.go", "side": "old", "line": 1}
	added := map[string]any{"path": "source.go", "side": "new", "line": 1}
	exact := map[string]any{"path": "source.go", "side": "new", "match": "subprocess()"}
	for _, tc := range []struct {
		name     string
		requests []map[string]any
	}{
		{"line first", []map[string]any{old, exact}},
		{"line second", []map[string]any{exact, old}},
		{"both lines", []map[string]any{added, old}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := startStatusReview(t, "", []map[string]any{}, []map[string]any{}, "")
			s.expectedRow = "[old 1] -if quote"
			t.Setenv("PR_LOOKUP_CHANGED_FILES", "3")
			t.Setenv("PR_LOOKUP_FILE_PAGES", "")
			s.payload["context_status"] = "insufficient"
			s.payload["requests"] = tc.requests
			for _, step := range []string{"fetch-pr", "analyze-pr", "prepare-discovery"} {
				if err := s.dispatch(step); err != nil {
					t.Fatal(err)
				}
			}
			s.assertPayloadKept(t, s.c.GetTaskResult(s.item("analyze-pr").ID))
			s.integrate = func(_ *TodoItem, evidence string) (map[string]any, string, error) {
				var data struct {
					Source []struct {
						Location       map[string]any
						SHA, Text, Gap string
					}
				}
				_, body, found := strings.Cut(evidence, "{")
				if !found || json.NewDecoder(strings.NewReader("{"+body)).Decode(&data) != nil || len(data.Source) != 2 {
					return nil, "", fmt.Errorf("expected two source excerpts")
				}
				for i, src := range data.Source {
					want := tc.requests[i]
					sha, text := strings.Repeat("b", 40), "subprocess()"
					if want["side"] == "old" {
						sha, text = strings.Repeat("c", 40), "if quote"
					}
					gotJSON, _ := json.Marshal(src.Location)
					wantJSON, _ := json.Marshal(want)
					if string(gotJSON) != string(wantJSON) || src.SHA != sha || src.Gap != "" || !strings.Contains(src.Text, text) {
						t.Errorf("source %d differs from submitted location: %+v", i, src)
					}
				}
				return map[string]any{"report": "Checked both locations.", "requests": []any{}, "findings": []any{}, "limitations": []any{}}, TaskResultStatusSuccess, nil
			}
			s.c.workerAgentOverride = s.worker()
			if err := s.dispatch("integrate-pr"); err != nil {
				t.Fatal(err)
			}
			if s.work.Load() != 1 || s.submissions != 1 || s.repairs != 0 {
				t.Fatal("expected first submission and one integration")
			}
		})
	}
}

func TestHufuPRReviewerKeepsSafeRequestAndUnlocatedGap(t *testing.T) {
	const impact = "The other caller is masked, so its error handling is unchecked."
	s := startStatusReview(t, "", []map[string]any{gap("missing_context", impact)}, []map[string]any{}, "")
	s.payload["context_status"] = "insufficient"
	s.payload["requests"] = []any{map[string]any{"path": "source.go", "side": "new", "line": 1}}
	for _, step := range []string{"fetch-pr", "analyze-pr"} {
		if err := s.dispatch(step); err != nil {
			t.Fatal(err)
		}
	}
	if s.repairs != 0 || s.submissions != 1 || s.parts.Load() != 1 {
		t.Fatal("safe request required another turn")
	}
	s.assertPayloadKept(t, s.c.GetTaskResult(s.item("analyze-pr").ID))
	s.checkDiscoveryGap(t, impact)
}

func (s *statusReview) checkDiscoveryGap(t *testing.T, impact string) {
	t.Helper()
	s.integrate = func(_ *TodoItem, evidence string) (map[string]any, string, error) {
		if !strings.Contains(evidence, "preserve()") {
			t.Error("integration missing requested source")
		}
		return map[string]any{"report": "Compared the accepted report.", "requests": []any{}, "findings": []any{}, "limitations": []any{}}, TaskResultStatusSuccess, nil
	}
	s.c.workerAgentOverride = s.worker()
	for _, step := range []string{"prepare-discovery", "integrate-pr"} {
		if err := s.dispatch(step); err != nil {
			t.Fatal(err)
		}
	}
	if !strings.Contains(githubCalls(t, s.logPath), "contents/source.go?ref=") {
		t.Error("collector did not read requested source")
	}
	s.finishAfter(t, "prepare-followup", "collect-finding-context")
	if !strings.Contains(savedReviewDetailSection(t, s.c.session.Workspace, s.c.executionRunID), impact) {
		t.Error("report lost original gap")
	}
	assertPRPublicationCalls(t, s.logPath, false)
}

func TestHufuPRReviewerCorrectsContextChoice(t *testing.T) {
	for _, choice := range []string{"unlocatable", "sufficient"} {
		t.Run(choice, func(t *testing.T) {
			edits := fmt.Sprintf(`{"edits":[{"operation":"replace","path":"/structured_payload/context_status","value":%q}]}`, choice)
			limitations := []map[string]any{}
			if choice == "unlocatable" {
				limitations = append(limitations, gap("missing_context", reviewerGapImpact))
			}
			s := startStatusReview(t, "", limitations, []map[string]any{}, edits)
			s.payload["context_status"] = "insufficient"
			for _, step := range []string{"fetch-pr", "analyze-pr"} {
				if err := s.dispatch(step); err != nil {
					t.Fatal(err)
				}
			}
			if s.submissions != 1 || s.repairs != 1 || s.parts.Load() != 1 {
				t.Fatalf("submissions=%d repairs=%d reads=%d", s.submissions, s.repairs, s.parts.Load())
			}
			s.payload["context_status"] = choice
			s.assertPayloadKept(t, s.c.GetTaskResult(s.item("analyze-pr").ID))
		})
	}
}

func TestHufuPRReviewerAddsMissingContext(t *testing.T) {
	const appendGap = `{"operation":"add","path":"/structured_payload/limitations/-","value":{"kind":"missing_context","impact":"` + reviewerGapImpact + `"}}`
	const status = `{"operation":"replace","path":"/status","value":"completed_with_gaps"}`
	for _, tc := range []struct {
		name, edits   string
		empty, reject bool
	}{
		{"retain earlier gap", appendGap, false, false},
		{"project first gap", appendGap + "," + status, true, false},
		{"cannot overwrite", strings.Replace(appendGap, "/-", "/0", 1), false, true},
		{"wrong kind", strings.Replace(appendGap, "missing_context", "other", 1), false, true},
		{"duplicate edit", appendGap + "," + appendGap, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := []map[string]any{}
			if !tc.empty {
				before = append(before, gap("patch_redaction", "A value was masked."))
			}
			s := startStatusReview(t, "", before, []map[string]any{}, `{"edits":[`+tc.edits+`]}`)
			s.payload["context_status"] = "unlocatable"
			if err := s.dispatch("fetch-pr"); err != nil {
				t.Fatal(err)
			}
			calls := githubCalls(t, s.logPath)
			err := s.dispatch("analyze-pr")
			item := s.item("analyze-pr")
			result := s.c.GetTaskResult(item.ID)
			if s.submissions != 1 || s.repairs != 1 || s.parts.Load() != 1 || githubCalls(t, s.logPath) != calls {
				t.Fatalf("submissions=%d repairs=%d reads=%d err=%v", s.submissions, s.repairs, s.parts.Load(), err)
			}
			if tc.reject {
				if err == nil || item.Status != TaskBlocked || result != nil && taskResultStatusIsSuccessful(result.Status) {
					t.Fatalf("unsafe edit accepted: %v %+v", err, result)
				}
				return
			}
			if err != nil || item.Status != TaskDone || result == nil || result.Status != TaskResultStatusCompletedWithGaps {
				t.Fatalf("missing gap: %v %+v", err, result)
			}
			s.payload["limitations"] = append(before, gap("missing_context", reviewerGapImpact))
			s.assertPayloadKept(t, result)
		})
	}
}

func TestHufuPRReviewerCancelledGapRepair(t *testing.T) {
	for _, reject := range []bool{false, true} {
		t.Run(fmt.Sprintf("reject=%t", reject), func(t *testing.T) {
			w := startCondenseWorkflow(t, finishPrimaryBeforeCancellation)
			w.analyze = func(item *TodoItem, payload map[string]any) string {
				if item.ExecutionTarget.String() == "ollama/secondary" {
					payload["context_status"] = "unlocatable"
					// Both corrections must fit in the one turn left after cancellation.
					delete(payload, "requests")
					payload["limitations"] = []map[string]any{gap("other", "A separate check was unavailable.")}
					return "completed_with_gaps"
				}
				return "success"
			}
			if err := w.dispatch("fetch-pr"); err != nil {
				t.Fatal(err)
			}
			w.cancelRepair(t, "analyze-pr")
			parts, calls := w.acceptedParts(t), githubCalls(t, w.logPath)
			stopped := w.c.todoItemByID("3")
			if len(parts) != 1 || stopped == nil || stopped.ResultCandidate == nil || stopped.ExecutionReceipt == nil || len(stopped.ResultCandidate.Issues) != 2 || stopped.ResultCandidate.Issues[0].Code != "missing_item" || stopped.ResultCandidate.Issues[1].Pointer != "/structured_payload/requests" {
				t.Fatalf("expected one completed part and both omissions on the cancelled part, completed=%d", len(parts))
			}
			w.restart(t)
			preview, err := w.previewRepair(t, stopped.ID, w.c.maxConcurrent, nil)
			if err != nil || preview.TurnsUsed != 1 || preview.AdditionalTurns != 1 {
				t.Fatalf("lost repair budget: %+v %v", preview, err)
			}
			invalid, err := w.previewRepair(t, stopped.ID, w.c.maxConcurrent, func(source *ResumeSource) {
				todoItemByID(source.Session.Tasks, w.item("fetch-pr").ID).ExecutionReceipt.RuntimeOutputsHash = "stale"
			})
			if err != nil || invalid.Disposition != RecoveryBlocked || invalid.AdditionalTurns != 0 {
				t.Fatalf("stale scope preview: %+v %v", invalid, err)
			}
			w.repairPrompt = "/structured_payload/limitations/-"
			w.edits = `{"edits":[{"operation":"add","path":"/structured_payload/requests","value":[]},{"operation":"add","path":"/structured_payload/limitations/-","value":{"kind":"missing_context","impact":"Caller unavailable."}}]}`
			if reject {
				w.edits = strings.Replace(w.edits, "missing_context", "other", 1)
			}
			n, err := w.continueRepair(stopped.ID)
			if reject != (err != nil) || !reject && n != 1 {
				t.Fatalf("continued %d: %v", n, err)
			}
			var req struct{ Model string }
			if len(w.requests) != 1 || json.Unmarshal([]byte(w.requests[0]), &req) != nil || req.Model != "secondary" {
				t.Fatal("wrong repair model or count")
			}
			beforeReplay := w.c.todoItemByID(stopped.ID)
			w.restart(t)
			after := w.c.todoItemByID(stopped.ID)
			if !sameCanonicalEvidence(beforeReplay.ExecutionReceipt, after.ExecutionReceipt) {
				t.Fatal("replay changed receipt or repair budget")
			}
			// Replay may surface a recovered partial envelope for a failed
			// submission. It must never create an accepted payload.
			if reject {
				if after.TypedResult != nil && (taskResultStatusIsSuccessful(after.TypedResult.Status) || after.TypedResult.StructuredPayload != nil) {
					t.Fatal("replay accepted the rejected edit")
				}
			} else if !sameCanonicalEvidence(beforeReplay.TypedResult, after.TypedResult) {
				t.Fatal("replay changed accepted reviewer result")
			}
			if after.ExecutionReceipt.TranscriptRef != stopped.ExecutionReceipt.TranscriptRef || after.ExecutionReceipt.RunID != stopped.ExecutionReceipt.RunID || w.parts.Load() != 2 || githubCalls(t, w.logPath) != calls {
				t.Fatal("repeated work or replaced receipt")
			}
			for id, receipt := range parts {
				if w.acceptedParts(t)[id] != receipt {
					t.Fatal("replaced accepted part")
				}
			}
			if reject {
				preview, err = w.previewRepair(t, stopped.ID, w.c.maxConcurrent, nil)
				if err != nil || preview.AdditionalTurns != 0 || preview.Disposition != RecoveryBlocked || after.ResultCandidate.SHA256 != stopped.ResultCandidate.SHA256 {
					t.Fatalf("spent repair reset: %+v %v", preview, err)
				}
			} else if after.Status != TaskDone || len(w.acceptedParts(t)) != 2 {
				t.Fatalf("missing repaired part: %s", after.Status)
			}
		})
	}
}

func TestHufuPRReviewerRejectsUnobservedLimitationCorrection(t *testing.T) {
	note := gap("other", reviewerGapImpact)
	note["evidence"] = []string{"ev_000000000000"}
	const edits = `{"edits":[{"operation":"replace","path":"/structured_payload/limitations/0/evidence/0","value":"ev_111111111111"}]}`
	s := startStatusReview(t, "", []map[string]any{note}, []map[string]any{}, edits)
	if err := s.dispatch("fetch-pr"); err != nil {
		t.Fatal(err)
	}
	err := s.dispatch("analyze-pr")
	item := s.item("analyze-pr")
	if err == nil || item.Status != TaskBlocked || s.repairs != 1 || s.parts.Load() != 1 || item.ResultCandidate == nil {
		t.Fatalf("unobserved replacement: %v, status %s, repairs %d", err, item.Status, s.repairs)
	}
	doc, err := s.c.loadResultCandidate(s.ctx, item, item.ResultCandidate)
	if err != nil {
		t.Fatal(err)
	}
	got, err := resolveJSONPointer(doc, "/structured_payload/limitations/0")
	if err != nil || !sameCanonicalEvidence(got, note) {
		t.Fatalf("changed rejected limitation: %v, %v", got, err)
	}
}

func startThreePartReview(t *testing.T) *condenseWorkflow {
	t.Helper()
	w := startCondenseWorkflow(t, finishPrimaryBeforeCancellation)
	// Three patches too large to share a part, each reviewed by both models.
	var files []map[string]any
	for i := range 3 {
		files = append(files, map[string]any{
			"filename": fmt.Sprintf("source-%d.go", i), "status": "added", "additions": 180,
			"patch": "@@ -0,0 +1,180 @@\n" + strings.Repeat("+// "+strings.Repeat("review code ", 8)+"\n", 180),
		})
	}
	data, err := json.Marshal([]any{files})
	if err != nil {
		t.Fatal(err)
	}
	pages := filepath.Join(t.TempDir(), "files.json")
	if err := os.WriteFile(pages, data, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PR_LOOKUP_CHANGED_FILES", "3")
	t.Setenv("PR_LOOKUP_FILE_PAGES", pages)
	return w
}

func TestHufuPRReviewerCancelledLimitationCitationRepair(t *testing.T) {
	w := startThreePartReview(t)
	const path = "/structured_payload/limitations/4/evidence/0"
	var target, source string
	var want map[string]any
	w.analyze = func(item *TodoItem, payload map[string]any) string {
		if w.parts.Load() != 6 {
			return "success"
		}
		target, source = item.ID, item.WorksetBinding.Inputs[0].ID
		notes := make([]map[string]any, 5)
		for i := range notes {
			notes[i] = gap("other", fmt.Sprintf("Caller %d is outside the patch, so its inputs are unknown.", i))
			notes[i]["evidence"] = []string{source}
		}
		notes[4]["evidence"] = []string{"ev_000000000000"}
		payload["limitations"] = notes
		want = payload
		return TaskResultStatusCompletedWithGaps
	}
	if err := w.dispatch("fetch-pr"); err != nil {
		t.Fatal(err)
	}
	w.cancelRepair(t, "analyze-pr")
	parts, calls := w.acceptedParts(t), githubCalls(t, w.logPath)
	stopped := w.c.todoItemByID(target)
	if len(parts) != 5 || stopped == nil || stopped.ResultCandidate == nil || len(stopped.ResultCandidate.Issues) != 1 ||
		stopped.ResultCandidate.Issues[0].Pointer != path || stopped.ResultCandidate.Issues[0].Code != unknownEvidenceIssue {
		t.Fatalf("expected five accepted reviews and one pinned citation, got %d and target %q", len(parts), target)
	}
	w.restart(t)
	preview, err := w.previewRepair(t, target, w.c.maxConcurrent, nil)
	if err != nil || preview.TurnsUsed != 1 || preview.AdditionalTurns != 1 {
		t.Fatalf("lost repair budget: %+v %v", preview, err)
	}
	events, err := w.c.EventJournal().ReadEvents(w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	var key string
	for _, event := range events {
		if event.TaskID != target || event.Type != string(EventArtifactEvidenceObserved) {
			continue
		}
		var observation decisionArtifactObservation
		if err := json.Unmarshal(event.Payload, &observation); err != nil {
			t.Fatal(err)
		}
		for issued, id := range observation.EvidenceKeys {
			if id == source {
				key = issued
			}
		}
	}
	if key == "" {
		t.Fatal("no observed key for the interrupted review")
	}
	w.repairPrompt = path
	w.edits = fmt.Sprintf(`{"edits":[{"operation":"replace","path":%q,"value":%q}]}`, path, key)
	if n, err := w.continueRepair(target); err != nil || n != 1 || len(w.requests) != 1 {
		t.Fatalf("continued %d, requests %d: %v, provenance %+v", n, len(w.requests), err, w.c.todoItemByID(target).ExecutionReceipt.RepairProvenance)
	}
	repaired := w.c.todoItemByID(target)
	want["limitations"].([]map[string]any)[4]["evidence"] = []string{source}
	(&statusReview{payload: want}).assertPayloadKept(t, repaired.TypedResult)
	w.restart(t)
	after := w.c.todoItemByID(target)
	if !sameCanonicalEvidence(repaired.TypedResult, after.TypedResult) || !sameCanonicalEvidence(repaired.ExecutionReceipt, after.ExecutionReceipt) ||
		after.ExecutionReceipt.TranscriptRef != stopped.ExecutionReceipt.TranscriptRef || w.parts.Load() != 6 || githubCalls(t, w.logPath) != calls {
		t.Fatal("replay changed the repaired result or repeated work")
	}
	accepted := w.acceptedParts(t)
	if len(accepted) != 6 {
		t.Fatalf("accepted %d parts", len(accepted))
	}
	for id, receipt := range parts {
		if accepted[id] != receipt {
			t.Fatalf("replaced accepted part %s", id)
		}
	}
}
