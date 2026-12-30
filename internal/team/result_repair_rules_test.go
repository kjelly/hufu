package team

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"
)

// A contract with no connection to any team. Its fields exist only to reach
// each kind of rejected value.
const repairRulesSchema = `{"type":"object","additionalProperties":false,"x-hufu-pinned-candidate-repair":true,` +
	`"x-hufu-submission-fields":["status","summary","structured_payload"],"required":["title","rows"],"properties":{` +
	`"title":{"type":"string","maxLength":20},"note":{"type":"string"},` +
	`"rows":{"type":"array","minItems":1,"items":{"type":"object","additionalProperties":false,"required":["name"],` +
	`"properties":{"name":{"type":"string"},"owner":{"type":"string"}}}}}}`

func applyCandidateEditForTest(document map[string]any, edit resultCandidateEdit, issues []ResultSubmissionIssue, schema map[string]any, pinned bool) error {
	_, err := (&repairState{document: document, issues: issues, schema: schema, pinned: pinned}).applyEdit(edit)
	return err
}

// pinRejectedCandidate stores a rejection without the runtime's own
// correction, as a run interrupted right after the pin leaves it. The worker
// then repairs it in a result-only turn.
func pinRejectedCandidate(t *testing.T, c *Coordinator, item *TodoItem, ctx context.Context, raw string) *ResultCandidate {
	t.Helper()
	issues, truncated, err := (&submitResultTool{coordinator: c, todoID: item.ID}).candidateIssues(ctx, raw)
	if err != nil || len(issues) == 0 {
		t.Fatalf("submission has no repairable issue: %+v %v", issues, err)
	}
	candidate, err := c.saveResultCandidate(ctx, item.ID, raw, issues, truncated, nil)
	if err != nil {
		t.Fatal(err)
	}
	return candidate
}

func TestRepairRuleSelectionFollowsContractMode(t *testing.T) {
	t.Parallel()
	document := map[string]any{"structured_payload": map[string]any{"title": "x"}}
	tests := []struct {
		code   string
		pinned bool
		want   string
		class  repairClass
	}{
		{code: "missing_property", pinned: true, want: "missing property", class: repairFill},
		{code: "missing_item", pinned: true, want: "tagged item", class: repairFill},
		{code: "empty_array", pinned: true, want: "empty array", class: repairFill},
		{code: "array_choice", pinned: true, want: "array selector", class: repairSelect},
		{code: unknownEvidenceIssue, pinned: true, want: "observed key", class: repairSelect},
		{code: "projected_status", pinned: true, want: "projected status", class: repairMechanical},
		{code: "invalid_type", pinned: true, want: "singleton wrapper", class: repairMechanical},
		{code: "invalid_type", want: "scalar type", class: repairUnpinned},
		{code: "invalid_enum", want: "scalar enum", class: repairUnpinned},
		{code: maskedTextIssue, pinned: true, want: "masked text", class: repairReword},
		// The title is declared, so this names a value that is not null.
		{code: "additional_property", pinned: true, want: "undeclared value", class: repairMechanical},
		// A judgment of the wrong enum has no value the runtime can justify.
		{code: "invalid_enum", pinned: true},
		{code: "empty_array"},
		{code: "invalid_schema", pinned: true},
	}
	for _, tc := range tests {
		issue := ResultSubmissionIssue{Code: tc.code, Pointer: "/structured_payload/title"}
		state := &repairState{document: document, issues: []ResultSubmissionIssue{issue}, pinned: tc.pinned}
		rule := state.ruleForIssue(issue)
		if tc.want == "" {
			if rule != nil {
				t.Errorf("%s (pinned=%v) selected %q, want review", tc.code, tc.pinned, rule.name)
			}
			continue
		}
		if rule == nil || rule.name != tc.want || rule.class != tc.class {
			t.Errorf("%s (pinned=%v) selected %+v, want %q in class %q", tc.code, tc.pinned, rule, tc.want, tc.class)
		}
	}
}

