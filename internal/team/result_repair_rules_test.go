package team

import (
	"context"
	"errors"
	"slices"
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
		{code: "invalid_type", pinned: true},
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
			want: []string{"remove withdraws only", "add fills a missing property"}, exclude: []string{"cannot be removed", "replace "}},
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
			if err != nil || !response.IsError || submissionFailureMetadata(response.Metadata) != RepairFailureInvalidSchema ||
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
				if !response.IsError || !response.StopTurn || submissionFailureMetadata(response.Metadata) != RepairFailureInvalidSchema ||
					result != nil || candidate == nil || candidate.Prepared || candidate.Version != 1 {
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

// Trimming and wrapping clear both portable diagnostics. Only canonical
// admission checks the pattern, and the worker has no other legal edits.
func TestContractDataflowPinnedMechanicalRejection(t *testing.T) {
	t.Parallel()
	schema := strings.Replace(repairRulesSchema, `"title":{"type":"string"`, `"title":{"type":"string","pattern":"^T"`, 1)
	compiled, err := compileResultContractDocument("candidate.json", []byte(schema))
	if err != nil {
		t.Fatal(err)
	}
	c := newTestCoordinator(t)
	c.session.Agents["worker"].SideEffect = string(SideEffectNone)
	c.session.ResultContracts = map[string]*CompiledResultContract{compiled.ID: compiled}
	ref := compiled.ref(true)
	item := c.taskTracker.TodoList().AddBatch([]TodoSpec{{Agent: "worker", Desc: "audit", SideEffect: SideEffectNone,
		ResultContract: &ref, Execution: ExecutionContract{RequiresResult: true}}})[0]
	journal := &uniqueRecordingJournal{}
	c.SetEventJournal(journal)
	if err := c.migrateLegacyExecutionTarget(t.Context(), item); err != nil {
		t.Fatal(err)
	}
	item = todoByID(t, c, item.ID)
	if _, err := c.admitTaskOccurrence(t.Context(), item, item.ID, 1); err != nil {
		t.Fatal(err)
	}
	raw := `{"status":"success","summary":"done","structured_payload":{"title":"bad` + strings.Repeat(" ", 20) + `","rows":{"name":"a"}}}`
	worker := scriptWorker(scriptedTurn{stream: func(ctx context.Context, call fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		input := submitResultCall("submit", raw)
		if err := call.OnToolCall(input); err != nil {
			return nil, err
		}
		response, err := (&submitResultTool{coordinator: c, todoID: item.ID}).Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: raw})
		if err != nil || !response.IsError || !response.StopTurn || !strings.Contains(response.Content, candidateReviewMarker) {
			t.Errorf("mechanical rejection = %+v, err = %v", response, err)
		}
		result := submitResultOutcome(input.ToolCallID, response.Content)
		result.ClientMetadata = response.Metadata
		if err := call.OnToolResult(result); err != nil {
			return nil, err
		}
		return &fantasy.AgentResult{Steps: []fantasy.StepResult{{Response: fantasy.Response{Content: fantasy.ResponseContent{input, result}}}}}, nil
	}})
	repair := scriptWorker(failTurn(errors.New("no alternative correction")))
	c.workerAgentOverride, c.repairAgentOverride = worker, repair
	_, err = c.executeTask(withTestProtocolRepairInvocationContext(t.Context()), taskDefFromTodoItem(item), item.ID)
	got := todoByID(t, c, item.ID)
	if err == nil || got.Status != TaskBlocked || worker.Calls() != 1 || repair.Calls() != 0 || got.ExecutionReceipt == nil {
		t.Fatalf("worker=%d repair=%d status=%s err=%v", worker.Calls(), repair.Calls(), got.Status, err)
	}
	if reason := got.ExecutionReceipt.WorkSubmissionFailure; reason != RepairFailureContract {
		t.Fatalf("work submission failure = %s, want contract rejection", reason)
	}
	replay := ReduceToTodoList(journal.events)[0]
	pin := replay.ResultCandidate
	if replay.TypedResult != nil || pin == nil || pin.Prepared || pin.Version != 1 || len(pin.Issues) != 2 {
		t.Fatalf("rejected batch changed the original: pin=%+v result=%+v", pin, replay.TypedResult)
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

// A caller can retain an old tool, so check both the provider-facing offer
// and admission from the same durable candidate.
func TestContractDataflowPinnedMoveOwnership(t *testing.T) {
	t.Parallel()
	const move = `{"edits":[{"operation":"move","from":"/structured_payload/owner","path":"/structured_payload/rows/0/owner"}]}`
	for _, tc := range []struct {
		name, payload string
	}{
		{"two destinations", `{"title":"t","owner":"Ada","rows":[{"name":"a"},{"name":"b"}]}`},
		{"reordered", `{"rows":[{"name":"b"},{"name":"a"}],"owner":"Ada","title":"t"}`},
		{"same value already present", `{"title":"t","owner":"Ada","rows":[{"name":"a","owner":"Ada"}]}`},
		{"different value already present", `{"title":"t","owner":"Ada","rows":[{"name":"a","owner":"Bea"}]}`},
		{"wrapper exposes an omission", `{"title":"t","rows":{"owner":"Ada"}}`},
		{"incompatible type", `{"title":"t","owner":3,"rows":[{"name":"a"}]}`},
		{"mixed with omission", `{"owner":"Ada","rows":[{"name":"a"},{"name":"b"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, item, ctx, journal := resultCandidateFixtureWithSchema(t, repairRulesSchema)
			pin := rejectCandidate(t, c, item, ctx, `{"status":"success","summary":"done","structured_payload":`+tc.payload+"}")
			ctx = context.WithValue(ctx, todoIDKey{}, item.ID)
			if _, err := c.resultCandidateRepairPrompt(ctx, "repair"); err == nil || !strings.Contains(err.Error(), candidateReviewMarker) {
				t.Errorf("offered ambiguous correction: %v", err)
			}
			if _, err := c.newResultSubmissionTool(ctx, item.ID, true); err == nil {
				t.Error("advertised an unusable tool")
			}
			tool := &submitResultTool{coordinator: c, todoID: item.ID, candidate: pin}
			response, err := tool.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: move})
			replay := ReduceToTodoList(journal.events)[0]
			if err != nil || !response.IsError || replay.ResultCandidate.SHA256 != pin.SHA256 || replay.TypedResult != nil {
				t.Fatalf("ambiguous move changed the pin: %v %s", err, response.Content)
			}
		})
	}
}

func TestContractDataflowPinnedMoveCreatesMissingParent(t *testing.T) {
	t.Parallel()
	const schema = `{"type":"object","additionalProperties":false,"x-hufu-pinned-candidate-repair":true,` +
		`"x-hufu-submission-fields":["status","summary","structured_payload"],"required":["detail","title"],` +
		`"properties":{"title":{"type":"string"},"detail":{"type":"object","required":["owner"],` +
		`"properties":{"owner":{"type":"string"}}}}}`
	const move = `{"operation":"move","from":"/structured_payload/owner","path":"/structured_payload/detail/owner"}`
	const add = `{"operation":"add","path":"/structured_payload/title","value":"Title"}`
	for _, tc := range []struct {
		name, payload, edits string
		operations           []string
	}{
		{"parent only", `{"owner":"Ada","title":"Title"}`, move, []string{"move"}},
		{"independent omission", `{"owner":"Ada"}`, move + "," + add, []string{"move", "add"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, item, ctx, _ := resultCandidateFixtureWithSchema(t, schema)
			rejectCandidate(t, c, item, ctx, `{"status":"success","summary":"done","structured_payload":`+tc.payload+"}")
			tool, err := c.newResultSubmissionTool(ctx, item.ID, true)
			if err != nil {
				t.Fatal(err)
			}
			info := tool.Info()
			ops := candidateSchemaAt(submissionSchema(info), "/edits/0/operation")["enum"]
			if !slices.Equal(schemaStringSlice(ops), tc.operations) || strings.Contains(info.Description, "add fills") != slices.Contains(tc.operations, "add") {
				t.Errorf("offered %v, want %v: %s", ops, tc.operations, info.Description)
			}
			response, err := tool.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: `{"edits":[` + tc.edits + "]}"})
			got := c.GetTaskResult(item.ID)
			if err != nil || response.IsError || got == nil || got.StructuredPayload == nil ||
				string(got.StructuredPayload.Value) != `{"detail":{"owner":"Ada"},"title":"Title"}` {
				t.Fatalf("move did not preserve the submitted owner: %v %s", err, response.Content)
			}
		})
	}
}

func TestContractDataflowPinnedMoveSatisfiesChoice(t *testing.T) {
	t.Parallel()
	// Only the bound contract requires title. Checking just the visible
	// schema after the move would discard this independent omission too.
	const schema = `{"type":"object","additionalProperties":false,"x-hufu-pinned-candidate-repair":true,` +
		`"x-hufu-submission-fields":["status","summary","structured_payload"],"required":["location","bound"],` +
		`"x-hufu-runtime-inputs":[{"target":"/bound","source_kind":"const"}],` +
		`"if":{"properties":{"bound":{"const":true}}},"then":{"required":["title"]},` +
		`"properties":{"bound":{"type":"boolean","const":true},"title":{"type":"string"},` +
		`"location":{"type":"object","additionalProperties":false,` +
		`"properties":{"line":{"type":"number"},"match":{"type":"string"}},` +
		`"oneOf":[{"required":["line"]},{"required":["match"]}]}}}`
	const move = `{"operation":"move","from":"/structured_payload/match","path":"/structured_payload/location/match"}`
	const add = `{"operation":"add","path":"/structured_payload/title","value":"Title"}`
	for _, tc := range []struct {
		name, payload, edits string
		operations           []string
	}{
		{"choice only", `{"match":"M","location":{},"title":"Title"}`, move, []string{"move"}},
		{"independent omission", `{"match":"M","location":{}}`, move + "," + add, []string{"move", "add"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, item, ctx, journal := resultCandidateFixtureWithSchema(t, schema)
			pin := rejectCandidate(t, c, item, ctx, `{"status":"success","summary":"done","structured_payload":`+tc.payload+"}")
			prompt, err := c.resultCandidateRepairPrompt(context.WithValue(ctx, todoIDKey{}, item.ID), "repair")
			if err != nil {
				t.Fatal(err)
			}
			tool, err := c.newResultSubmissionTool(ctx, item.ID, true)
			if err != nil {
				t.Fatal(err)
			}
			info := tool.Info()
			ops := candidateSchemaAt(submissionSchema(info), "/edits/0/operation")["enum"]
			if !slices.Equal(schemaStringSlice(ops), tc.operations) {
				t.Errorf("offered %v, want %v", ops, tc.operations)
			}
			for _, text := range []string{prompt, info.Description} {
				if strings.Contains(text, "/structured_payload/location/line") ||
					strings.Contains(text, "/structured_payload/title") != slices.Contains(tc.operations, "add") {
					t.Errorf("incorrect omissions in repair guidance: %s", text)
				}
			}
			stale := &submitResultTool{coordinator: c, todoID: item.ID, candidate: pin}
			invalid := `{"edits":[` + tc.edits + `,{"operation":"add","path":"/structured_payload/location/line","value":5}]}`
			response, err := stale.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: invalid})
			if err != nil || !response.IsError || !strings.Contains(response.Content, "invalid_patch") ||
				ReduceToTodoList(journal.events)[0].ResultCandidate.SHA256 != pin.SHA256 {
				t.Fatalf("conflicting add changed the pin: %v %s", err, response.Content)
			}
			response, err = tool.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: `{"edits":[` + tc.edits + "]}"})
			got := c.GetTaskResult(item.ID)
			if err != nil || response.IsError || got == nil || got.StructuredPayload == nil ||
				string(got.StructuredPayload.Value) != `{"bound":true,"location":{"match":"M"},"title":"Title"}` {
				t.Fatalf("complete correction failed: %v %s", err, response.Content)
			}
		})
	}
}

func TestContractDataflowPinnedMoveBatch(t *testing.T) {
	t.Parallel()
	const schema = `{"type":"object","additionalProperties":false,"x-hufu-pinned-candidate-repair":true,` +
		`"x-hufu-submission-fields":["status","summary","structured_payload"],"required":["detail","extras"],` +
		`"properties":{"extras":{"type":"object","additionalProperties":false,"properties":{"id":{"type":"string"}}},` +
		`"detail":{"type":"object","required":["owner"],"properties":{"owner":{"type":"string"},"role":{"type":"string"}}}}}`
	const owner = `{"operation":"move","from":"/structured_payload/extras/owner","path":"/structured_payload/detail/owner"}`
	for _, tc := range []struct {
		name, payload, move string
		overlap             bool
	}{
		{"parent and child", `{"extras":{"id":"1","owner":"Ada","detail":{}}}`,
			`{"operation":"move","from":"/structured_payload/extras/detail","path":"/structured_payload/detail"}`, true},
		{"same destination", `{"owner":"Ada","extras":{"id":"1","owner":"Ada"}}`,
			`{"operation":"move","from":"/structured_payload/owner","path":"/structured_payload/detail/owner"}`, true},
		{"siblings", `{"extras":{"id":"1","owner":"Ada","role":"author"}}`,
			`{"operation":"move","from":"/structured_payload/extras/role","path":"/structured_payload/detail/role"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, item, ctx, journal := resultCandidateFixtureWithSchema(t, schema)
			raw := `{"status":"success","summary":"done","structured_payload":` + tc.payload + "}"
			pin := rejectCandidate(t, c, item, ctx, raw)
			_, promptErr := c.resultCandidateRepairPrompt(context.WithValue(ctx, todoIDKey{}, item.ID), "repair")
			tool, err := c.newResultSubmissionTool(ctx, item.ID, true)
			if tc.overlap {
				if promptErr == nil || !strings.Contains(promptErr.Error(), candidateReviewMarker) || err == nil {
					t.Errorf("offered overlapping moves: prompt=%v tool=%v", promptErr, err)
				}
				tool = &submitResultTool{coordinator: c, todoID: item.ID, candidate: pin}
			} else if promptErr != nil || err != nil {
				t.Fatalf("refused sibling moves: prompt=%v tool=%v", promptErr, err)
			}
			response, err := tool.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: `{"edits":[` + tc.move + "," + owner + "]}"})
			got := c.GetTaskResult(item.ID)
			if tc.overlap {
				if err != nil || !response.IsError || got != nil || ReduceToTodoList(journal.events)[0].ResultCandidate.SHA256 != pin.SHA256 {
					t.Fatalf("overlapping moves changed the pin: %v %s", err, response.Content)
				}
			} else if err != nil || response.IsError || got == nil || got.StructuredPayload == nil ||
				string(got.StructuredPayload.Value) != `{"detail":{"owner":"Ada","role":"author"},"extras":{"id":"1"}}` {
				t.Fatalf("sibling moves failed: %v %s", err, response.Content)
			}
		})
	}
}

func TestContractDataflowPinnedBatchAuthenticatesSources(t *testing.T) {
	t.Parallel()
	schema := strings.Replace(repairRulesSchema, `"summary","structured_payload"`, `"summary","structured_payload","receipt_ids"`, 1)
	const patch = `{"edits":[{"operation":"move","from":"/structured_payload/receipt_ids","path":"/receipt_ids"},` +
		`{"operation":"add","path":"/structured_payload/title","value":"Title"}]}`
	for _, tc := range []struct {
		name, ids string
		valid     bool
	}{
		{"unissued receipt", `["unissued"]`, false},
		{"no receipts needed", `[]`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, item, ctx, journal := resultCandidateFixtureWithSchema(t, schema)
			raw := `{"status":"success","summary":"done","structured_payload":{"receipt_ids":` + tc.ids + `,"rows":[{"name":"a"}]}}`
			pin := rejectCandidate(t, c, item, ctx, raw)
			tool, err := c.newResultSubmissionTool(ctx, item.ID, true)
			if err != nil {
				t.Fatal(err)
			}
			response, err := tool.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: patch})
			if err != nil {
				t.Fatal(err)
			}
			replay := ReduceToTodoList(journal.events)[0]
			got := replay.ResultCandidate
			if tc.valid {
				if response.IsError || got == nil || !got.Prepared || got.ParentSHA256 != pin.SHA256 || c.GetTaskResult(item.ID) == nil {
					t.Fatalf("valid batch did not commit: %s", response.Content)
				}
				return
			}
			if !response.IsError || submissionFailureMetadata(response.Metadata) != RepairFailureSource ||
				got == nil || got.SHA256 != pin.SHA256 || got.Prepared || replay.TypedResult != nil || c.GetTaskResult(item.ID) != nil {
				t.Fatalf("source rejection must preserve the original pin: failure=%s candidate=%+v", submissionFailureMetadata(response.Metadata), got)
			}
		})
	}
}

func TestContractDataflowPinnedAtomicEdits(t *testing.T) {
	t.Parallel()
	schema := strings.Replace(repairRulesSchema, `"title":{"type":"string"`, `"title":{"type":"string","pattern":"^T"`, 1)
	c, item, ctx, journal := resultCandidateFixtureWithSchema(t, schema)
	pin := rejectCandidate(t, c, item, ctx, `{"status":"success","summary":"done","structured_payload":{"rows":[{"owner":"Ada"}]}}`)
	tool, err := c.newResultSubmissionTool(ctx, item.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	ops := candidateSchemaAt(submissionSchema(tool.Info()), "/edits/0/operation")["enum"]
	if !slices.Equal(schemaStringSlice(ops), []string{"add"}) {
		t.Errorf("offered operations %v, want only add", ops)
	}
	const title = `{"operation":"add","path":"/structured_payload/title","value":"Title"}`
	const name = `{"operation":"add","path":"/structured_payload/rows/0/name","value":"kept"}`
	for _, edits := range []string{title, name + "," + strings.Replace(title, "Title", "bad", 1), title + `,{"operation":"replace","path":"/structured_payload/rows/0/owner","value":"other"}`} {
		response, err := tool.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: `{"edits":[` + edits + "]}"})
		replay := ReduceToTodoList(journal.events)[0]
		if err != nil || !response.IsError || !response.StopTurn || submissionFailureMetadata(response.Metadata) != RepairFailureInvalidSchema ||
			replay.ResultCandidate.SHA256 != pin.SHA256 || replay.TypedResult != nil {
			t.Fatalf("unexpected worker edit rejection: %v %+v", err, response)
		}
	}
	response, err := tool.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: `{"edits":[` + name + "," + title + "]}"})
	replay := ReduceToTodoList(journal.events)[0]
	if err != nil || response.IsError || !replay.ResultCandidate.Prepared || replay.ResultCandidate.ParentSHA256 != pin.SHA256 {
		t.Fatalf("complete correction failed: %v %s", err, response.Content)
	}
	if err := c.CommitTaskTransition(ctx, item.ID, TaskInProgress, TaskDone, "checked", "", nil); err != nil {
		t.Fatal(err)
	}
	result := ReduceToTodoList(journal.events)[0].TypedResult
	if result == nil || result.StructuredPayload == nil || string(result.StructuredPayload.Value) != `{"rows":[{"name":"kept","owner":"Ada"}],"title":"Title"}` {
		t.Fatalf("lost a judgment on replay: %+v", result)
	}
}

