package team

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"charm.land/fantasy"

	"github.com/kjelly/hufu/internal/sidecar"
)

const (
	condensePath       = "/structured_payload/counter_evidence/0/summary"
	condenseKeptPath   = "/structured_payload/counter_evidence/1/summary"
	condensedSummary   = "Disabled jobs never reach the executor on this path, unless force is set. Other entry points are unchecked."
	reviewerEquivalent = `{"token":"A0"}`
	reviewerChanged    = `{"token":"A1"}`
	reviewerUncertain  = `{"token":"A2"}`
)

// condensationReviewer is the auxiliary model that compares both wordings.
type condensationReviewer struct {
	mu      sync.Mutex
	answer  string
	onCall  func()
	prompts []string
}

func (r *condensationReviewer) Generate(ctx context.Context, call fantasy.AgentCall) (*fantasy.AgentResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.prompts = append(r.prompts, call.Prompt)
	if r.onCall != nil {
		r.onCall()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &fantasy.AgentResult{Response: fantasy.Response{Content: fantasy.ResponseContent{fantasy.TextContent{Text: r.answer}}}}, nil
}

func (r *condensationReviewer) Stream(ctx context.Context, call fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
	return r.Generate(ctx, fantasy.AgentCall{Prompt: call.Prompt})
}

// condensationText returns text of exactly length characters that states a
// judgment, its exception and an unchecked gap.
func condensationText(length int) string {
	text := "The caller drops disabled jobs before scheduling, so this path never hands one to the executor unless force is set. Other entry points were not checked. "
	return text + strings.Repeat("理", length-len([]rune(text)))
}

type condensationFixture struct {
	*artifactKeysFixture
	reviewer *condensationReviewer
	original *ResultCandidate
}

func condensationFixtureForSchema(t *testing.T, schema, answer string) *condensationFixture {
	t.Helper()
	f := &condensationFixture{artifactKeysFixture: artifactKeysFixtureForSchema(t, schema), reviewer: &condensationReviewer{answer: answer}}
	f.c.decisionPrimitiveGate = make(chan struct{}, 1)
	if answer != "" {
		f.c.sidecarModel, f.c.sidecarInit = "reviewer-model", true
		f.c.sidecarInst = sidecar.NewSidecarForTest("reviewer-model", f.reviewer)
	}
	return f
}

// newCondensationFixture rejects two rebuttals under the shipped integration
// contract, so the runtime preserves the submission for repair.
func newCondensationFixture(t *testing.T, answer string, summaries ...string) *condensationFixture {
	t.Helper()
	schema, err := os.ReadFile(filepath.Join(hufuPRTeamDir(t), "schemas", "integration-v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	f := condensationFixtureForSchema(t, string(schema), answer)
	f.readSource(t)
	var entries []map[string]any
	for i, summary := range summaries {
		entries = append(entries, map[string]any{
			"candidate": fmt.Sprintf("%d/%d", i+2, i), "summary": summary, "evidence": []string{f.key},
			"locations": []map[string]any{{"path": "source.go", "side": "new", "line": i + 1}},
		})
	}
	raw, err := json.Marshal(map[string]any{"status": "success", "summary": "Compared the claims.", "structured_payload": map[string]any{
		"report": "The guard contradicts both claims.", "findings": []any{}, "requests": []any{}, "limitations": []any{}, "counter_evidence": entries}})
	if err != nil {
		t.Fatal(err)
	}
	f.original = pinRejectedCandidate(t, f.c, f.item, f.ctx, string(raw))
	return f
}

func (f *condensationFixture) patch(t *testing.T, ctx context.Context, edits ...map[string]any) (fantasy.ToolResponse, error) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"edits": edits})
	if err != nil {
		t.Fatal(err)
	}
	tool := &submitResultTool{coordinator: f.c, todoID: f.item.ID, candidate: cloneResultCandidate(f.c.todoItemByID(f.item.ID).ResultCandidate)}
	return tool.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: string(raw)})
}

func replaceEdit(path, value string) map[string]any {
	return map[string]any{"operation": "replace", "path": path, "value": value}
}

func candidateArguments(t *testing.T, c *Coordinator, candidate *ResultCandidate) map[string]any {
	t.Helper()
	var stored struct {
		Arguments map[string]any `json:"arguments"`
	}
	if err := json.Unmarshal(readStoredArtifact(t, c.artifactStoreRootPath(), candidate.ArtifactID), &stored); err != nil {
		t.Fatal(err)
	}
	return stored.Arguments
}

