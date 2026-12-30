package team

import (
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"charm.land/fantasy"
)

const candidateTestSchema = `{"type":"object","additionalProperties":false,"x-hufu-pinned-candidate-repair":true,"x-hufu-submission-fields":["status","summary","structured_payload"],"required":["findings","summary"],"properties":{"summary":{"type":"string"},"limitations":{"type":"array","items":{"type":"string","maxLength":500}},"findings":{"type":"array","minItems":1,"items":{"type":"object","additionalProperties":false,"required":["claim","verdict"],"properties":{"claim":{"type":"string","maxLength":1200},"verdict":{"type":"string","enum":["supported","unverified"]}}}}}}`
const candidateMisplaced = `{"status":"success","summary":"audit","findings":[{"claim":"preserve the actual finding","verdict":"unverified"}],"structured_payload":{"summary":"review complete"}}`
const candidateMove = `{"edits":[{"operation":"move","from":"/findings","path":"/structured_payload/findings"}]}`

func resultCandidateFixture(t *testing.T) (*Coordinator, *TodoItem, context.Context, *uniqueRecordingJournal) {
	t.Helper()
	return resultCandidateFixtureWithSchema(t, candidateTestSchema)
}

func resultCandidateFixtureWithSchema(t *testing.T, schema string) (*Coordinator, *TodoItem, context.Context, *uniqueRecordingJournal) {
	t.Helper()
	c := newTestCoordinator(t)
	compiled, err := compileResultContractDocument("candidate.json", []byte(schema))
	if err != nil {
		t.Fatal(err)
	}
	c.session.ResultContracts = map[string]*CompiledResultContract{compiled.ID: compiled}
	ref := compiled.ref(true)
	item := c.taskTracker.TodoList().AddBatch([]TodoSpec{{Agent: "worker", Desc: "audit", Goal: "audit", ResultContract: &ref}})[0]
	journal := &uniqueRecordingJournal{}
	c.SetEventJournal(journal)
	if err := c.CommitTaskTransition(t.Context(), item.ID, TaskPending, TaskInProgress, "working", "", nil); err != nil {
		t.Fatal(err)
	}
	return c, item, occurrenceTestContext(c, item.ID, 1), journal
}

func rejectCandidate(t *testing.T, c *Coordinator, item *TodoItem, ctx context.Context, raw string) *ResultCandidate {
	t.Helper()
	response, err := (&submitResultTool{coordinator: c, todoID: item.ID}).Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: raw})
	if err != nil || !response.IsError || c.GetTaskResult(item.ID) != nil {
		t.Fatalf("rejection: %+v %v", response, err)
	}
	candidate := c.todoItemByID(item.ID).ResultCandidate
	if candidate == nil {
		t.Fatalf("candidate not persisted: %s", response.Content)
	}
	return cloneResultCandidate(candidate)
}

func TestResultCandidateRepairPreservesContentAndReplays(t *testing.T) {
	t.Parallel()
	for _, resume := range []bool{false, true} {
		t.Run(map[bool]string{false: "same_process", true: "crash_resume"}[resume], func(t *testing.T) {
			c, item, ctx, journal := resultCandidateFixture(t)
			candidate := rejectCandidate(t, c, item, ctx, candidateMisplaced)
			if resume {
				// Rebuild exclusively from durable events, not the live checkpoint.
				replayed := ReduceToTodoList(journal.events)
				if len(replayed) != 1 || replayed[0].ResultCandidate == nil || replayed[0].TypedResult != nil {
					t.Fatalf("bad candidate replay: %+v", replayed)
				}
				next := newTestCoordinator(t)
				next.session.Workspace = c.session.Workspace
				next.session.ResultContracts = c.session.ResultContracts
				next.SetSessionData(&SessionData{Tasks: replayed})
				c = next
				item = replayed[0]
				ctx = occurrenceTestContext(c, item.ID, 1)
			}
			tool := &submitResultTool{coordinator: c, todoID: item.ID, candidate: candidate}
			if !reflect.DeepEqual(tool.Info().Required, []string{"edits"}) {
				t.Fatal("repair still requires full report")
			}
			response, err := tool.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: candidateMove})
			if err != nil || response.IsError {
				t.Fatalf("repair failed: %s %v", response.Content, err)
			}
			result := c.GetTaskResult(item.ID)
			if result == nil || !strings.Contains(string(result.StructuredPayload.Value), "preserve the actual finding") || !strings.Contains(string(result.StructuredPayload.Value), "unverified") {
				t.Fatalf("result lost content: %+v", result)
			}
			if c.todoItemByID(item.ID).Status == TaskDone {
				t.Fatal("tool bypassed lifecycle verification")
			}
		})
	}
}

func TestResultCandidateLengthRepairPreservesFinding(t *testing.T) {
	t.Parallel()
	c, item, ctx, journal := resultCandidateFixture(t)
	limit := strings.Repeat("證", 1200)
	raw := `{"status":"success","summary":"audit","structured_payload":{"summary":"review","findings":[{"claim":"` + limit + ` ","verdict":"supported"},{"claim":"keep sibling","verdict":"unverified"}]}}`
	candidate := pinRejectedCandidate(t, c, item, ctx, raw)
	path := "/structured_payload/findings/0/claim"
	if len(candidate.Issues) != 1 || candidate.Issues[0].Pointer != path || candidate.Issues[0].Code != "max_length" || candidateMoveSourceAllowed(path, candidate.Issues) {
		t.Fatalf("unexpected repair authority: %+v", candidate.Issues)
	}
	if replayed := ReduceToTodoList(journal.events); len(replayed) != 1 || replayed[0].ResultCandidate.SHA256 != candidate.SHA256 {
		t.Fatal("oversized finding was not preserved for repair")
	}
	patch := func(value string) fantasy.ToolResponse {
		t.Helper()
		tool := &submitResultTool{coordinator: c, todoID: item.ID, candidate: cloneResultCandidate(c.todoItemByID(item.ID).ResultCandidate)}
		response, err := tool.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: `{"edits":[{"operation":"replace","path":"` + path + `","value":"` + value + `"}]}`})
		if err != nil {
			t.Fatal(err)
		}
		return response
	}
	for _, replacement := range []string{"No issue found.", limit[:len(limit)-len("證")], limit + "超"} {
		if response := patch(replacement); !response.IsError || c.GetTaskResult(item.ID) != nil {
			t.Fatal("accepted a replacement that changes the original claim")
		}
		if c.todoItemByID(item.ID).ResultCandidate.SHA256 != candidate.SHA256 {
			t.Fatal("rejected edit mutated the original candidate")
		}
	}
	if response := patch(limit); response.IsError {
		t.Fatal(response.Content)
	}
	payload := string(c.GetTaskResult(item.ID).StructuredPayload.Value)
	if !strings.Contains(payload, limit) || !strings.Contains(payload, "keep sibling") || !strings.Contains(payload, "unverified") {
		t.Fatal("lost valid finding content")
	}
}

