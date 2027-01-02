package team

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"charm.land/fantasy"

	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/sidecar"
)

const (
	maskedTextSecret = "maskedTextLeak330"
	// A contract of no particular team: two restatable texts, one text that is
	// not, a judgment, and a value that the runtime binds.
	maskedTextSchema = `{"type":"object","additionalProperties":false,"x-hufu-pinned-candidate-repair":true,"x-hufu-restatable-fields":["/report","/gaps/*/text"],` +
		`"x-hufu-submission-fields":["status","summary","structured_payload"],"x-hufu-runtime-inputs":[{"target":"/bound","source_kind":"const"}],` +
		`"x-hufu-evidence-keys":{"pointers":["/refs/*"]},"required":["bound","report","gaps"],"properties":{"bound":{"type":"string","const":"verified"},` +
		`"report":{"type":"string","maxLength":200},"severity":{"type":"string","enum":["error","info"]},"title":{"type":"string"},"refs":{"type":"array","items":{"type":"string"}},` +
		`"gaps":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["kind","text"],"properties":{"kind":{"type":"string"},"text":{"type":"string"}}}}}}`
	maskedReportText   = "The guard is not reached unless force is set, api_token=" + maskedTextSecret + " and one caller is unchecked."
	maskedGapText      = "Retry order was not checked, api_token=" + maskedTextSecret + " hides it."
	restatedReportText = "Unless force is set the guard is not reached; one caller is unchecked."
	restatedGapText    = "The retry order could not be checked because a line is hidden."
	maskedReportPath   = "/structured_payload/report"
	maskedGapPath      = "/structured_payload/gaps/1/text"
)

func maskedTextArguments(change func(arguments, payload map[string]any)) string {
	payload := map[string]any{"report": maskedReportText, "severity": "error", "title": "Audit",
		"gaps": []any{map[string]any{"kind": "other", "text": "Tests were not run."}, map[string]any{"kind": "masked", "text": maskedGapText}}}
	arguments := map[string]any{"status": "completed_with_gaps", "summary": "Audited the guard.", "structured_payload": payload}
	if change != nil {
		change(arguments, payload)
	}
	raw, _ := json.Marshal(arguments)
	return string(raw)
}

// A rejection is preserved for restating only when the runtime can show that
// declared model text is its single cause. The class source_invalid and the
// attribution model_field are shared by refusals that stay blocked.
func TestMaskedTextRejectionIsPreservedOnlyWithProof(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, oldSchema, newSchema string
		change                     func(arguments, payload map[string]any)
		want                       []string
		diagnostic                 string
	}{
		{name: "two declared texts", want: []string{maskedGapPath, maskedReportPath}, diagnostic: "attribution=model_field"},
		{name: "one declared text", want: []string{maskedReportPath}, change: func(_, payload map[string]any) { payload["gaps"] = []any{} }},
		{name: "contract does not allow restating", oldSchema: `"x-hufu-restatable-fields":["/report","/gaps/*/text"],`, diagnostic: "attribution=model_field"},
		{name: "another text is masked too", change: func(_, payload map[string]any) { payload["title"] = "api_token=" + maskedTextSecret }, diagnostic: "attribution=model_field"},
		{name: "result summary is masked too", change: func(arguments, _ map[string]any) { arguments["summary"] = "api_token=" + maskedTextSecret }},
		{name: "nothing readable is left", change: func(_, payload map[string]any) { payload["report"] = "AKIA" + strings.Repeat("Q7", 8) }},
		{name: "runtime-bound value is masked too", oldSchema: `"const":"verified"`, newSchema: `"const":"api_token=boundLeak330"`, diagnostic: "attribution=unattributed"},
		{name: "only a runtime-bound value is masked", oldSchema: `"const":"verified"`, newSchema: `"const":"api_token=boundLeak330"`, diagnostic: "attribution=runtime_bound_source",
			change: func(_, payload map[string]any) { payload["report"], payload["gaps"] = restatedReportText, []any{} }},
		{name: "evidence key was never issued", change: func(_, payload map[string]any) { payload["refs"] = []string{evidenceKeyPrefix + "000000000000"} }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			schema := maskedTextSchema
			if tt.oldSchema != "" {
				if schema = strings.Replace(schema, tt.oldSchema, tt.newSchema, 1); schema == maskedTextSchema {
					t.Fatal("schema variant changed nothing")
				}
			}
			c, item, ctx, journal := resultCandidateFixtureWithSchema(t, schema)
			response, err := (&submitResultTool{coordinator: c, todoID: item.ID}).Run(ctx, fantasy.ToolCall{ID: "submit", Name: submitResultToolName, Input: maskedTextArguments(tt.change)})
			if err != nil || !response.IsError || !response.StopTurn || submissionFailureMetadata(response.Metadata) != RepairFailureSource || c.GetTaskResult(item.ID) != nil {
				t.Fatalf("rejection = %+v (%v), want a stopping source_invalid", response, err)
			}
			if !strings.Contains(response.Content, tt.diagnostic) || strings.Contains(response.Content, "Leak330") {
				t.Fatalf("diagnostic lacks %q or leaks: %s", tt.diagnostic, response.Content)
			}
			current := c.todoItemByID(item.ID)
			got := maskedTextFields(current)
			slices.Sort(got)
			if !slices.Equal(got, tt.want) || (current.ResultCandidate != nil) != (len(tt.want) > 0) {
				t.Fatalf("restatable fields = %v, want %v", got, tt.want)
			}
			for _, event := range journal.events {
				if strings.Contains(string(event.Payload), "Leak330") {
					t.Fatalf("event %s stores a masked value", event.Type)
				}
			}
			if current.ResultCandidate != nil && strings.Contains(string(readStoredArtifact(t, c.artifactStoreRootPath(), current.ResultCandidate.ArtifactID)), "Leak330") {
				t.Fatal("the preserved submission holds a masked value")
			}
		})
	}
	t.Run("no submission", func(t *testing.T) {
		c, item, _, _ := resultCandidateFixtureWithSchema(t, maskedTextSchema)
		if maskedTextRepairTarget(c.todoItemByID(item.ID)) || len(maskedTextFields(c.todoItemByID(item.ID))) != 0 {
			t.Fatal("a task that submitted nothing can be restated")
		}
	})
}