// A refused edit spends the worker's only correction, so the tool and the
// prompt offer what this candidate's values admit, not what its codes might.
func TestRepairToolOffersOnlyEditsTheCandidateAdmits(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, payload string
		want, exclude []string
		prompt        string
		refused       string
		move          bool
	}{
		{name: "undeclared value", payload: `{"title":"t","rows":[{"name":"a"}],"owner":"kept"}`,
			want: []string{"has a value cannot be removed", "move it unchanged"}, exclude: []string{"remove withdraws", "replace ", "add "},
			prompt:  "/structured_payload/owner is not declared and has a value. remove is refused for it.",
			refused: `{"edits":[{"operation":"remove","path":"/structured_payload/owner"}]}`, move: true},
		// A null that is the only issue gets the bound property edit instead.
		{name: "undeclared null beside an omission", payload: `{"rows":[{"name":"a"}],"owner":null}`,
			want: []string{"remove withdraws only", "add fills a missing property"}, exclude: []string{"cannot be removed", "replace "}, move: true},
		{name: "padding", payload: `{"title":"  kept` + strings.Repeat(" ", 20) + `","rows":[{"name":"a"}]}`,
			want: []string{"surrounding whitespace"}, exclude: []string{"shorter wording", "remove ", "add "}},
		{name: "object for a list", payload: `{"title":"t","rows":{"name":"a"}}`,
			want: []string{"singleton array"}, exclude: []string{"invalid scalar", "remove ", "add "}},
		{name: "omission", payload: `{"rows":[{"name":"a"}]}`,
			want: []string{"add fills a missing property"}, exclude: []string{"replace ", "remove "}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, item, ctx, _ := resultCandidateFixtureWithSchema(t, repairRulesSchema)
			candidate := pinRejectedCandidate(t, c, item, ctx, `{"status":"success","summary":"done","structured_payload":`+tc.payload+"}")
			ctx = context.WithValue(ctx, todoIDKey{}, item.ID)
			tool, err := c.newResultSubmissionTool(ctx, item.ID, true)
			if err != nil {
				t.Fatal(err)
			}
			permitted, _, _ := strings.Cut(tool.Info().Description, "Never overwrite")
			if strings.Contains(permitted, "move preserves") != tc.move {
				t.Errorf("description offers move = %v, want %v: %s", !tc.move, tc.move, permitted)
			}
			for _, want := range tc.want {
				if !strings.Contains(permitted, want) {
					t.Errorf("description lacks %q: %s", want, permitted)
				}
			}
			for _, exclude := range tc.exclude {
				if strings.Contains(permitted, exclude) {
					t.Errorf("description offers %q: %s", exclude, permitted)
				}
			}
			if tc.prompt == "" {
				return
			}
			prompt, err := c.resultCandidateRepairPrompt(ctx, "repair")
			if err != nil || !strings.Contains(prompt, tc.prompt) || !strings.Contains(prompt, `"kept"`) {
				t.Fatalf("prompt does not name the admitted edit (%v): %s", err, prompt)
			}
			response, err := tool.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: tc.refused})
			current := c.todoItemByID(item.ID).ResultCandidate
			if err != nil || !response.IsError || !strings.Contains(response.Content, "moves unchanged") ||
				current.SHA256 != candidate.SHA256 || c.GetTaskResult(item.ID) != nil {
				t.Fatalf("removal of a value was not refused with the admitted edit: %+v (%v)", response, err)
			}
		})
	}
}