func TestPinnedCandidateDiagnosesUnsupportedEdits(t *testing.T) {
	t.Parallel()
	schema := strings.Replace(candidateTestSchema, `"limitations":`, `
		"location":{"type":"object","additionalProperties":false,
			"properties":{"line":{"type":"number"},"match":{"type":"string"}},
			"oneOf":[{"required":["line"]},{"required":["match"]}]},
		"labels":{"type":"object","additionalProperties":{"type":"string","minLength":1,"maxLength":5}},
		"sources":{"type":"array","items":{"type":"object","additionalProperties":false,"properties":{"url":{"type":"string"}}}},
		"span":{"type":"object","additionalProperties":false,
			"properties":{"line":{"type":"number"},"match":{"type":"string"},"column":{"type":"number"}},
			"oneOf":[{"required":["line","match"]},{"required":["line","column"]}]},
		"backup":{"type":"object","additionalProperties":false,"properties":{"line":{"type":"string"},"column":{"type":"string"}}},
		"limitations":`, 1)
	const labelTrim = `{"edits":[{"operation":"replace","path":"/structured_payload/labels/gap~1name","value":"abc界界"}]}`
	const sourceMove = `{"edits":[{"operation":"move","from":"/structured_payload/url","path":"/structured_payload/sources/0/url"}]}`
	const lineMove = `{"edits":[{"operation":"move","from":"/structured_payload/location/line","path":"/structured_payload/backup/line"}]}`
	const columnMove = `{"edits":[{"operation":"move","from":"/structured_payload/span/column","path":"/structured_payload/backup/column"}]}`
	tests := []struct {
		name, fields, pointer, code, review, patch, accepted string
	}{
		{
			name: "overlapping exclusive alternatives", fields: `"location":{"line":42,"match":"keep"},`,
			pointer: "/structured_payload/location", code: "one_of_overlap", review: "multiple exclusive alternatives",
		},
		{
			name: "overlapping invalid alternative has no move destination", fields: `"location":{"line":"L42","match":"keep"},`,
			pointer: "/structured_payload/location", code: "one_of_overlap", review: "multiple exclusive alternatives",
		},
		{
			name: "moving a shared invalid field removes every alternative", fields: `"span":{"line":"L42","match":"keep","column":7},"backup":{},`,
			pointer: "/structured_payload/span", code: "one_of_overlap", review: "multiple exclusive alternatives",
		},
		{
			name: "undeclared field has no move destination", fields: `"unknown":"keep",`,
			pointer: "/structured_payload/unknown", code: "additional_property", review: "no declared destination",
		},
		{
			name: "move destination is inside an empty array", fields: `"url":"https://example.test","sources":[],`,
			pointer: "/structured_payload/url", code: "additional_property", review: "no declared destination",
		},
		{
			name: "map value requires rewriting", fields: `"labels":{"gap/name":"abc界界界"},`,
			pointer: "/structured_payload/labels/gap~1name", code: "max_length", review: "cannot be shortened",
		},
		{
			name: "whitespace-only map value trims below minLength", fields: `"labels":{"gap/name":"       "},`,
			pointer: "/structured_payload/labels/gap~1name", code: "max_length", review: "cannot be shortened",
		},
		{
			name: "map value permits lossless trimming", fields: `"labels":{"gap/name":" abc界界 "},"location":{"line":42},`,
			pointer: "/structured_payload/labels/gap~1name", code: "max_length", patch: labelTrim, accepted: `"abc界界"`,
		},
		{
			name: "undeclared field moves into an existing array element", fields: `"url":"https://example.test","sources":[{}],`,
			pointer: "/structured_payload/url", code: "additional_property", patch: sourceMove, accepted: `"sources":[{"url":"https://example.test"}]`,
		},
		{
			name: "overlap resolves by moving an invalid alternative", fields: `"location":{"line":"L42","match":"keep"},"backup":{},`,
			pointer: "/structured_payload/location", code: "one_of_overlap", patch: lineMove, accepted: `"backup":{"line":"L42"}`,
		},
		{
			name: "overlap resolves by moving an unshared invalid field", fields: `"span":{"line":42,"match":"keep","column":"C7"},"backup":{},`,
			pointer: "/structured_payload/span", code: "one_of_overlap", patch: columnMove, accepted: `"backup":{"column":"C7"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c, item, ctx, journal := resultCandidateFixtureWithSchema(t, schema)
			raw := `{"status":"success","summary":"audit","structured_payload":{` + tt.fields +
				`"summary":"review","findings":[{"claim":"keep this finding","verdict":"supported"}]}}`
			// Padding has one admissible edit, which the runtime would apply
			// itself. That case checks the worker's edit after an interrupted pin.
			pin := rejectCandidate
			if tt.patch == labelTrim {
				pin = pinRejectedCandidate
			}
			candidate := pin(t, c, item, ctx, raw)
			if !slices.ContainsFunc(candidate.Issues, func(issue ResultSubmissionIssue) bool {
				return issue.Code == tt.code && issue.Pointer == tt.pointer
			}) {
				t.Fatalf("candidate issues = %+v", candidate.Issues)
			}
			_, err := c.resultCandidateRepairPrompt(context.WithValue(ctx, todoIDKey{}, item.ID), "repair")
			if tt.review != "" {
				if err == nil || !strings.Contains(err.Error(), "candidate_requires_review: "+tt.pointer) || !strings.Contains(err.Error(), tt.review) {
					t.Fatalf("review diagnostic = %v", err)
				}
				replayed := ReduceToTodoList(journal.events)
				if len(replayed) != 1 || replayed[0].ResultCandidate == nil || replayed[0].ResultCandidate.SHA256 != candidate.SHA256 || replayed[0].TypedResult != nil {
					t.Fatal("review-required candidate was changed or admitted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			tool := &submitResultTool{coordinator: c, todoID: item.ID, candidate: candidate}
			response, err := tool.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: tt.patch})
			if err != nil || response.IsError {
				t.Fatalf("permitted edit failed: %s %v", response.Content, err)
			}
			replayed := ReduceToTodoList(journal.events)
			if len(replayed) != 1 || replayed[0].ResultCandidate == nil || !replayed[0].ResultCandidate.Prepared ||
				replayed[0].ResultCandidate.ParentSHA256 != candidate.SHA256 {
				t.Fatal("permitted edit did not preserve a replayable candidate")
			}
			result := c.GetTaskResult(item.ID)
			if result == nil || result.StructuredPayload == nil {
				t.Fatal("permitted edit did not admit a result")
			}
			payload := string(result.StructuredPayload.Value)
			if !strings.Contains(payload, tt.accepted) || !strings.Contains(payload, "keep this finding") ||
				strings.Contains(tt.fields, `"match":"keep"`) && !strings.Contains(payload, `"match":"keep"`) {
				t.Fatalf("permitted edit changed the accepted findings or value: %s", payload)
			}
		})
	}
}

func TestResultCandidateRejectsClaimErasure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, finding, limitation, path, replacement string
	}{
		{name: "oversized finding", finding: `"` + strings.Repeat("證", 1200) + `尾"`, limitation: `[]`, path: "/findings/0/claim", replacement: `"No issue found."`},
		{name: "limitation encoded as text", finding: `"keep finding"`, limitation: `"` + strings.Repeat("缺", 501) + `"`, path: "/limitations", replacement: `[]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, item, ctx, journal := resultCandidateFixture(t)
			raw := `{"status":"success","summary":"audit","structured_payload":{"summary":"review","limitations":` + tc.limitation + `,"findings":[{"claim":` + tc.finding + `,"verdict":"supported"}]}}`
			candidate := rejectCandidate(t, c, item, ctx, raw)
			patch := `{"edits":[{"operation":"replace","path":"/structured_payload` + tc.path + `","value":` + tc.replacement + `}]}`
			tool := &submitResultTool{coordinator: c, todoID: item.ID, candidate: candidate}
			response, err := tool.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: patch})
			if err != nil || !response.IsError || !response.StopTurn || c.GetTaskResult(item.ID) != nil {
				t.Fatalf("claim-erasing edit did not stop repair: %+v, %v", response, err)
			}
			replayed := ReduceToTodoList(journal.events)
			if len(replayed) != 1 || replayed[0].ResultCandidate == nil || replayed[0].ResultCandidate.SHA256 != candidate.SHA256 || replayed[0].TypedResult != nil {
				t.Fatal("rejected edit changed the durable candidate or result")
			}
		})
	}
}

