package team

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"testing"

	"charm.land/fantasy"
)

// Exercise both submission adapters with the same model-authored documents.
// The local tool owns the commit. Rebuild its results from events before
// reading them through the dependency view, independently of the live lease.
func TestContractDataflowArticleDebate(t *testing.T) {
	session, err := LoadTeam(filepath.Join(bundledTeamsDir(t), "article-debate"), nil, nil, DefaultProviderRegistry)
	if err != nil {
		t.Fatal(err)
	}
	c := newTestCoordinator(t)
	c.session.ResultContracts = session.ResultContracts
	journal := &uniqueRecordingJournal{}
	c.SetEventJournal(journal)
	const reading = `{"answerability":"supported","leading_answer":"The vote was deferred.","evidence_quote":"vote postponed","evidence_location":"paragraph 2","alternative_reading":"The text gives no replacement date for the vote.","uncertainties":"date unknown"}`
	const audit = `{"answerability":"supported","debate_complete":true,"verdict":"Both readings agree on postponement.","supported_claims":[{"claim":"The vote was deferred.","quote":"vote postponed","location":"paragraph 2"}],"critique":"No new date given.","open_questions":"When?"}`
	const answer = `{"answerability":"supported","answer":"The vote was deferred.","citations":[{"quote":"vote postponed","location":"paragraph 2","supports":"postponement"}],"dissent":"The vote may be cancelled.","missing_information":"new date"}`
	var ids []string
	want := map[string]string{}
	for _, stage := range []struct {
		agent, schema, payload string
	}{
		{"explorer", "reading", reading},
		{"challenger", "reading", strings.Replace(reading, "date unknown", "duration unknown", 1)},
		{"arbiter", "audit", audit},
		{"reviser", "answer", answer},
	} {
		compiled := session.ResultContracts["schemas/"+stage.schema+"-v1.json"]
		if compiled == nil || compiled.pinnedCandidateRepair || len(compiled.condensableFields)+len(compiled.restatableFields) != 0 {
			t.Fatalf("missing or unexpectedly opted-in %s contract", stage.schema)
		}
		ref := compiled.ref(true)
		spec := TodoSpec{Agent: stage.agent, ResultContract: &ref}
		if stage.schema != "reading" {
			spec.EvidenceFrom = ids
		}
		item := c.taskTracker.TodoList().AddBatch([]TodoSpec{spec})[0]
		if len(spec.EvidenceFrom) > 0 {
			checkArticleInputs(t, c.dependencyResultsForTask(item.ID), want)
		}
		if err := c.CommitTaskTransition(t.Context(), item.ID, TaskPending, TaskInProgress, "reading", "", nil); err != nil {
			t.Fatal(err)
		}
		submitArticle(t, c, item, stage.payload)
		if err := c.CommitTaskTransition(t.Context(), item.ID, TaskInProgress, TaskDone, "checked", "", nil); err != nil {
			t.Fatal(err)
		}
		want[item.ID] = stage.payload
		ids = append(ids, item.ID)
	}
	replayed := newTestCoordinator(t)
	replayed.session.ResultContracts = session.ResultContracts
	replayed.SetSessionData(&SessionData{Tasks: ReduceToTodoList(journal.events)})
	reader := replayed.taskTracker.TodoList().AddBatch([]TodoSpec{{Agent: "reader", EvidenceFrom: ids}})[0]
	checkArticleInputs(t, replayed.dependencyResultsForTask(reader.ID), want)
}