func TestCandidateCondensationChangesOnlyTheRejectedSummary(t *testing.T) {
	t.Parallel()
	long, kept := condensationText(415), condensationText(352)
	f := newCondensationFixture(t, reviewerEquivalent, long, kept)
	if len(f.original.Issues) != 1 || f.original.Issues[0].Pointer != condensePath || f.original.Prepared {
		t.Fatalf("candidate = %+v", f.original)
	}

	prompt, err := f.c.resultCandidateRepairPrompt(f.ctx, "repair")
	if err != nil {
		t.Fatalf("a condensable field did not reach repair: %v", err)
	}
	encoded, err := json.Marshal(long)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, "at most 400 characters") || !strings.Contains(prompt, fenceUntrusted("json", string(encoded))) {
		t.Fatalf("repair prompt lacks the limit or the fenced original:\n%s", prompt)
	}

	response, err := f.patch(t, f.ctx, replaceEdit(condensePath, condensedSummary))
	if err != nil || response.IsError {
		t.Fatalf("condensation was rejected: %s %v", response.Content, err)
	}

	// Undoing the one edit must give back the submission, so nothing else moved.
	prepared := f.c.todoItemByID(f.item.ID).ResultCandidate
	if !prepared.Prepared || prepared.ParentSHA256 != f.original.SHA256 {
		t.Fatalf("successor does not name its original: %+v", prepared)
	}
	before, after := candidateArguments(t, f.c, f.original), candidateArguments(t, f.c, prepared)
	if err := replaceJSONPointer(after, fixedCollectionPointerTokens(condensePath), long); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("repair changed another field:\nbefore %v\nafter  %v", before, after)
	}
	var stored struct {
		Entries []prCounterEvidence `json:"counter_evidence"`
	}
	if err := json.Unmarshal(f.c.GetTaskResult(f.item.ID).StructuredPayload.Value, &stored); err != nil {
		t.Fatal(err)
	}
	if len(stored.Entries) != 2 || stored.Entries[0].Summary != condensedSummary || stored.Entries[1].Summary != kept ||
		stored.Entries[0].Candidate != "2/0" || !reflect.DeepEqual(stored.Entries[0].Evidence, []string{f.ref.ID}) {
		t.Fatalf("accepted entries = %+v", stored.Entries)
	}
	if f.c.todoItemByID(f.item.ID).Status == TaskDone {
		t.Fatal("repair bypassed the ordinary verification")
	}

	// The durable review request holds both wordings.
	records, err := f.c.DecisionPrimitiveResults(f.ctx)
	if err != nil || len(records) != 1 || len(f.reviewer.prompts) != 1 {
		t.Fatalf("reviews = %+v, calls = %d, err = %v", records, len(f.reviewer.prompts), err)
	}
	request := string(readStoredArtifact(t, f.c.artifactStoreRootPath(), "sha256-"+records[0].SnapshotHash))
	if !strings.Contains(request, long) || !strings.Contains(request, condensedSummary) || strings.Contains(request, condenseKeptPath) {
		t.Fatalf("review request does not isolate the reworded field: %s", request)
	}
}