func TestResultCandidateLegacyRepairCanWrapScalar(t *testing.T) {
	t.Parallel()
	schema := strings.Replace(candidateTestSchema, `"x-hufu-pinned-candidate-repair":true,`, "", 1)
	c, item, ctx, _ := resultCandidateFixtureWithSchema(t, schema)
	raw := `{"status":"completed_with_gaps","summary":"audit","structured_payload":{"summary":"review","limitations":"missing source","findings":[{"claim":"keep finding","verdict":"supported"}]}}`
	candidate := rejectCandidate(t, c, item, ctx, raw)
	tool := &submitResultTool{coordinator: c, todoID: item.ID, candidate: candidate}
	response, err := tool.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: `{"edits":[{"operation":"replace","path":"/structured_payload/limitations","value":["missing source"]}]}`})
	if err != nil || response.IsError {
		t.Fatalf("legacy type repair: %s, %v", response.Content, err)
	}
	if result := c.GetTaskResult(item.ID); result == nil || result.StructuredPayload == nil || !strings.Contains(string(result.StructuredPayload.Value), `"limitations":["missing source"]`) {
		t.Fatalf("legacy repair did not retain the limitation: %+v", result)
	}
}

func TestResultCandidateStopsRepairWhenReportExceedsPreservationLimit(t *testing.T) {
	t.Parallel()
	for name, raw := range map[string]string{
		"oversized claim":                     `{"status":"success","summary":"audit","structured_payload":{"summary":"review","findings":[{"claim":"` + strings.Repeat("x", resultCandidateMaxBytes) + `","verdict":"supported"}]}}`,
		"normalization shrinks raw arguments": strings.Repeat(" ", resultCandidateMaxBytes) + strings.Replace(candidateMisplaced, `"success"`, `"SUCCESS"`, 1),
		"sequence substitutes arguments":      strings.Repeat(" ", resultCandidateMaxBytes) + `{}`,
	} {
		t.Run(name, func(t *testing.T) {
			c, item, ctx, _ := resultCandidateFixture(t)
			ctx = context.WithValue(ctx, protocolRepairExecutionKey{}, true)
			if name == "sequence substitutes arguments" {
				var substitute map[string]any
				if err := json.Unmarshal([]byte(candidateMisplaced), &substitute); err != nil {
					t.Fatal(err)
				}
				sequence := newTaskToolSequenceWithBindings([]string{submitResultToolName}, []map[string]any{substitute}, "", nil, nil, []bool{true}, nil)
				ctx = context.WithValue(ctx, taskToolSequenceKey{}, sequence)
			}
			tool := &policyGatedTool{coordinator: c, inner: &submitResultTool{coordinator: c, todoID: item.ID}}
			response, err := tool.Run(ctx, fantasy.ToolCall{ID: "review", Name: submitResultToolName, Input: raw})
			if err != nil || !response.IsError || !response.StopTurn || submissionFailureMetadata(response.Metadata) != RepairFailureContract {
				t.Fatalf("unpreservable report left correction open: reason=%s, err=%v", submissionFailureMetadata(response.Metadata), err)
			}
			if c.GetTaskResult(item.ID) != nil || c.todoItemByID(item.ID).ResultCandidate != nil {
				t.Fatal("unpreservable report was committed or partially retained")
			}
		})
	}
}