func submitArticle(t *testing.T, c *Coordinator, item *TodoItem, payload string) {
	t.Helper()
	ctx := occurrenceTestContext(c, item.ID, 1)
	tool := &submitResultTool{coordinator: c, todoID: item.ID}
	submit := func(raw string) fantasy.ToolResponse {
		t.Helper()
		response, err := tool.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: `{"status":"success","summary":"Read the article","structured_payload":` + raw + "}"})
		if err != nil {
			t.Fatal(err)
		}
		return response
	}
	rejections := []string{strings.Replace(payload, `"supported"`, `"invented"`, 1)}
	if item.Agent == "reviser" {
		rejections = append(rejections,
			strings.NewReplacer(`"citations":[`, `"citations":`, `}],`, `},`).Replace(payload),
			strings.Replace(payload, `"location":"paragraph 2",`, "", 1))
	}
	for _, bad := range rejections {
		response := submit(bad)
		if !response.IsError || submissionFailureMetadata(response.Metadata) != RepairFailureInvalidSchema ||
			c.GetTaskResult(item.ID) != nil || response.StopTurn {
			t.Fatalf("%s: expected ordinary schema refusal with full resubmission available: %+v", item.Agent, response)
		}
		_, err := adoptedCollectionPayload(t, c, item, []byte(bad), true, TaskResultStatusSuccess)
		if _, ok := errors.AsType[*resultPayloadSchemaError](err); !ok {
			t.Fatalf("%s: expected external schema refusal: %v", item.Agent, err)
		}
	}
	external, err := adoptedCollectionPayload(t, c, item, []byte(payload), true, TaskResultStatusSuccess)
	if err != nil {
		t.Fatal(err)
	}
	response := submit(payload)
	got := c.GetTaskResult(item.ID)
	if response.IsError || got == nil || got.Status != TaskResultStatusSuccess || !sameCanonicalEvidence(got.StructuredPayload, external) {
		t.Fatalf("%s: submission adapters disagree: %s", item.Agent, response.Content)
	}
}

func checkArticleInputs(t *testing.T, inputs []TaskResult, want map[string]string) {
	t.Helper()
	if len(inputs) != len(want) {
		t.Fatalf("got %d article inputs, want %d", len(inputs), len(want))
	}
	remaining := maps.Clone(want)
	for _, input := range inputs {
		var got, expected any
		if input.StructuredPayload == nil || json.Unmarshal(input.StructuredPayload.Value, &got) != nil ||
			json.Unmarshal([]byte(remaining[input.TaskID]), &expected) != nil || !sameCanonicalEvidence(got, expected) {
			t.Fatalf("unexpected task or lost judgment or citation from %s", input.TaskID)
		}
		delete(remaining, input.TaskID)
	}
}

func TestContractDataflowArticleAnswerLimits(t *testing.T) {
	compiled, err := compileResultContractSchema(filepath.Join(bundledTeamsDir(t), "article-debate"), "schemas/answer-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	c := newTestCoordinator(t)
	c.session.ResultContracts = map[string]*CompiledResultContract{compiled.ID: compiled}
	item := c.taskTracker.TodoList().AddBatch([]TodoSpec{{Agent: "reviser", ResultContract: new(compiled.ref(true))}})[0]
	tool := &submitResultTool{coordinator: c, todoID: item.ID}
	schema := submissionSchema(tool.Info())
	answer := candidateSchemaAt(schema, "/structured_payload/answer")
	citations := candidateSchemaAt(schema, "/structured_payload/citations")
	if compiled.pinnedCandidateRepair || !strings.Contains(fmt.Sprint(answer["description"]), "at most 6000 characters") || !strings.Contains(fmt.Sprint(citations["description"]), "at most 12 items") || fmt.Sprint(candidateSchemaAt(schema, "/structured_payload/answerability")["enum"]) != "[supported partial insufficient]" {
		t.Fatalf("answer submission shape: %v %v", answer, citations)
	}
	guidance, err := collectionGuidanceInfo(c, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		status        string
		length, count int
		valid         bool
	}{
		{"supported", 6000, 12, true}, {"supported", 6001, 12, false}, {"supported", 6000, 13, false}, {"supported", 1, 0, false}, {"partial", 1, 0, true}, {"invented", 1, 1, false},
	} {
		entries := make([]string, tc.count)
		for i := range entries {
			entries[i] = `{"quote":"postponed","location":"p1","supports":"delay"}`
		}
		raw := fmt.Sprintf(`{"answerability":%q,"answer":%q,"citations":[%s],"dissent":"none","missing_information":"date"}`, tc.status, strings.Repeat("界", tc.length), strings.Join(entries, ","))
		checkSubmissionAdapters(t, c, item, raw, tc.valid)
		claims := `{"status":"success","summary":"checked","structured_payload":` + raw + "}"
		issues, truncated, err := resultSubmissionIssues(claims, guidance)
		if err != nil || truncated || (len(issues) == 0) != tc.valid {
			t.Fatalf("%+v: feedback %v err=%v", tc, issues, err)
		}
	}
}