func TestResultCandidatePartialCorrectionFollowsContractMode(t *testing.T) {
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
	if pinned {
		if next.SHA256 != candidate.SHA256 || next.Prepared {
			t.Fatal("incomplete move replaced the original candidate")
		}
		return
	}
	if next.Version != 2 || next.ParentSHA256 != candidate.SHA256 {
		t.Fatal("candidate version chain missing")
	}
	patch := `{"edits":[{"operation":"replace","path":"/structured_payload/findings/0/verdict","value":"unverified"}]}`
	response, err = (&submitResultTool{coordinator: c, todoID: item.ID, candidate: cloneResultCandidate(next)}).Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: patch})
	if err != nil || response.IsError {
		t.Fatalf("second patch (pinned=%t): %s %v", pinned, response.Content, err)
	}
}

func TestResultCandidateRepairOptInMustBeBoolean(t *testing.T) {
	t.Parallel()
	raw := strings.Replace(candidateTestSchema, `"x-hufu-pinned-candidate-repair":true`, `"x-hufu-pinned-candidate-repair":"true"`, 1)
	if _, err := compileResultContractDocument("candidate.json", []byte(raw)); err == nil {
		t.Fatal("accepted a non-boolean pinned repair declaration")
	}
}

func TestContractDataflowPinnedNestedOwnership(t *testing.T) {
	t.Parallel()
	schema := strings.Replace(repairRulesSchema, `"owner":{"type":"string"}`, `"detail":{"type":"object","additionalProperties":false,"properties":{"credit":{"type":"string"}}}`, 1)
	for _, tc := range []struct {
		rows  string
		valid bool
	}{
		{`[{"name":"one","credit":"A"},{"name":"two","credit":"B","detail":{}}]`, false},
		{`[{"name":"two","credit":"B","detail":{}},{"name":"one","credit":"A"}]`, false},
		{`[{"name":"one","credit":"A"},{"name":"two","detail":{}}]`, false},
		{`[{"name":"one","detail":{"credit":"A"}},{"name":"two","detail":{"credit":"B"}}]`, true},
	} {
		c, item, ctx, _ := resultCandidateFixtureWithSchema(t, schema)
		raw := `{"status":"success","summary":"done","structured_payload":{"title":"t","rows":` + tc.rows + "}}"
		if tc.valid {
			response, err := (&submitResultTool{coordinator: c, todoID: item.ID}).Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: raw})
			if err != nil || response.IsError || c.GetTaskResult(item.ID) == nil {
				t.Fatalf("valid nested credit rejected: %s %v", response.Content, err)
			}
			continue
		}
		pin := rejectCandidate(t, c, item, ctx, raw)
		if _, err := c.newResultSubmissionTool(ctx, item.ID, true); err == nil || !strings.Contains(err.Error(), candidateReviewMarker) {
			t.Fatalf("offered cross-entry attribution: %v %+v", err, pin.Issues)
		}
	}
}