func TestResultCandidateStopsOnlyPinnedModeWhenInputCannotBeCaptured(t *testing.T) {
	t.Parallel()
	legacy := strings.Replace(candidateTestSchema, `"x-hufu-pinned-candidate-repair":true,`, "", 1)
	for _, tc := range []struct {
		name, schema string
		want         RepairFailureReason
	}{
		{"pinned", candidateTestSchema, RepairFailureContract},
		{"legacy", legacy, RepairFailureInvalidSchema},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, item, ctx, journal := resultCandidateFixtureWithSchema(t, tc.schema)
			tool := &submitResultTool{coordinator: c, todoID: item.ID}
			response, err := tool.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: `{"status":"success",`})
			if err != nil || !response.IsError || response.StopTurn != (tc.want == RepairFailureContract) || submissionFailureMetadata(response.Metadata) != tc.want {
				t.Fatalf("incorrect uncapturable submission disposition: %+v, %v", response, err)
			}
			replayed := ReduceToTodoList(journal.events)
			if len(replayed) != 1 || replayed[0].ResultCandidate != nil || replayed[0].TypedResult != nil || c.GetTaskResult(item.ID) != nil {
				t.Fatal("uncapturable submission published candidate or result state")
			}
		})
	}
}

func TestPinnedResultCandidateRejectsFullSubmission(t *testing.T) {
	t.Parallel()
	c, item, ctx, _ := resultCandidateFixture(t)
	candidate := rejectCandidate(t, c, item, ctx, candidateMisplaced)
	for _, raw := range []string{
		`{"status":"success","summary":"audit","structured_payload":{"summary":"review","findings":[{"claim":"different finding","verdict":"supported"}]}}`,
		candidateMisplaced,
	} {
		tool := &submitResultTool{coordinator: c, todoID: item.ID}
		response, err := tool.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: raw})
		if err != nil || !response.IsError || submissionFailureMetadata(response.Metadata) != RepairFailureContract || c.GetTaskResult(item.ID) != nil {
			t.Fatalf("full submission bypassed the candidate: %+v %v", response, err)
		}
		if c.todoItemByID(item.ID).ResultCandidate.SHA256 != candidate.SHA256 {
			t.Fatal("full submission changed the original candidate")
		}
	}
}

func TestResultCandidateRejectsUnsafeEdits(t *testing.T) {
	t.Parallel()
	for name, patch := range map[string]string{
		"remove":            `{"edits":[{"operation":"remove","path":"/findings"}]}`,
		"replace_valid":     `{"edits":[{"operation":"replace","path":"/summary","value":"different"}]}`,
		"overwrite":         `{"edits":[{"operation":"move","from":"/findings","path":"/structured_payload/summary"}]}`,
		"runtime_field":     `{"edits":[{"operation":"move","from":"/findings","path":"/task_id"}]}`,
		"full_resubmission": candidateMisplaced,
		"duplicate_keys":    `{"edits":[],"edits":[{"operation":"move","from":"/findings","path":"/structured_payload/findings"}]}`,
		"overlapping_edits": `{"edits":[{"operation":"move","from":"/findings","path":"/structured_payload/findings"},{"operation":"add","path":"/structured_payload/findings","value":[]}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			c, item, ctx, _ := resultCandidateFixture(t)
			candidate := rejectCandidate(t, c, item, ctx, candidateMisplaced)
			response, err := (&submitResultTool{coordinator: c, todoID: item.ID, candidate: candidate}).Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: patch})
			if err != nil || !response.IsError || c.GetTaskResult(item.ID) != nil {
				t.Fatalf("unsafe edit accepted: %+v %v", response, err)
			}
			if c.todoItemByID(item.ID).ResultCandidate.SHA256 != candidate.SHA256 {
				t.Fatal("unsafe edit mutated original draft")
			}
		})
	}
}

func TestCandidateMovePreservesNumbersAndValidFields(t *testing.T) {
	t.Parallel()
	raw := `{"misplaced":{"count":9007199254740993,"fraction":1.234567890123456789},"structured_payload":{},"summary":"unchanged"}`
	value, err := decodeResultContractJSON([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	document := value.(map[string]any)
	schema := map[string]any{"properties": map[string]any{"structured_payload": map[string]any{"properties": map[string]any{"misplaced": map[string]any{"type": "object"}}}}}
	err = applyCandidateEditForTest(document, resultCandidateEdit{Operation: "move", From: "/misplaced", Path: "/structured_payload/misplaced"}, []ResultSubmissionIssue{{Code: "additional_property", Pointer: "/misplaced"}}, schema, true)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(document, json.Deterministic(true))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"count":9007199254740993`, `"fraction":1.234567890123456789`, `"summary":"unchanged"`} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("move changed data: %s", data)
		}
	}
}