// The runtime corrects a rejection by itself only when every issue admits
// exactly one edit. Anything that needs a choice still stops for its author.
func TestMechanicalRepairCommitsWithoutAnotherTurn(t *testing.T) {
	t.Parallel()
	const prefix = `{"status":"success","summary":"done","structured_payload":`
	tests := []struct {
		name      string
		payload   string
		committed []string
		issues    []string
	}{
		{name: "surrounding whitespace", payload: `{"title":"  kept title` + strings.Repeat(" ", 20) + `","rows":[{"name":"a"}]}`, committed: []string{`"title":"kept title"`}},
		{name: "object for a list", payload: `{"title":"t","rows":{"name":"only row"}}`, committed: []string{`"rows":[{"name":"only row"}]`}},
		{name: "two mechanical issues", payload: `{"title":"  both` + strings.Repeat(" ", 20) + `","rows":{"name":"a"}}`, committed: []string{`"title":"both"`, `"rows":[{"name":"a"}]`}},
		{name: "content exceeds the limit", payload: `{"title":"` + strings.Repeat("x", 30) + `","rows":[{"name":"a"}]}`, issues: []string{"max_length"}},
		// A key can carry a statement even when its value is null, so only
		// its author withdraws it.
		{name: "undeclared null", payload: `{"title":"t","rows":[{"name":"a"}],"extra":null}`, issues: []string{"additional_property"}},
		{name: "undeclared value", payload: `{"title":"t","rows":[{"name":"a"}],"extra":"note"}`, issues: []string{"additional_property"}},
		// Wrapping reveals that the row lacks its name. The runtime stores
		// nothing rather than a correction it cannot finish.
		{name: "correction reveals another issue", payload: `{"title":"t","rows":{"owner":"x"}}`, issues: []string{"invalid_type"}},
		// Storage masks the note. Masked text needs its author to restate it.
		{name: "masked text beside padding", payload: `{"title":"  kept` + strings.Repeat(" ", 20) + `","note":"The guard needs api_token=runtimeRepairLeak330","rows":[{"name":"a"}]}`, issues: []string{"max_length"}},
		{name: "mechanical beside an omission", payload: `{"title":"  kept` + strings.Repeat(" ", 20) + `"}`, issues: []string{"missing_property", "max_length"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, item, ctx, journal := resultCandidateFixtureWithSchema(t, repairRulesSchema)
			response, err := (&submitResultTool{coordinator: c, todoID: item.ID}).Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: prefix + tc.payload + "}"})
			if err != nil {
				t.Fatal(err)
			}
			candidate := c.todoItemByID(item.ID).ResultCandidate
			result := c.GetTaskResult(item.ID)
			if len(tc.issues) > 0 {
				if !response.IsError || !response.StopTurn || result != nil || candidate == nil || candidate.Prepared || candidate.Version != 1 {
					t.Fatalf("rejection was not preserved for its author: %+v candidate=%+v result=%+v", response, candidate, result)
				}
				var codes []string
				for _, issue := range candidate.Issues {
					codes = append(codes, issue.Code)
				}
				if strings.Join(codes, ",") != strings.Join(tc.issues, ",") {
					t.Fatalf("issues = %v, want %v", codes, tc.issues)
				}
				return
			}
			if response.IsError || result == nil {
				t.Fatalf("mechanical correction did not commit: %s", response.Content)
			}
			for _, want := range tc.committed {
				if !strings.Contains(string(result.StructuredPayload.Value), want) {
					t.Errorf("result lacks %s: %s", want, result.StructuredPayload.Value)
				}
			}
			// The rejected original stays as the parent of what was committed.
			if candidate == nil || !candidate.Prepared || candidate.Version != 2 || candidate.ParentSHA256 == "" || len(candidate.Issues) != 0 {
				t.Fatalf("candidate chain = %+v", candidate)
			}
			var versions int
			for _, event := range journal.events {
				if event.Type == string(EventTaskResultCandidate) {
					versions++
				}
			}
			if versions != 2 {
				t.Fatalf("recorded %d candidate versions, want the original and its correction", versions)
			}
		})
	}
}

// A run interrupted right after the pin leaves these corrections to the
// worker, who needs the complete original value and the exact edit.
func TestRepairPromptOffersMechanicalEditsToTheWorker(t *testing.T) {
	t.Parallel()
	padded := "  kept title" + strings.Repeat(" ", 20)
	tests := []struct {
		name, payload string
		want          []string
	}{
		{name: "surrounding whitespace", payload: `{"title":"` + padded + `","rows":[{"name":"a"}]}`,
			want: []string{"max_length", "Only remove whitespace", padded}},
		{name: "object for a list", payload: `{"title":"t","rows":{"name":"only row"}}`,
			want: []string{"invalid_type", "Wrap this object unchanged", `"value":[{"name":"only row"}]`}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, item, ctx, _ := resultCandidateFixtureWithSchema(t, repairRulesSchema)
			candidate := pinRejectedCandidate(t, c, item, ctx, `{"status":"success","summary":"done","structured_payload":`+tc.payload+"}")
			prompt, err := c.resultCandidateRepairPrompt(context.WithValue(ctx, todoIDKey{}, item.ID), "repair")
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range tc.want {
				if !strings.Contains(prompt, want) {
					t.Errorf("prompt lacks %q", want)
				}
			}
			if c.todoItemByID(item.ID).ResultCandidate.SHA256 != candidate.SHA256 {
				t.Fatal("preparing the prompt changed the pinned candidate")
			}
		})
	}
}