func TestMaskedTextRestatement(t *testing.T) {
	t.Parallel()
	report, gap := replaceEdit(maskedReportPath, restatedReportText), replaceEdit(maskedGapPath, restatedGapText)
	for _, tt := range []struct {
		name, answer string
		edits        []map[string]any
		wantReason   RepairFailureReason // empty means accepted
		wantText     string
		wantReviews  int
	}{
		{"both fields", reviewerEquivalent, []map[string]any{report, gap}, "", "", 1},
		{"meaning changed", reviewerChanged, []map[string]any{report, gap}, RepairFailureContract, "candidate_requires_review: restated wording", 1},
		{"meaning not confirmed", reviewerUncertain, []map[string]any{report, gap}, RepairFailureContract, "candidate_requires_review", 1},
		{"no reviewer available", "", []map[string]any{report, gap}, RepairFailureContract, "did not complete", 0},
		{"one field left masked", reviewerEquivalent, []map[string]any{report}, RepairFailureInvalidSchema, maskedGapPath + " was not restated", 0},
		{"mark copied", reviewerEquivalent, []map[string]any{replaceEdit(maskedReportPath, "api_token=[REDACTED] hides the guard."), gap}, RepairFailureInvalidSchema, "copies a redaction mark", 0},
		{"value written back", reviewerEquivalent, []map[string]any{replaceEdit(maskedReportPath, "The guard needs api_token="+maskedTextSecret), gap}, RepairFailureInvalidSchema, errResultCandidateRedaction.Error(), 0},
		{"text cut at the mark", reviewerEquivalent, []map[string]any{replaceEdit(maskedReportPath, "The guard is not reached unless force is set"), gap}, RepairFailureInvalidSchema, "truncates", 0},
		{"over the length limit", reviewerEquivalent, []map[string]any{replaceEdit(maskedReportPath, "Long: "+strings.Repeat("x", 200)), gap}, RepairFailureInvalidSchema, "max_length", 0},
		{"severity changed", reviewerEquivalent, []map[string]any{report, gap, replaceEdit("/structured_payload/severity", "info")}, RepairFailureInvalidSchema, "invalid_patch", 0},
		{"unaffected gap changed", reviewerEquivalent, []map[string]any{report, gap, replaceEdit("/structured_payload/gaps/0/text", "Tests passed.")}, RepairFailureInvalidSchema, "invalid_patch", 0},
		{"masked text moved", reviewerEquivalent, []map[string]any{gap, {"operation": "move", "from": maskedReportPath, "path": "/structured_payload/title"}}, RepairFailureInvalidSchema, "invalid_patch", 0},
		{"gap removed", reviewerEquivalent, []map[string]any{report, {"operation": "remove", "path": maskedGapPath}}, RepairFailureInvalidSchema, "invalid_patch", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c, item, ctx, _ := resultCandidateFixtureWithSchema(t, maskedTextSchema)
			reviewer := &condensationReviewer{answer: tt.answer}
			c.decisionPrimitiveGate = make(chan struct{}, 1)
			if tt.answer != "" {
				c.sidecarModel, c.sidecarInit = "reviewer-model", true
				c.sidecarInst = sidecar.NewSidecarForTest("reviewer-model", reviewer)
			}
			original := rejectCandidate(t, c, item, ctx, maskedTextArguments(nil))
			prompt, err := c.resultCandidateRepairPrompt(context.WithValue(ctx, todoIDKey{}, item.ID), "repair")
			if err != nil || strings.Contains(prompt, maskedTextSecret) || strings.Count(prompt, "restates the text in words") != 2 || !strings.Contains(prompt, "unless force is set") {
				t.Fatalf("repair prompt = %s (%v)", prompt, err)
			}
			raw, err := json.Marshal(map[string]any{"edits": tt.edits})
			if err != nil {
				t.Fatal(err)
			}
			// The runtime runs an edit only inside a result-only repair turn.
			response, err := (&submitResultTool{coordinator: c, todoID: item.ID, candidate: original}).Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: string(raw)})
			if err != nil || response.IsError != (tt.wantReason != "") || submissionFailureMetadata(response.Metadata) != tt.wantReason || !strings.Contains(response.Content, tt.wantText) {
				t.Fatalf("response = %+v (%v)", response, err)
			}
			if len(reviewer.prompts) != tt.wantReviews || strings.Contains(strings.Join(reviewer.prompts, "")+response.Content, maskedTextSecret) {
				t.Fatalf("reviews = %d, want %d without the masked value", len(reviewer.prompts), tt.wantReviews)
			}
			current := c.todoItemByID(item.ID).ResultCandidate
			if tt.wantReason != "" {
				if current.SHA256 != original.SHA256 || c.GetTaskResult(item.ID) != nil {
					t.Fatal("a refused revision replaced the original")
				}
				return
			}
			// Undoing the two edits gives back the preserved submission.
			before, after := candidateArguments(t, c, original), candidateArguments(t, c, current)
			for _, path := range []string{maskedReportPath, maskedGapPath} {
				masked, err := resolveJSONPointer(before, path)
				if err != nil || replaceJSONPointer(after, fixedCollectionPointerTokens(path), masked) != nil {
					t.Fatal(err)
				}
			}
			if !current.Prepared || current.ParentSHA256 != original.SHA256 || !reflect.DeepEqual(before, after) {
				t.Fatalf("repair changed another field or lost its original: %+v", current)
			}
			if stored := string(c.GetTaskResult(item.ID).StructuredPayload.Value); !strings.Contains(stored, `"bound":"verified"`) || !strings.Contains(stored, restatedGapText) {
				t.Fatalf("accepted payload = %s", stored)
			}
		})
	}
}