func TestResultCandidateRejectsStaleBindings(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"branch", "inputs", "contract", "attempt", "content", "newer_candidate", "stale_lease"} {
		t.Run(change, func(t *testing.T) {
			c, item, ctx, _ := resultCandidateFixture(t)
			candidate := rejectCandidate(t, c, item, ctx, candidateMisplaced)
			switch change {
			case "branch":
				candidate.BranchID = "other"
			case "inputs":
				candidate.InputsHash = "other"
			case "contract":
				candidate.ContractHash = "other"
			case "attempt":
				candidate.Attempt++
			case "content":
				store, err := NewFileArtifactStore(c.session.Workspace, c.session.Workspace)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(store.root, "data", candidate.ArtifactID), []byte(`{}`), 0o600); err != nil {
					t.Fatal(err)
				}
			case "newer_candidate":
				if _, err := c.saveResultCandidate(ctx, item.ID, candidateMisplaced, candidate.Issues, false, candidate); err != nil {
					t.Fatal(err)
				}
			case "stale_lease":
				c.setCurrentTaskAttempt(item.ID, 2)
			}
			response, err := (&submitResultTool{coordinator: c, todoID: item.ID, candidate: candidate}).Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: candidateMove})
			if err != nil || !response.IsError || c.GetTaskResult(item.ID) != nil {
				t.Fatalf("stale candidate accepted: %+v %v", response, err)
			}
		})
	}
}

func TestResultCandidateAppendFailureLeavesProjectionUntouched(t *testing.T) {
	t.Parallel()
	c, item, ctx, _ := resultCandidateFixture(t)
	c.SetEventJournal(failingJournal{err: errors.New("disk unavailable")})
	response, err := (&submitResultTool{coordinator: c, todoID: item.ID}).Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: candidateMisplaced})
	if err != nil || !response.IsError || submissionFailureMetadata(response.Metadata) != RepairFailureCommit ||
		c.todoItemByID(item.ID).ResultCandidate != nil || c.GetTaskResult(item.ID) != nil {
		t.Fatalf("append failure was not retained as a commit failure: reason=%s, err=%v", submissionFailureMetadata(response.Metadata), err)
	}
	if c.occurrenceController(item.ID).snapshot().reserved {
		t.Fatal("failed append leaked reservation")
	}
}

func TestResultCandidateRejectsEditChangedByPersistenceRedaction(t *testing.T) {
	t.Parallel()
	legacySchema := strings.Replace(candidateTestSchema, `"x-hufu-pinned-candidate-repair":true,`, "", 1)
	for _, tc := range []struct{ name, schema string }{{"pinned", candidateTestSchema}, {"legacy", legacySchema}} {
		t.Run(tc.name, func(t *testing.T) { testResultCandidateRedaction(t, tc.schema) })
	}
}

func testResultCandidateRedaction(t *testing.T, schema string) {
	t.Helper()
	c, item, ctx, journal := resultCandidateFixtureWithSchema(t, schema)
	raw := `{"status":"success","summary":"audit","structured_payload":{"summary":"review","findings":[{"verdict":"supported"}]}}`
	candidate := rejectCandidate(t, c, item, ctx, raw)
	patch := `{"edits":[{"operation":"add","path":"/structured_payload/findings/0/claim","value":"Authorization: Bearer ` + "redaction-fixture-only" + `"}]}`
	response, err := (&submitResultTool{coordinator: c, todoID: item.ID, candidate: candidate}).Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: patch})
	if err != nil || !response.IsError || submissionFailureMetadata(response.Metadata) != RepairFailureInvalidSchema || c.GetTaskResult(item.ID) != nil {
		t.Fatalf("edit that redacts differently was admitted: reason=%s, err=%v", submissionFailureMetadata(response.Metadata), err)
	}
	replayed := ReduceToTodoList(journal.events)
	if len(replayed) != 1 || replayed[0].ResultCandidate == nil || replayed[0].ResultCandidate.SHA256 != candidate.SHA256 || replayed[0].ResultCandidate.Prepared {
		t.Fatal("persistence changed the original candidate or prepared a different result")
	}
}

func TestResultCandidatePartialCorrectionCreatesVersion(t *testing.T) {
	t.Parallel()
	t.Run("pinned", func(t *testing.T) { testResultCandidatePartialCorrection(t, true) })
	t.Run("legacy", func(t *testing.T) { testResultCandidatePartialCorrection(t, false) })
}

func testResultCandidatePartialCorrection(t *testing.T, pinned bool) {
	t.Helper()
	schema := candidateTestSchema
	if !pinned {
		schema = strings.Replace(schema, `"x-hufu-pinned-candidate-repair":true,`, "", 1)
	}
	c, item, ctx, _ := resultCandidateFixtureWithSchema(t, schema)
	raw := strings.Replace(candidateMisplaced, `"unverified"`, `"unknown"`, 1)
	candidate := rejectCandidate(t, c, item, ctx, raw)
	response, err := (&submitResultTool{coordinator: c, todoID: item.ID, candidate: candidate}).Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: candidateMove})
	if err != nil || !response.IsError || c.GetTaskResult(item.ID) != nil {
		t.Fatalf("bad partial patch: %+v %v", response, err)
	}
	next := c.todoItemByID(item.ID).ResultCandidate
	if next.Version != 2 || next.ParentSHA256 != candidate.SHA256 {
		t.Fatal("candidate version chain missing")
	}
	patch := `{"edits":[{"operation":"replace","path":"/structured_payload/findings/0/verdict","value":"unverified"}]}`
	response, err = (&submitResultTool{coordinator: c, todoID: item.ID, candidate: cloneResultCandidate(next)}).Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: patch})
	if err != nil || response.IsError != pinned {
		t.Fatalf("second patch (pinned=%t): %s %v", pinned, response.Content, err)
	}
	if pinned && (c.GetTaskResult(item.ID) != nil || c.todoItemByID(item.ID).ResultCandidate.SHA256 != next.SHA256) {
		t.Fatal("rejected enum edit changed the pinned successor")
	}
}

func TestResultCandidateRepairOptInMustBeBoolean(t *testing.T) {
	t.Parallel()
	raw := strings.Replace(candidateTestSchema, `"x-hufu-pinned-candidate-repair":true`, `"x-hufu-pinned-candidate-repair":"true"`, 1)
	if _, err := compileResultContractDocument("candidate.json", []byte(raw)); err == nil {
		t.Fatal("accepted a non-boolean pinned repair declaration")
	}
}