// A schema that did not opt in keeps full correction by its worker.
func TestMechanicalRepairRequiresPinnedContract(t *testing.T) {
	t.Parallel()
	schema := strings.Replace(repairRulesSchema, `"x-hufu-pinned-candidate-repair":true,`, "", 1)
	c, item, ctx, _ := resultCandidateFixtureWithSchema(t, schema)
	raw := `{"status":"success","summary":"done","structured_payload":{"title":"  kept title` + strings.Repeat(" ", 20) + `","rows":[{"name":"a"}]}}`
	response, err := (&submitResultTool{coordinator: c, todoID: item.ID}).Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: raw})
	if err != nil || !response.IsError || c.GetTaskResult(item.ID) != nil {
		t.Fatalf("unpinned contract was corrected by the runtime: %+v %v", response, err)
	}
	if candidate := c.todoItemByID(item.ID).ResultCandidate; candidate != nil && candidate.Prepared {
		t.Fatalf("candidate = %+v", candidate)
	}
}

// An earlier dispatch can leave a receipt under the same attempt number. It
// must never vouch for a later correction, so the worker repairs that one.
func TestMechanicalRepairLeavesRetriedSubmissionToWorker(t *testing.T) {
	t.Parallel()
	c, item, ctx, _ := resultCandidateFixtureWithSchema(t, repairRulesSchema)
	receipt := ExecutionReceipt{RunID: c.executionRunID, TaskID: item.ID, Attempt: 1, OccurrenceAttempt: 1, FinishedAt: time.Now(), ExitCode: new(1)}
	if err := c.setAttemptReceipt(item.ID, &receipt); err != nil {
		t.Fatal(err)
	}
	raw := `{"status":"success","summary":"done","structured_payload":{"title":"  kept title` + strings.Repeat(" ", 20) + `","rows":[{"name":"a"}]}}`
	candidate := rejectCandidate(t, c, item, ctx, raw)
	if candidate.Prepared || candidate.Version != 1 {
		t.Fatalf("runtime corrected a submission that follows another receipt: %+v", candidate)
	}
}

// The runtime corrects inside the worker's submission, before the attempt has
// a receipt. An interruption there must stop with that reason: neither replay
// the worker nor report completion without the original evidence.
func TestMechanicalRepairInterruptedBeforeReceipt(t *testing.T) {
	t.Parallel()
	raw := `{"status":"success","summary":"done","structured_payload":{"title":"  kept title` + strings.Repeat(" ", 20) + `","rows":[{"name":"a"}]}}`
	tests := []struct {
		name      string
		sink      TaskResultSink
		committed bool
		scoped    bool
	}{
		{name: "result committed", committed: true},
		// An artifact scope is recorded when the attempt starts.
		{name: "result committed with only a scope receipt", committed: true, scoped: true},
		{name: "only the correction stored", sink: interruptedCandidateCommitSink{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, item, ctx, _ := resultCandidateFixtureWithSchema(t, repairRulesSchema)
			if tc.scoped {
				if err := c.setAttemptReceipt(item.ID, &ExecutionReceipt{RunID: c.executionRunID, TaskID: item.ID, Attempt: 1, OccurrenceAttempt: 1}); err != nil {
					t.Fatal(err)
				}
			}
			tool := &submitResultTool{coordinator: c, todoID: item.ID, sink: tc.sink}
			if _, err := tool.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: raw}); err != nil {
				t.Fatal(err)
			}
			item = todoByID(t, c, item.ID)
			if item.ResultCandidate == nil || !item.ResultCandidate.Prepared || hasFinishedReceipt(item) || (item.TypedResult != nil) != tc.committed {
				t.Fatalf("fixture did not stop before the receipt: %+v", item)
			}
			worker, repair := scriptWorker(failTurn(errors.New("worker forbidden"))), scriptWorker(failTurn(errors.New("model forbidden")))
			c.workerAgentOverride, c.repairAgentOverride = worker, repair
			if err := c.migrateLegacyExecutionTarget(t.Context(), item); err != nil {
				t.Fatal(err)
			}
			item = todoByID(t, c, item.ID)
			if _, err := c.admitTaskOccurrence(t.Context(), item, item.ID, item.Retries+1); err != nil {
				t.Fatal(err)
			}
			_, err := c.ResumeInterruptedTasks(withTestProtocolRepairInvocationContext(t.Context()))
			current := todoByID(t, c, item.ID)
			if current.Status != TaskBlocked || err == nil || !strings.Contains(err.Error(), candidateReviewMarker) ||
				hasFinishedReceipt(current) || !current.ResultCandidate.Prepared || (current.TypedResult != nil) != tc.committed || worker.Calls() != 0 || repair.Calls() != 0 {
				t.Fatalf("status=%s err=%v worker=%d repair=%d", current.Status, err, worker.Calls(), repair.Calls())
			}
		})
	}
}