// maskedTextItem is a stopped submission whose masked copy was preserved.
func maskedTextItem(change func(*TodoItem)) *TodoItem {
	item := &TodoItem{
		ID: "2", Agent: "worker", Phase: PhaseExecute, Status: TaskBlocked, SideEffect: SideEffectNone,
		ResultContract:  &ResultContractRef{ID: "schemas/review.json", SchemaSHA256: "x", RequireStructured: true},
		FailureEvent:    &FailureEventPayload{FailureClass: FailureProtocol, ReceiptID: "receipt-1"},
		ResultCandidate: &ResultCandidate{Version: 1, Issues: []ResultSubmissionIssue{{Code: maskedTextIssue, Pointer: maskedReportPath}}},
		ExecutionReceipt: &ExecutionReceipt{
			TranscriptRef: "sha256-" + strings.Repeat("a", 64), WorkSubmissionFailure: RepairFailureSource,
			RepairProvenance: &RepairProvenance{FailureReason: RepairFailureSource, SubmissionReceiptID: "receipt-1"},
		},
	}
	if change != nil {
		change(item)
	}
	return item
}

func TestMaskedTextRepairTarget(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		change func(*TodoItem)
		want   bool
	}{
		{name: "preserved masked submission", want: true},
		{name: "same rejection without a preserved submission", change: func(item *TodoItem) { item.ResultCandidate = nil }},
		{name: "another issue beside the masked text", change: func(item *TodoItem) {
			item.ResultCandidate.Issues = append(item.ResultCandidate.Issues, ResultSubmissionIssue{Code: "max_length", Pointer: "/structured_payload/title"})
		}},
		{name: "receipt of another rejection", change: func(item *TodoItem) { item.FailureEvent.ReceiptID = "receipt-2" }},
		{name: "receipt missing", change: func(item *TodoItem) { item.ExecutionReceipt = nil }},
		{name: "transcript missing", change: func(item *TodoItem) { item.ExecutionReceipt.TranscriptRef = "" }},
		{name: "rejected for another reason", change: func(item *TodoItem) { item.ExecutionReceipt.WorkSubmissionFailure = RepairFailureContract }},
		{name: "cancelled automatic restatement", change: func(item *TodoItem) {
			item.ExecutionReceipt.RepairProvenance = &RepairProvenance{Attempted: true, RepairAttempts: 1, FailureReason: repairFailurePreparation}
		}},
		{name: "repair already attempted", change: func(item *TodoItem) { item.ExecutionReceipt.RepairProvenance.Attempted = true }},
		{name: "repair already granted", change: func(item *TodoItem) {
			item.ExecutionReceipt.RepairProvenance.OperatorGrants = []ResultRepairGrant{{RunID: "run-2", AdditionalAttempts: 1}}
		}},
		{name: "task with side effects", change: func(item *TodoItem) { item.SideEffect = SideEffectExternalWrite }},
		{name: "isolated workspace", change: func(item *TodoItem) {
			item.WorkerWorkspace = &WorkerWorkspacePolicy{EffectiveMode: agent.WorkerWorkspaceIsolated}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			item := maskedTextItem(tt.change)
			if got := maskedTextRepairTarget(item); got != tt.want {
				t.Fatalf("target = %v, want %v", got, tt.want)
			}
			if err := validateResultRepairTarget(item); (err == nil) != tt.want {
				t.Fatalf("repair admission = %v, want admitted %v", err, tt.want)
			}
		})
	}

	// The grant adds the one existing correction and is not mistaken for the
	// continuation of a cancelled turn.
	granted := maskedTextItem(func(item *TodoItem) {
		item.ExecutionReceipt.WorkSubmissionFailure = RepairFailureInvalidSchema
		item.ExecutionReceipt.RepairProvenance.OperatorGrants = []ResultRepairGrant{{RunID: "run-2", BranchID: "main", AdditionalAttempts: maskedTextRepairTurns}}
	})
	if limit := taskProtocolRepairAttemptLimit(granted); limit != 1 || cancelledRepairContinued(granted.ExecutionReceipt) {
		t.Fatalf("granted attempts = %d, continued = %v", limit, cancelledRepairContinued(granted.ExecutionReceipt))
	}
	if unauthorizedMaskedText(granted) != nil || unauthorizedMaskedText(maskedTextItem(func(item *TodoItem) { item.ExecutionReceipt = nil })) == nil {
		t.Fatal("a preserved submission may enter repair only with a grant")
	}
}