// A field beside an exclusive choice is not necessarily part of it.
func TestContractDataflowPinnedOverlapSibling(t *testing.T) {
	t.Parallel()
	const schema = `{"type":"object","additionalProperties":false,"x-hufu-pinned-candidate-repair":true,` +
		`"x-hufu-submission-fields":["status","summary","structured_payload"],"properties":{` +
		`"location":{"type":"object","additionalProperties":false,"properties":{` +
		`"line":{"type":"number"},"match":{"type":"string"},"confidence":{"type":"number"}},` +
		`"oneOf":[{"required":["line"]},{"required":["match"]}]},` +
		`"backup":{"type":"object","additionalProperties":false,"properties":{"line":{"type":"string"},"confidence":{"type":"string"}}}}}`
	c, item, ctx, journal := resultCandidateFixtureWithSchema(t, schema)
	pin := rejectCandidate(t, c, item, ctx, `{"status":"success","summary":"done","structured_payload":{"location":{"line":"L42","match":"keep","confidence":"low"},"backup":{}}}`)
	if _, err := c.newResultSubmissionTool(ctx, item.ID, true); err == nil || !strings.Contains(err.Error(), candidateReviewMarker) {
		t.Errorf("offered an unrelated move: %v, issues=%+v", err, pin.Issues)
	}
	tool := &submitResultTool{coordinator: c, todoID: item.ID, candidate: pin}
	const edits = `{"edits":[{"operation":"move","from":"/structured_payload/location/line","path":"/structured_payload/backup/line"},` +
		`{"operation":"move","from":"/structured_payload/location/confidence","path":"/structured_payload/backup/confidence"}]}`
	response, err := tool.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: edits})
	if err != nil || !response.IsError || ReduceToTodoList(journal.events)[0].ResultCandidate.SHA256 != pin.SHA256 || c.GetTaskResult(item.ID) != nil {
		t.Fatalf("unrelated move changed the candidate: %v %s", err, response.Content)
	}
}