func TestResultSubmissionFieldsAndDiagnostics(t *testing.T) {
	t.Parallel()
	c, item, _, _ := resultCandidateFixture(t)
	info := (&submitResultTool{coordinator: c, todoID: item.ID}).Info()
	if len(info.Parameters) != 3 || info.Parameters["findings"] != nil {
		t.Fatal("unneeded outer fields still advertised")
	}
	issues, truncated, err := resultSubmissionIssues(candidateMisplaced, info)
	if err != nil || truncated || len(issues) != 2 {
		t.Fatalf("diagnostics: %+v %t %v", issues, truncated, err)
	}
	data, _ := json.Marshal(issues)
	for _, want := range []string{"additional_property", "missing_property", "/findings", "/structured_payload/findings"} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("missing diagnostic %s: %s", want, data)
		}
	}
	for _, fields := range []string{`[]`, `["status","summary","structured_payload","task_id"]`, `["status","summary","structured_payload","summary"]`} {
		raw := strings.Replace(candidateTestSchema, `["status","summary","structured_payload"]`, fields, 1)
		if _, err := compileResultContractDocument("bad.json", []byte(raw)); err == nil {
			t.Fatal("invalid submission projection accepted")
		}
	}
}

func TestCandidateConcurrentSubmissionAcceptsOnce(t *testing.T) {
	t.Parallel()
	c, item, ctx, _ := resultCandidateFixture(t)
	taskID := item.ID
	candidate := rejectCandidate(t, c, item, ctx, candidateMisplaced)
	responses := make(chan fantasy.ToolResponse, 2)
	var group sync.WaitGroup
	for range 2 {
		group.Go(func() {
			response, err := (&submitResultTool{coordinator: c, todoID: taskID, candidate: cloneResultCandidate(candidate)}).Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: candidateMove})
			if err != nil {
				t.Error(err)
			}
			responses <- response
		})
	}
	group.Wait()
	close(responses)
	successes := 0
	for response := range responses {
		if !response.IsError {
			successes++
		}
	}
	if successes != 1 || c.GetTaskResult(taskID) == nil {
		t.Fatalf("accepted %d concurrent submissions", successes)
	}
}

func TestCandidateDiagnosticsRetainLargeCollectionMembership(t *testing.T) {
	t.Parallel()
	c, _, item, plans := fixedCollectionFixture(t, 150)
	tool := &submitResultTool{coordinator: c, todoID: item.ID}
	key := plans[0].rows[149].Key
	raw := `{"status":"success","summary":"audit","structured_payload":` + fixedCollectionSubmission(t, plans[0], func(rows map[string]any) {
		rows[key].(map[string]any)["state"] = "invalid"
	}) + `}`
	issues, truncated, err := resultSubmissionIssues(raw, tool.candidateValidationInfo())
	if err != nil || truncated || len(issues) != 1 || issues[0].Code != "invalid_enum" || issues[0].Pointer != "/structured_payload/decisions/"+escapeJSONPointerToken(key)+"/state" {
		t.Fatalf("lost authoritative collection diagnostic: %+v %t %v", issues, truncated, err)
	}
}

func TestCandidateToolResolutionPinsValidatedVersion(t *testing.T) {
	t.Parallel()
	for _, mode := range []WorkerToolResolutionMode{WorkerToolResolutionResultRepair, WorkerToolResolutionResume} {
		t.Run(string(mode), func(t *testing.T) {
			c, item, ctx, _ := resultCandidateFixture(t)
			candidate := rejectCandidate(t, c, item, ctx, candidateMisplaced)
			request := WorkerToolResolutionRequest{Task: taskDefFromTodoItem(c.todoItemByID(item.ID)), TodoID: item.ID, Mode: mode}
			resolved, err := c.ToolResolver().ResolveTaskTools(ctx, c.session.Agents["worker"], request)
			if err != nil {
				t.Fatal(err)
			}
			if len(resolved.Tools) != 1 || !reflect.DeepEqual(resolved.Tools[0].Info().Required, []string{"edits"}) {
				t.Fatalf("repair tools were not restricted: %v", resolved.Names)
			}
			current := c.todoItemByID(item.ID)
			current.ResultCandidate = cloneResultCandidate(candidate)
			current.ResultCandidate.ContractHash = "changed"
			if err := c.taskTracker.TodoList().TryApplyProjectedItem(current); err != nil {
				t.Fatal(err)
			}
			if _, err := c.ToolResolver().ResolveTaskTools(ctx, c.session.Agents["worker"], request); err == nil {
				t.Fatal("stale candidate advertised to a model")
			}
		})
	}
}