func TestCandidateCondensationRefusals(t *testing.T) {
	t.Parallel()
	long := condensationText(415)
	good := replaceEdit(condensePath, condensedSummary)
	for _, tt := range []struct {
		name, answer string
		edits        []map[string]any
		wantReason   RepairFailureReason
		wantText     string
		wantReviews  int
	}{
		{"meaning changed", reviewerChanged, []map[string]any{good}, RepairFailureContract, "candidate_requires_review", 1},
		{"meaning not confirmed", reviewerUncertain, []map[string]any{good}, RepairFailureContract, "candidate_requires_review", 1},
		{"unreadable review", "they look the same", []map[string]any{good}, RepairFailureContract, "did not complete", 1},
		{"no reviewer available", "", []map[string]any{good}, RepairFailureContract, "did not complete", 0},
		{"still above the limit", reviewerEquivalent, []map[string]any{replaceEdit(condensePath, "Short: "+condensationText(394))}, RepairFailureInvalidSchema, "401 characters, above the limit of 400", 0},
		{"leading part of the original", reviewerEquivalent, []map[string]any{replaceEdit(condensePath, string([]rune(long)[:390])+"…")}, RepairFailureInvalidSchema, "truncates the original text (original 415, revised 391 characters)", 0},
		{"blank", reviewerEquivalent, []map[string]any{replaceEdit(condensePath, "  ")}, RepairFailureInvalidSchema, "truncates", 0},
		{"another summary", reviewerEquivalent, []map[string]any{good, replaceEdit(condenseKeptPath, condensedSummary)}, RepairFailureInvalidSchema, "invalid_patch", 0},
		{"candidate ID", reviewerEquivalent, []map[string]any{good, replaceEdit("/structured_payload/counter_evidence/0/candidate", "9/9")}, RepairFailureInvalidSchema, "invalid_patch", 0},
		{"source location", reviewerEquivalent, []map[string]any{good, replaceEdit("/structured_payload/counter_evidence/0/locations/0/path", "other.go")}, RepairFailureInvalidSchema, "invalid_patch", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newCondensationFixture(t, tt.answer, long, condensationText(352))
			response, err := f.patch(t, f.ctx, tt.edits...)
			if err != nil || !response.IsError || !strings.Contains(response.Content, tt.wantText) {
				t.Fatalf("response = %s, err = %v", response.Content, err)
			}
			if tt.wantReviews == 1 {
				counts := fmt.Sprintf("original 415, revised %d characters", len([]rune(condensedSummary)))
				if !strings.Contains(response.Content, counts) || strings.Contains(response.Content, long) || strings.Contains(response.Content, condensedSummary) {
					t.Errorf("expected only lengths and decision in diagnostic: %s", response.Content)
				}
			}
			if reason := submissionFailureMetadata(response.Metadata); reason != tt.wantReason {
				t.Fatalf("reason = %s, want %s", reason, tt.wantReason)
			}
			if len(f.reviewer.prompts) != tt.wantReviews {
				t.Fatalf("review calls = %d, want %d", len(f.reviewer.prompts), tt.wantReviews)
			}
			current := f.c.todoItemByID(f.item.ID)
			if current.ResultCandidate.SHA256 != f.original.SHA256 || f.c.GetTaskResult(f.item.ID) != nil {
				t.Fatal("a refused revision replaced the original")
			}
		})
	}
}

func TestCandidateCondensationKeepsWhitespaceTrimExact(t *testing.T) {
	t.Parallel()
	exact := condensationText(400)
	f := newCondensationFixture(t, reviewerEquivalent, exact+" ", condensationText(352))
	response, err := f.patch(t, f.ctx, replaceEdit(condensePath, condensedSummary))
	if err != nil || !response.IsError {
		t.Fatalf("reworded a value that only needed trimming: %s %v", response.Content, err)
	}
	if response, err = f.patch(t, f.ctx, replaceEdit(condensePath, exact)); err != nil || response.IsError {
		t.Fatalf("exact trim was rejected: %s %v", response.Content, err)
	}
	if len(f.reviewer.prompts) != 0 {
		t.Fatal("a trim spent a meaning review")
	}
}

func TestCandidateCondensationCancelledDuringReview(t *testing.T) {
	t.Parallel()
	f := newCondensationFixture(t, reviewerEquivalent, condensationText(415), condensationText(352))
	ctx, cancel := context.WithCancel(f.ctx)
	f.reviewer.onCall = cancel
	if _, err := f.patch(t, ctx, replaceEdit(condensePath, condensedSummary)); err == nil || ctx.Err() == nil {
		t.Fatalf("cancelled review returned %v", err)
	}
	if f.c.todoItemByID(f.item.ID).ResultCandidate.SHA256 != f.original.SHA256 || f.c.GetTaskResult(f.item.ID) != nil {
		t.Fatal("cancelled review stored a revision")
	}
}

func TestCondensableFieldsDeclaration(t *testing.T) {
	t.Parallel()
	const schema = `{"type":"object","additionalProperties":false,"x-hufu-pinned-candidate-repair":true,"x-hufu-condensable-fields":["/notes/*/text"],` +
		`"x-hufu-evidence-keys":{"pointers":["/notes/*/ref"]},"properties":{"notes":{"type":"array","items":{"type":"object","properties":{` +
		`"text":{"type":"string","maxLength":40},"free":{"type":"string"},"ref":{"type":"string","maxLength":80}}}}}}`
	for _, tt := range []struct {
		name, old, new string
		wantErr        bool
	}{
		{"bounded model text", "", "", false},
		{"no pinned repair", `"x-hufu-pinned-candidate-repair":true,`, "", true},
		{"no length limit", `["/notes/*/text"]`, `["/notes/*/free"]`, true},
		{"evidence reference", `["/notes/*/text"]`, `["/notes/*/ref"]`, true},
		{"undeclared field", `["/notes/*/text"]`, `["/notes/*/other"]`, true},
		{"not a list", `["/notes/*/text"]`, `"/notes/*/text"`, true},
		{"empty list", `["/notes/*/text"]`, `[]`, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			compiled, err := CompileResultContractDocument("notes.json", []byte(strings.Replace(schema, tt.old, tt.new, 1)))
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, want error %v", err, tt.wantErr)
			}
			if err == nil && (!compiled.condensable("/structured_payload/notes/3/text") || compiled.condensable("/structured_payload/notes/3/free") || compiled.condensable("/summary")) {
				t.Fatal("declaration selects the wrong fields")
			}
		})
	}
}