// Evaluate conditional omissions on the complete correction. Wrapping
// alone can both hide a real omission and introduce a transient one.
func TestContractDataflowPinnedTrimChangesOmission(t *testing.T) {
	t.Parallel()
	padded := "bad" + strings.Repeat(" ", 20)
	raw := `{"status":"success","summary":"done","structured_payload":{"title":"` + padded + `","rows":{"name":"a"}}}`
	for _, tc := range []struct {
		name, title string
		accepted    bool
	}{
		{"new omission", "bad", false},
		{"transient omission", padded, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			schema := strings.Replace(repairRulesSchema, `"required":["title","rows"],"properties":{`,
				`"required":["title","rows","bound"],"x-hufu-runtime-inputs":[{"target":"/bound","source_kind":"const"}],`+
					`"if":{"properties":{"title":{"const":"`+tc.title+`"},"rows":{"type":"array"}}},"then":{"required":["note"]},`+
					`"properties":{"bound":{"type":"boolean","const":true},`, 1)
			c, item, ctx, _ := resultCandidateFixtureWithSchema(t, schema)
			response, err := (&submitResultTool{coordinator: c, todoID: item.ID}).Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: raw})
			if err != nil || response.IsError == tc.accepted || (c.GetTaskResult(item.ID) != nil) != tc.accepted {
				t.Fatalf("complete correction: %v %s", err, response.Content)
			}
			if !tc.accepted {
				if _, err := c.newResultSubmissionTool(ctx, item.ID, true); err == nil || !strings.Contains(err.Error(), candidateReviewMarker) {
					t.Errorf("offered an incomplete correction: %v", err)
				}
			}
		})
	}
}