func TestCandidateMoveBuildsOnlyMissingDeclaredContainers(t *testing.T) {
	t.Parallel()
	for _, shape := range []string{"missing", "existing_scalar", "undeclared"} {
		t.Run(shape, func(t *testing.T) {
			value, err := decodeResultContractJSON([]byte(`{"row_a":{"state":"uncertain"},"row_b":{"state":"accept"},"structured_payload":{}}`))
			if err != nil {
				t.Fatal(err)
			}
			document := value.(map[string]any)
			rows := map[string]any{"type": "object", "properties": map[string]any{"row_a": map[string]any{"type": "object"}, "row_b": map[string]any{"type": "object"}}}
			schema := map[string]any{"properties": map[string]any{"structured_payload": map[string]any{"type": "object", "properties": map[string]any{"decisions": rows}}}}
			if shape == "existing_scalar" {
				document["structured_payload"].(map[string]any)["decisions"] = "keep"
			}
			if shape == "undeclared" {
				schema = map[string]any{}
			}
			issues := []ResultSubmissionIssue{{Code: "additional_property", Pointer: "/row_a"}, {Code: "additional_property", Pointer: "/row_b"}, {Code: "missing_property", Pointer: "/structured_payload/decisions"}}
			for _, key := range []string{"row_a", "row_b"} {
				err = applyCandidateEditForTest(document, resultCandidateEdit{Operation: "move", From: "/" + key, Path: "/structured_payload/decisions/" + key}, issues, schema, true)
				if shape != "missing" {
					if err == nil {
						t.Fatal("move overwrote or invented a parent")
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			encoded, err := json.Marshal(document, json.Deterministic(true))
			if err != nil {
				t.Fatal(err)
			}
			if string(encoded) != `{"structured_payload":{"decisions":{"row_a":{"state":"uncertain"},"row_b":{"state":"accept"}}}}` {
				t.Fatalf("move changed collection content: %s", encoded)
			}
		})
	}
}

func TestCandidateMoveRejectsAliasedArrayPointers(t *testing.T) {
	t.Parallel()
	for _, index := range []string{"+0", "-0", "00"} {
		t.Run(index, func(t *testing.T) {
			// An alternate spelling of the same array index must not evade
			// the overlap check and move an object into its own descendant.
			const raw = `{"rows":[{"findings":{"wrong":true,"sub":{}}}]}`
			value, err := decodeResultContractJSON([]byte(raw))
			if err != nil {
				t.Fatal(err)
			}
			const shape = `{"properties":{"rows":{"type":"array","items":{"properties":{"findings":{"type":"object","properties":{"sub":{"type":"object","properties":{"findings":{"type":"object"}}}}}}}}}}`
			schema, err := decodeResultContractJSON([]byte(shape))
			if err != nil {
				t.Fatal(err)
			}
			err = applyCandidateEditForTest(value.(map[string]any), resultCandidateEdit{Operation: "move", From: "/rows/0/findings", Path: "/rows/" + index + "/findings/sub/findings"}, []ResultSubmissionIssue{{Code: "additional_property", Pointer: "/rows/0/findings/wrong"}}, schema.(map[string]any), true)
			if err == nil {
				t.Fatal("aliased pointer bypassed overlap protection")
			}
			before, _ := decodeResultContractJSON([]byte(raw))
			if !reflect.DeepEqual(value, before) {
				t.Fatal("rejected move changed content")
			}
		})
	}
}

func TestPreparedCandidateAppendFailureCannotCommit(t *testing.T) {
	t.Parallel()
	c, item, ctx, _ := resultCandidateFixture(t)
	candidate := rejectCandidate(t, c, item, ctx, candidateMisplaced)
	c.SetEventJournal(failingJournal{err: errors.New("storage unavailable")})
	response, err := (&submitResultTool{coordinator: c, todoID: item.ID, candidate: candidate}).Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: candidateMove})
	if err != nil || !response.IsError || submissionFailureMetadata(response.Metadata) != RepairFailureCommit {
		t.Fatalf("response=%+v err=%v", response, err)
	}
	if c.GetTaskResult(item.ID) != nil || c.todoItemByID(item.ID).ResultCandidate.SHA256 != candidate.SHA256 || c.occurrenceController(item.ID).snapshot().reserved {
		t.Fatal("failed prepared append published a result or leaked reservation")
	}
}

func TestPinnedCandidateRemoveNullAdditionalProperty(t *testing.T) {
	t.Parallel()
	c, item, ctx, _ := resultCandidateFixture(t)
	const raw = `{"status":"success","summary":"audit","structured_payload":{"summary":"review","requests_note_omitted":null,"findings":[{"claim":"keep","verdict":"supported"}]}}`
	candidate := pinRejectedCandidate(t, c, item, ctx, raw)
	if _, err := c.resultCandidateRepairPrompt(context.WithValue(ctx, todoIDKey{}, item.ID), "repair"); err != nil {
		t.Fatalf("expected null additional_property to enter repair, got: %v", err)
	}
	info := (&submitResultTool{coordinator: c, todoID: item.ID, candidate: candidate}).Info()
	editsProp, _ := info.Parameters["edits"].(map[string]any)["items"].(map[string]any)["properties"].(map[string]any)
	ops, _ := editsProp["operation"].(map[string]any)["enum"].([]string)
	if !slices.Contains(ops, "remove") {
		t.Fatalf("patch tool operations = %v, want remove", ops)
	}
	resp, err := (&submitResultTool{coordinator: c, todoID: item.ID, candidate: candidate}).Run(ctx, fantasy.ToolCall{
		Name: submitResultToolName, Input: `{"edits":[{"operation":"remove","path":"/structured_payload/requests_note_omitted"}]}`,
	})
	if err != nil || resp.IsError {
		t.Fatalf("remove null additional_property failed: %s %v", resp.Content, err)
	}
	res := c.GetTaskResult(item.ID)
	if res == nil || res.StructuredPayload == nil || strings.Contains(string(res.StructuredPayload.Value), "requests_note_omitted") {
		t.Fatalf("admitted payload = %+v", res)
	}

	fullSchema := submissionSchema((&submitResultTool{coordinator: c, todoID: item.ID}).candidateValidationInfo())
	for name, tc := range map[string]struct {
		doc    string
		issues []ResultSubmissionIssue
		edit   resultCandidateEdit
	}{
		"empty string":     {`{"structured_payload":{"extra":""}}`, []ResultSubmissionIssue{{Code: "additional_property", Pointer: "/structured_payload/extra"}}, resultCandidateEdit{Operation: "remove", Path: "/structured_payload/extra"}},
		"false":            {`{"structured_payload":{"extra":false}}`, []ResultSubmissionIssue{{Code: "additional_property", Pointer: "/structured_payload/extra"}}, resultCandidateEdit{Operation: "remove", Path: "/structured_payload/extra"}},
		"zero":             {`{"structured_payload":{"extra":0}}`, []ResultSubmissionIssue{{Code: "additional_property", Pointer: "/structured_payload/extra"}}, resultCandidateEdit{Operation: "remove", Path: "/structured_payload/extra"}},
		"empty array":      {`{"structured_payload":{"extra":[]}}`, []ResultSubmissionIssue{{Code: "additional_property", Pointer: "/structured_payload/extra"}}, resultCandidateEdit{Operation: "remove", Path: "/structured_payload/extra"}},
		"empty object":     {`{"structured_payload":{"extra":{}}}`, []ResultSubmissionIssue{{Code: "additional_property", Pointer: "/structured_payload/extra"}}, resultCandidateEdit{Operation: "remove", Path: "/structured_payload/extra"}},
		"declared null":    {`{"structured_payload":{"summary":null}}`, []ResultSubmissionIssue{{Code: "additional_property", Pointer: "/structured_payload/summary"}}, resultCandidateEdit{Operation: "remove", Path: "/structured_payload/summary"}},
		"non additional":   {`{"structured_payload":{"extra":null}}`, []ResultSubmissionIssue{{Code: "invalid_type", Pointer: "/structured_payload/extra"}}, resultCandidateEdit{Operation: "remove", Path: "/structured_payload/extra"}},
		"remove with from": {`{"structured_payload":{"extra":null}}`, []ResultSubmissionIssue{{Code: "additional_property", Pointer: "/structured_payload/extra"}}, resultCandidateEdit{Operation: "remove", Path: "/structured_payload/extra", From: "/structured_payload/other"}},
		"remove with val":  {`{"structured_payload":{"extra":null}}`, []ResultSubmissionIssue{{Code: "additional_property", Pointer: "/structured_payload/extra"}}, resultCandidateEdit{Operation: "remove", Path: "/structured_payload/extra", Value: []byte(`null`)}},
	} {
		t.Run("reject_"+name, func(t *testing.T) {
			docVal, _ := decodeResultContractJSON([]byte(tc.doc))
			if err := applyCandidateEditForTest(docVal.(map[string]any), tc.edit, tc.issues, fullSchema, true); err == nil {
				t.Fatalf("expected remove rejection for %s", name)
			}
		})
	}

	c2, item2, ctx2, _ := resultCandidateFixture(t)
	rejectCandidate(t, c2, item2, ctx2, `{"status":"success","summary":"audit","structured_payload":{"summary":"review","requests_note_omitted":null,"requests_note":"keep","findings":[{"claim":"keep","verdict":"supported"}]}}`)
	if _, err := c2.resultCandidateRepairPrompt(context.WithValue(ctx2, todoIDKey{}, item2.ID), "repair"); err == nil || !strings.Contains(err.Error(), "candidate_requires_review") {
		t.Fatalf("expected review stop when non-null additional_property accompanies null key, got: %v", err)
	}
}

func TestResultCandidateWrapsOnlyUnchangedObject(t *testing.T) {
	t.Parallel()
	c, item, ctx, journal := resultCandidateFixture(t)
	const finding = `{"claim":"keep me","verdict":"unverified"}`
	candidate := pinRejectedCandidate(t, c, item, ctx, `{"status":"success","summary":"audit","structured_payload":{"summary":"review","findings":`+finding+`}}`)
	replayed := ReduceToTodoList(journal.events)
	if len(replayed) != 1 || replayed[0].ResultCandidate == nil || replayed[0].ResultCandidate.SHA256 != candidate.SHA256 {
		t.Fatal("lost rejected object on replay")
	}
	tool := &submitResultTool{coordinator: c, todoID: item.ID, candidate: replayed[0].ResultCandidate}
	for _, value := range []string{`[]`, `[{"claim":"keep me","verdict":"supported"}]`, "[" + finding + "," + finding + "]", "[" + finding + "]"} {
		response, err := tool.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: `{"edits":[{"operation":"replace","path":"/structured_payload/findings","value":` + value + `}]}`})
		wantSuccess := value == "["+finding+"]"
		if err != nil || response.IsError == wantSuccess || (c.GetTaskResult(item.ID) != nil) != wantSuccess {
			t.Fatalf("wrap %s: %s %v", value, response.Content, err)
		}
		if !wantSuccess && c.todoItemByID(item.ID).ResultCandidate.SHA256 != candidate.SHA256 {
			t.Fatal("invalid wrapper changed the preserved candidate")
		}
	}
}