func TestRestatableFieldsDeclaration(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, old, new string
		wantErr        bool
	}{
		{name: "free model text"},
		{"no pinned repair", `"x-hufu-pinned-candidate-repair":true,`, "", true},
		{"judgment", `["/report",`, `["/severity",`, true},
		{"evidence reference", `["/report",`, `["/refs/*",`, true},
		{"runtime-owned value", `["/report",`, `["/bound",`, true},
		{"undeclared field", `["/report",`, `["/other",`, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			compiled, err := CompileResultContractDocument("masked.json", []byte(strings.Replace(maskedTextSchema, tt.old, tt.new, 1)))
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, want error %v", err, tt.wantErr)
			}
			if err == nil && (!selectsPayloadField(compiled.restatableFields, maskedGapPath) || selectsPayloadField(compiled.restatableFields, "/structured_payload/title") || selectsPayloadField(compiled.restatableFields, "/summary")) {
				t.Fatal("declaration selects the wrong fields")
			}
		})
	}
}

// A structural rejection runs before the canonical masking check. Filling the
// missing field must not commit a masked sibling from the durable copy.
func TestMaskedTextBesideMissingField(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		blocked    bool
	}{
		{"readable", "observed", false},
		{"masked", maskedGapText, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const schema = `{"type":"object","x-hufu-pinned-candidate-repair":true,"required":["rows"],"properties":{"rows":{"type":"array","items":{"type":"object","required":["note","decision"],"properties":{"note":{"type":"string"},"decision":{"type":"string"}}}}}}`
			c, item, ctx, _ := resultCandidateFixtureWithSchema(t, schema)
			raw := `{"status":"success","summary":"audit","structured_payload":{"rows":[{"note":"first","decision":"keep"},{"note":"` + tc.text + `"}]}}`
			pin := rejectCandidate(t, c, item, ctx, raw)
			if len(pin.Issues) != 1 || pin.Issues[0].Code != "missing_property" || len(maskedTextFields(c.todoItemByID(item.ID))) != 0 {
				t.Fatalf("unexpected candidate issues: %v", pin.Issues)
			}
			prompt, promptErr := c.resultCandidateRepairPrompt(context.WithValue(ctx, todoIDKey{}, item.ID), "")
			tool := &submitResultTool{coordinator: c, todoID: item.ID, candidate: pin}
			response, err := tool.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: `{"edits":[{"operation":"add","path":"/structured_payload/rows/1/decision","value":"keep"}]}`})
			if err != nil || strings.Contains(prompt+response.Content, maskedTextSecret) {
				t.Fatal("repair failed or exposed original text")
			}
			if tc.blocked {
				if promptErr == nil || !strings.Contains(promptErr.Error(), candidateReviewMarker) || !response.IsError || c.GetTaskResult(item.ID) != nil || c.todoItemByID(item.ID).ResultCandidate.SHA256 != pin.SHA256 {
					t.Fatalf("masked sibling entered structural repair: prompt error %v, rejected %t", promptErr, response.IsError)
				}
			} else if promptErr != nil || response.IsError || c.GetTaskResult(item.ID) == nil {
				t.Fatalf("readable candidate failed: %v %s", promptErr, response.Content)
			}
		})
	}
}

