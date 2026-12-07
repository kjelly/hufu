package team

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/tools"
	"github.com/kjelly/hufu/internal/utils"
)

func TestRequiredArtifactReadHandoffKeepsPagesThroughCompaction(t *testing.T) {
	const modelID = "required-artifact-handoff-context"
	GlobalModelSpecRegistry().RegisterSpec(ModelContextSpec{ModelID: modelID, ContextWindow: 1500, MaxOutputTokens: 64, SafetyMarginTokens: 32})
	messages := []fantasy.Message{fantasy.NewUserMessage(strings.Repeat("obsolete context ", 2000))}
	var steps []fantasy.StepResult
	calls := requiredReadCalls{"first": {strings.Repeat("first ", 200)}, "last": {strings.Repeat("last ", 200)}}
	for _, page := range []string{"old", "first", "unrelated", "last"} {
		messages = append(messages,
			fantasy.Message{Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{fantasy.ToolCallPart{ToolCallID: page, ToolName: tools.ArtifactViewToolName}}},
			fantasy.Message{Role: fantasy.MessageRoleTool, Content: []fantasy.MessagePart{fantasy.ToolResultPart{ToolCallID: page, Output: fantasy.ToolResultOutputContentText{Text: strings.Repeat(page+" ", 200)}}}},
		)
		steps = append(steps, fantasy.StepResult{Messages: messages[len(messages)-2:], Response: fantasy.Response{Content: fantasy.ResponseContent{fantasy.ToolResultContent{ToolCallID: page}}}})
	}
	mixed := append([]fantasy.Message(nil), steps[1].Messages...)
	for i := range mixed {
		mixed[i].Content = append(append([]fantasy.MessagePart(nil), mixed[i].Content...), steps[2].Messages[i].Content...)
	}
	if got := requiredReadHistory([]fantasy.StepResult{{Messages: mixed}}, calls); !reflect.DeepEqual(got, steps[1].Messages) {
		t.Fatal("mixed tool step retained unrelated parts")
	}
	protected := requiredReadHistory(steps, calls)
	expected := append(append([]fantasy.Message{}, steps[1].Messages...), steps[3].Messages...)
	if !reflect.DeepEqual(protected, expected) {
		t.Fatal("protected stale or unrelated pages")
	}
	manager := NewContextWindowManager(defaultCounter, func(context.Context, []fantasy.Message) ([]fantasy.Message, error) {
		return []fantasy.Message{fantasy.NewUserMessage(verifiedHistoryPrefix + "compacted history")}, nil
	})
	admission, err := manager.Admit(t.Context(), ContextWindowRequest{ModelID: modelID, Messages: messages, ProtectedMessages: protected, ReservedOutputTokens: 64, SafetyMarginTokens: 32})
	if err != nil || admission.Decision == ContextWindowCannotFit || len(admission.Messages) < len(expected) || !reflect.DeepEqual(admission.Messages[len(admission.Messages)-len(expected):], expected) {
		t.Fatalf("required artifact pages changed during admission: decision=%s err=%v", admission.Decision, err)
	}
	// An earlier provider turn used the same ID as the required read. Only
	// the projected exchange from the mixed turn belongs in the protected tail.
	stale := append([]fantasy.Message(nil), steps[1].Messages...)
	stale[1].Content = []fantasy.MessagePart{fantasy.ToolResultPart{ToolCallID: "first", Output: fantasy.ToolResultOutputContentText{Text: strings.Repeat("obsolete ", 2000)}}}
	recycled := requiredReadHistory([]fantasy.StepResult{{Messages: stale}, {Messages: mixed}, {Messages: steps[1].Messages}}, calls)
	if !reflect.DeepEqual(recycled, steps[1].Messages) {
		t.Fatal("recycled ID protected an unrelated response")
	}
	mixedHistory := append([]fantasy.Message{messages[0]}, stale...)
	mixedHistory = append(mixedHistory, mixed...)
	duplicate := slices.Clone(steps[1].Messages)
	duplicate[0].Content = []fantasy.MessagePart{fantasy.ToolCallPart{ToolCallID: "first", ToolName: tools.ArtifactViewToolName, Input: `{"byte_limit":999}`}}
	mixedHistory = append(mixedHistory, duplicate...)
	mixedHistory = append(mixedHistory, stale...)
	mixedManager := NewContextWindowManager(defaultCounter, func(_ context.Context, prior []fantasy.Message) ([]fantasy.Message, error) {
		if len(prior) != 9 || validateToolPairs(prior) != nil {
			t.Fatalf("mixed prior retained required call: %d messages", len(prior))
		}
		return []fantasy.Message{fantasy.NewUserMessage(verifiedHistoryPrefix + "compacted")}, nil
	})
	mixedAdmission, err := mixedManager.Admit(t.Context(), ContextWindowRequest{ModelID: modelID, Messages: mixedHistory, ProtectedMessages: recycled, PreserveFittingRequest: true})
	if err != nil || len(mixedAdmission.Messages) != 3 || mixedAdmission.Decision == ContextWindowCannotFit || validateToolPairs(mixedAdmission.Messages) != nil {
		t.Fatalf("mixed recycled call admission: %s, %v", mixedAdmission.Decision, err)
	}
	// A repair from the sealed transcript must fit the same model after
	// compaction, even if noncontributing reads dominate the original turn.
	transcript := &taskTranscript{}
	for _, id := range []string{"first", "overlap", "last"} {
		body := strings.Repeat(id+" ", 200)
		if id == "first" {
			body += "\nHandoffFixtureSecret17!"
		}
		if id == "overlap" {
			body = strings.Repeat("obsolete ", 3000)
		}
		guidance := "\n[runtime evidence keys: " + id + "]"
		if id != "overlap" {
			calls[id] = []string{body + guidance}
		}
		transcript.evidence = append(transcript.evidence,
			taskTranscriptRecord{Event: "tool_call", Tool: tools.ArtifactViewToolName, ToolCallID: id, Input: "{}"})
		if id == "first" {
			// Both calls are recorded before their results. A premature
			// submission with a recycled ID cannot hide a delivered page.
			transcript.evidence = append(transcript.evidence, taskTranscriptRecord{Event: "tool_call", Tool: submitResultToolName, ToolCallID: id, Input: "{}"})
		}
		transcript.evidence = append(transcript.evidence,
			taskTranscriptRecord{Event: "tool_result", Tool: tools.ArtifactViewToolName, ToolCallID: id, ReadResponseSHA256: sha256HexBytes([]byte(body + guidance)), Output: utils.RedactSecrets(body) + guidance})
		if id == "first" {
			transcript.evidence = append(transcript.evidence, taskTranscriptRecord{Event: "tool_result", Tool: submitResultToolName, ToolCallID: id,
				Error: true, Output: "premature submission", SubmissionFailure: submissionNeedsArtifactRead})
		}
	}
	utils.RedactSecrets("ipa_admin_password: HandoffFixtureSecret17!")
	repair, ok, err := gateTestCoordinator().requiredReadRepairObservations(transcript, calls)
	if err != nil || !ok || strings.Contains(repair, "obsolete") || strings.Contains(repair, "premature submission") || strings.Contains(repair, "HandoffFixtureSecret17!") || !strings.Contains(repair, "keys: first") || !strings.Contains(repair, "keys: last") {
		t.Fatalf("repair failed to select original pages and citations: %v", err)
	}
	repairAdmission, err := manager.Admit(t.Context(), ContextWindowRequest{ModelID: modelID, System: repair})
	if err != nil || repairAdmission.Decision == ContextWindowCannotFit {
		t.Fatalf("selected repair observations exceed model window: %v", err)
	}

	request := ContextWindowRequest{ModelID: modelID, Messages: expected, ProtectedMessages: expected, PreserveFittingRequest: true, ReservedOutputTokens: 64, SafetyMarginTokens: 32}
	count, err := manager.countRequest(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	request.Window = count + request.ReservedOutputTokens + request.SafetyMarginTokens
	admission, err = manager.Admit(t.Context(), request)
	if err != nil || admission.Decision != ContextWindowNoop || admission.RequestTokens != admission.Budget.Available || !reflect.DeepEqual(admission.Messages, expected) {
		t.Fatalf("exactly fitting required pages: decision=%s tokens=%d available=%d err=%v", admission.Decision, admission.RequestTokens, admission.Budget.Available, err)
	}
}

func TestRequiredArtifactReadHandoffRejectsIncompatibleContract(t *testing.T) {
	for name, change := range map[string]func(*TaskDef){
		"action":    func(task *TaskDef) { task.Action = &Action{} },
		"sidecar":   func(task *TaskDef) { task.Sidecar = true },
		"sequence":  func(task *TaskDef) { task.Execution.ToolSequence = []string{"view"} },
		"no result": func(task *TaskDef) { task.Execution.RequiresResult = false },
	} {
		t.Run(name, func(t *testing.T) {
			task := TaskDef{Execution: ExecutionContract{SubmitAfterRequiredReads: true, RequiresResult: true}}
			change(&task)
			result := ValidateExecutionContractFull(task, agent.VerifierLintError)
			for _, finding := range result.Findings {
				if finding.Code == "invalid_required_read_handoff" && !result.Valid {
					return
				}
			}
			t.Fatalf("missing handoff configuration error: %+v", result)
		})
	}
}
func TestRequiredArtifactReadsCompleteDeniesInspectionWithoutExecution(t *testing.T) {
	c := gateTestCoordinator()
	inner := &recordingTool{name: "view"}
	gated := c.gatePolicyTools([]fantasy.AgentTool{inner})[0]
	var dispositions []tools.ToolExecutionDisposition
	ctx := tools.SetToolsAllowed(context.Background(), []string{"view", submitResultToolName})
	ctx = context.WithValue(ctx, requiredReadsCompleteKey{}, true)
	ctx = context.WithValue(ctx, tools.ToolExecutionDispositionReporterKey, tools.ToolExecutionDispositionReporter(func(d tools.ToolExecutionDisposition) {
		dispositions = append(dispositions, d)
	}))
	response, err := gated.Run(ctx, fantasy.ToolCall{ID: "last-inspection", Name: "view", Input: `{"file_path":"spec.md"}`})
	if err != nil || !response.IsError || inner.ran {
		t.Fatalf("terminal-only response=%+v err=%v ran=%v", response, err, inner.ran)
	}
	if len(dispositions) != 1 || dispositions[0].Kind != string(ToolExecutionPolicyDenied) || dispositions[0].ReasonCode != "required_reads_complete" || dispositions[0].Executed {
		t.Fatalf("dispositions = %#v", dispositions)
	}
}

func TestRequiredArtifactReadHandoffRejectsModelConfiguration(t *testing.T) {
	for _, key := range []string{"submit_after_required_reads", "submit-after-required-reads"} {
		if _, err := decodeModelTaskDefs([]byte(`{"tasks":[{"agent":"worker","execution":{"` + key + `":true}}]}`)); err == nil || !strings.Contains(err.Error(), "configuration-owned") {
			t.Fatalf("model could enable configuration-owned %s", key)
		}
	}
}

func TestRequiredArtifactReadHandoffRepairsBatchedPages(t *testing.T) {
	c, item, ctx, _, view := requiredReadFixture(t, "abcdefgh")
	id := item.WorksetBinding.Inputs[0].ID
	input := fmt.Sprintf(`{"items":[{"artifact_ref":%q,"byte_offset":0,"byte_limit":4},{"artifact_ref":%q,"byte_offset":4,"byte_limit":4}]}`, id, id)
	call := fantasy.ToolCall{ID: "batch", Name: view.Info().Name, Input: input}
	response, err := view.Run(ctx, call)
	if err != nil || response.IsError {
		t.Fatalf("batch read: %v %s", err, response.Content)
	}
	if err := c.captureRequiredArtifactRead(ctx, view, call, response, ""); err != nil {
		t.Fatal(err)
	}
	calls := make(requiredReadCalls)
	if err := c.validateRequiredArtifactReadDelivery(ctx, item.ID, calls); err != nil {
		t.Fatal(err)
	}
	transcript := &taskTranscript{evidence: []taskTranscriptRecord{
		{Event: "tool_call", Tool: call.Name, ToolCallID: call.ID, Input: input},
		{Event: "tool_result", Tool: call.Name, ToolCallID: call.ID, Output: response.Content, ReadResponseSHA256: sha256HexBytes([]byte(response.Content))},
	}}
	if _, ok, err := c.requiredReadRepairObservations(transcript, calls); !ok || err != nil {
		t.Fatalf("one authenticated response delivered both pages: %v", err)
	}
}