// A model whose instructions ask for a status and summary on every submission
// repeats them beside its edits. They describe the repair, not the result.
func TestResultCandidateEditsMayCarrySubmissionFields(t *testing.T) {
	t.Parallel()
	edits := strings.TrimSuffix(candidateMove, "}")
	for _, tc := range []struct {
		name, patch string
		preserved   string
		accept      bool
	}{
		{"edits only", candidateMove, TaskResultStatusSuccess, true},
		{"same status and a repair note", edits + `,"status":"success","summary":"moved the findings"}`, TaskResultStatusSuccess, true},
		{"success describes the repair", edits + `,"status":"success"}`, TaskResultStatusCompletedWithGaps, true},
		{"different status", edits + `,"status":"completed_with_gaps"}`, TaskResultStatusSuccess, false},
		{"replacement payload", edits + `,"structured_payload":{"summary":"other","findings":[]}}`, TaskResultStatusSuccess, false},
		{"fields without edits", `{"status":"success","summary":"moved the findings"}`, TaskResultStatusSuccess, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, item, ctx, _ := resultCandidateFixture(t)
			candidate := rejectCandidate(t, c, item, ctx, strings.Replace(candidateMisplaced, `"success"`, `"`+tc.preserved+`"`, 1))
			resolved, err := c.ToolResolver().ResolveTaskTools(ctx, c.session.Agents["worker"], WorkerToolResolutionRequest{
				Task: taskDefFromTodoItem(c.todoItemByID(item.ID)), TodoID: item.ID, Mode: WorkerToolResolutionResultRepair})
			if err != nil || len(resolved.Tools) != 1 {
				t.Fatalf("resolve repair tool: %v %v", resolved, err)
			}
			response, err := resolved.Tools[0].Run(ctx, fantasy.ToolCall{ID: "repair", Name: submitResultToolName, Input: tc.patch})
			if err != nil {
				t.Fatal(err)
			}
			result := c.GetTaskResult(item.ID)
			if !tc.accept {
				if !response.IsError || result != nil || c.todoItemByID(item.ID).ResultCandidate.SHA256 != candidate.SHA256 {
					t.Fatalf("unsafe repair accepted or candidate changed: %+v", response)
				}
				return
			}
			if response.IsError || result == nil || result.Status != tc.preserved || result.Summary != "audit" ||
				!strings.Contains(string(result.StructuredPayload.Value), "preserve the actual finding") {
				t.Fatalf("repair did not keep the preserved result: %+v %+v", response, result)
			}
		})
	}
}