func TestRestatableFieldsExcludeToolEvidence(t *testing.T) {
	for _, field := range []string{"/findings/*/analysis", "/findings/*/sources/*/quote", "/findings/*/sources/*/key", "/findings/*/sources/*/call_id"} {
		t.Run(field, func(t *testing.T) {
			schema := strings.Replace(evidenceTestSchema, "{", `{"x-hufu-pinned-candidate-repair":true,"x-hufu-restatable-fields":["`+field+`"],`, 1)
			_, err := CompileResultContractDocument("proof.json", []byte(schema))
			if (err == nil) != (field == "/findings/*/analysis") {
				t.Fatalf("unexpected restatement permission for %s: %v", field, err)
			}
		})
	}
}

func TestRestatableFieldsExcludeSourceIdentity(t *testing.T) {
	const schema = `{
		"type":"object","x-hufu-pinned-candidate-repair":true,
		"x-hufu-restatable-fields":["/rows/*/FIELD"],
		"x-hufu-workset-inputs":{"items_pointer":"/rows","item_id_pointer":"/assignment","binding":"assigned"},
		"x-hufu-evidence-inputs":{"items_pointer":"/rows","task_id_pointer":"/origin","hash_pointer":"/digest","complete_pointer":"/done","value_bindings":{"/topic":"/name"}},
		"x-hufu-evidence-references":{"items_pointer":"/rows","task_id_pointer":"/owner","references_pointer":"/links","exclude_task_id_pointer":"/excluded","when":{"pointer":"/kind","value":"linked"},"source_link":{"pointer":"/bound","fields":{"id":"/id"}}},
		"properties":{"done":{"type":"boolean"},"rows":{"type":"array","items":{"type":"object","properties":{
			"assignment":{"type":"string"},"origin":{"type":"string"},"digest":{"type":"string"},"topic":{"type":"string"},"owner":{"type":"string"},
			"links":{"type":"array","items":{"type":"string"}},"excluded":{"type":"string"},"kind":{"type":"string"},"id":{"type":"string"},"note":{"type":"string"}
		}}}}
	}`
	for _, field := range []string{"note", "assignment", "origin", "digest", "topic", "owner", "links/*", "excluded", "kind", "id"} {
		_, err := CompileResultContractDocument("source.json", []byte(strings.Replace(schema, "FIELD", field, 1)))
		if (err == nil) != (field == "note") || err != nil && !strings.Contains(err.Error(), "reference or runtime-owned") {
			t.Errorf("restatement of %s: %v", field, err)
		}
	}
}