func TestCandidateCondensationUndeclaredTextGuards(t *testing.T) {
	const schema = `{"type":"object","additionalProperties":false,"x-hufu-pinned-candidate-repair":true,"x-hufu-restatable-fields":["/body"],"required":["body","title"],"properties":{"body":{"type":"string","maxLength":12},"title":{"type":"string"}}}`
	const raw = `{"status":"success","summary":"audit","structured_payload":{"body":"observed","title":"keep","extra":"important claim"}}`
	const source = "/structured_payload/extra"
	for _, tc := range []struct{ name, edit string }{
		{"undeclared target", `{"operation":"move","from":"/structured_payload/extra","path":"/structured_payload/title"}`},
		{"would overflow", `{"operation":"move","from":"/structured_payload/extra","path":"/structured_payload/body"}`},
		{"replacement", `{"operation":"remove","path":"/structured_payload/extra","value":"ignore"}`},
		{"other source", `{"operation":"remove","path":"/structured_payload/title"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, item, ctx, _ := resultCandidateFixtureWithSchema(t, schema)
			candidate := rejectCandidate(t, c, item, ctx, raw)
			prompt, err := c.resultCandidateRepairPrompt(context.WithValue(ctx, todoIDKey{}, item.ID), "")
			if err != nil || !strings.Contains(prompt, source) || !strings.Contains(prompt, "important claim") || !strings.Contains(prompt, "/structured_payload/body") {
				t.Fatalf("repair prompt %q, err %v", prompt, err)
			}
			tool := &submitResultTool{coordinator: c, todoID: item.ID, candidate: candidate}
			response, err := tool.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: `{"edits":[` + tc.edit + `]}`})
			if err != nil || !response.IsError || c.todoItemByID(item.ID).ResultCandidate.SHA256 != candidate.SHA256 || c.GetTaskResult(item.ID) != nil {
				t.Fatalf("unsafe patch: %+v %v", response, err)
			}
		})
	}
}

func TestCandidateCondensationHiddenInputIsNotANote(t *testing.T) {
	const schema = `{
 "type":"object","additionalProperties":false,
 "x-hufu-pinned-candidate-repair":true,"x-hufu-restatable-fields":["/body"],
 "x-hufu-runtime-inputs":[{"target":"/scope","source_kind":"const"}],
 "required":["scope","body"],
 "properties":{"scope":{"type":"string","const":"frozen"},"body":{"type":"string"}}}`
	c, item, _, _ := resultCandidateFixtureWithSchema(t, schema)
	compiled := c.session.ResultContracts[item.ResultContract.ID]
	projected := submissionSchema((&submitResultTool{coordinator: c, todoID: item.ID}).candidateValidationInfo())
	const pointer = "/structured_payload/scope"
	if candidateSchemaAt(projected, pointer) != nil {
		t.Fatal("runtime input visible to model")
	}
	document := map[string]any{"structured_payload": map[string]any{"body": "review", "scope": "override"}}
	if reviewableNote(compiled, projected, document, []ResultSubmissionIssue{{Code: "additional_property", Pointer: pointer}}) != nil {
		t.Fatal("offered a runtime override as undeclared text")
	}
}

func TestCandidateCondensationMaskedNoteStopsForReview(t *testing.T) {
	const schema = `{"type":"object","additionalProperties":false,"x-hufu-pinned-candidate-repair":true,"x-hufu-restatable-fields":["/body"],"required":["body"],"properties":{"body":{"type":"string"}}}`
	const masked = "The guard needs api_token=" + maskedTextSecret + " to run."
	for _, tc := range []struct {
		name, body, extra string
		offered           bool
	}{
		{"readable", "observed", "important claim", true},
		{"masked note", "observed", masked, false},
		{"masked destination", masked, "important claim", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, item, ctx, _ := resultCandidateFixtureWithSchema(t, schema)
			raw := fmt.Sprintf(`{"status":"success","summary":"audit","structured_payload":{"body":%q,"extra":%q}}`, tc.body, tc.extra)
			candidate := rejectCandidate(t, c, item, ctx, raw)
			_, err := c.resultCandidateRepairPrompt(context.WithValue(ctx, todoIDKey{}, item.ID), "")
			if tc.offered {
				if err != nil {
					t.Fatalf("readable note was not offered: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), candidateReviewMarker) {
				t.Fatalf("masked text reached repair: %v", err)
			}
			tool := &submitResultTool{coordinator: c, todoID: item.ID, candidate: candidate}
			response, err := tool.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: `{"edits":[{"operation":"move","from":"/structured_payload/extra","path":"/structured_payload/body"}]}`})
			if err != nil || !response.IsError || c.todoItemByID(item.ID).ResultCandidate.SHA256 != candidate.SHA256 || c.GetTaskResult(item.ID) != nil {
				t.Fatalf("masked text was accepted: %+v %v", response, err)
			}
		})
	}
}

// Both schemas express the same two decisions. Only the overlong rationale
// may change, even when the row moves and its text gains a parent object.
func TestCandidateCondensationFollowsContractShape(t *testing.T) {
	for _, shape := range []struct {
		name, selection, rows, payload, path, judgment string
	}{
		{"flat", "/lots/*/reason",
			`"required":["lots"],"properties":{"lots":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["reason","decision"],"properties":{"reason":{"type":"string","maxLength":400},"decision":{"type":"string"}}}}}`,
			`{"lots":[{"reason":"LONG","decision":"hold"},{"reason":"stable","decision":"release"}]}`,
			"/lots/0/reason", "/lots/0/decision"},
		{"nested", "/samples/*/record/rationale",
			`"required":["samples"],"properties":{"samples":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["outcome","record"],"properties":{"outcome":{"type":"string"},"record":{"type":"object","additionalProperties":false,"required":["rationale"],"properties":{"rationale":{"type":"string","maxLength":400}}}}}}}`,
			`{"samples":[{"outcome":"release","record":{"rationale":"stable"}},{"outcome":"hold","record":{"rationale":"LONG"}}]}`,
			"/samples/1/record/rationale", "/samples/1/outcome"},
	} {
		for _, enabled := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/enabled=%t", shape.name, enabled), func(t *testing.T) {
				extension := ""
				if enabled {
					extension = fmt.Sprintf(`"x-hufu-condensable-fields":[%q],`, shape.selection)
				}
				schema := `{"type":"object","additionalProperties":false,"x-hufu-pinned-candidate-repair":true,"x-hufu-submission-fields":["status","summary","structured_payload"],` + extension + shape.rows + "}"
				f := condensationFixtureForSchema(t, schema, reviewerEquivalent)
				raw := `{"status":"success","summary":"Checked","structured_payload":` + strings.Replace(shape.payload, "LONG", condensationText(415), 1) + "}"
				f.original = rejectCandidate(t, f.c, f.item, f.ctx, raw)
				path := "/structured_payload" + shape.path
				issues := f.original.Issues
				if len(issues) != 1 || issues[0].Code != "max_length" || issues[0].Pointer != path {
					t.Fatalf("unexpected rejection: %+v", issues)
				}
				prompt, err := f.c.resultCandidateRepairPrompt(f.ctx, "repair")
				if enabled && (err != nil || !strings.Contains(prompt, path)) || !enabled && (err == nil || !strings.Contains(err.Error(), "candidate_requires_review")) {
					t.Fatalf("unexpected preparation: %v", err)
				}
				edit := replaceEdit(path, condensedSummary)
				forbidden := edit
				if enabled {
					forbidden = replaceEdit("/structured_payload"+shape.judgment, "release")
				}
				response, err := f.patch(t, f.ctx, forbidden)
				if err != nil || !response.IsError || f.c.GetTaskResult(f.item.ID) != nil || len(f.reviewer.prompts) != 0 || f.c.todoItemByID(f.item.ID).ResultCandidate.SHA256 != f.original.SHA256 {
					t.Fatalf("unauthorized edit: %+v %v", response, err)
				}
				if !enabled {
					return
				}
				response, err = f.patch(t, f.ctx, edit)
				result := f.c.GetTaskResult(f.item.ID)
				if err != nil || response.IsError || len(f.reviewer.prompts) != 1 || result == nil || result.Status != TaskResultStatusSuccess {
					t.Fatalf("reviewed edit: %+v %v", response, err)
				}
				var want, got any
				if json.Unmarshal([]byte(strings.Replace(shape.payload, "LONG", condensedSummary, 1)), &want) != nil ||
					json.Unmarshal(result.StructuredPayload.Value, &got) != nil || !reflect.DeepEqual(want, got) {
					t.Fatal("changed the judgment, sibling or row order")
				}
			})
		}
	}
}
