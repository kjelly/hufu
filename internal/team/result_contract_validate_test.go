package team

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"charm.land/fantasy"

	"github.com/kjelly/hufu/internal/execution"
	"github.com/kjelly/hufu/internal/runtimestore"
)

func compiledReviewContract(t *testing.T, requireStructured bool) (*CompiledResultContract, ResultContractRef) {
	t.Helper()
	dir := t.TempDir()
	writeResultContractSchema(t, dir, "schemas/review.json", reviewResultSchema)
	compiled, err := compileResultContractSchema(dir, "schemas/review.json")
	if err != nil {
		t.Fatal(err)
	}
	return compiled, compiled.ref(requireStructured)
}

func TestResultPayloadJSONRoundTrip(t *testing.T) {
	t.Parallel()
	compiled, ref := compiledReviewContract(t, true)
	original, err := validateStructuredResultPayload(compiled, ref, []byte(`{"verdict":"approve","max_tokens":9007199254740993,"findings":[{"summary":"retained <&>\n世界"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	c := newTestCoordinator(t)
	c.session.ResultContracts = map[string]*CompiledResultContract{ref.ID: compiled}
	for _, format := range []string{"compact", "indented", "checkpoint", "legacy_checkpoint"} {
		t.Run(format, func(t *testing.T) {
			var restored ResultPayload
			if strings.HasSuffix(format, "checkpoint") {
				workspace := t.TempDir()
				snapshot, err := ResolveRunInputSnapshot([]RunInputDefinition{{Name: "scope", Schema: RunInputSchema{Type: "object", Properties: map[string]RunInputSchema{"count": {Type: "integer"}}}, Default: json.RawMessage(`{"count":3}`)}}, nil, "run", "invocation", "demo")
				if err != nil {
					t.Fatal(err)
				}
				session := NewSession()
				session.RunInputSnapshots = []RunInputSnapshot{*snapshot}
				session.ActiveRunInputSnapshotID = snapshot.ID
				outputs, outputsHash, err := CanonicalizeRuntimeOutputs(map[string]any{"diagnostics": strings.Repeat("complete diagnostic\n", 100), "passed": false})
				if err != nil {
					t.Fatal(err)
				}
				receipt := &ExecutionReceipt{RunID: "run", TaskID: "3", Attempt: 1, RunInputSnapshotID: snapshot.ID, RunInputSnapshotHash: snapshot.SnapshotHash, RuntimeOutputsHash: outputsHash, ResultContractID: ref.ID, ResultContractSHA256: ref.SchemaSHA256, ResultPayloadSHA256: original.SHA256, ResultValidation: ResultValidationValid, ExitCode: new(0)}
				session.Tasks = []*TodoItem{{ID: "3", Status: TaskDone, ResultContract: ref.clone(), ExecutionReceipt: receipt, TypedResult: &TaskResult{TaskID: "3", Status: TaskResultStatusSuccess, Source: "runtime", RuntimeOutputs: outputs, RuntimeOutputsHash: outputsHash, StructuredPayload: original}}}
				if format == "legacy_checkpoint" {
					data, err := json.MarshalIndent(session, "", "  ")
					if err != nil {
						t.Fatal(err)
					}
					if err := workspaceDocs(workspace).putDocument(runtimestore.DocumentSession, data); err != nil {
						t.Fatal(err)
					}
				} else if err := SaveSession(workspace, session); err != nil {
					t.Fatal(err)
				}
				stored, exists, err := workspaceDocs(workspace).getDocument(runtimestore.DocumentSession)
				if err != nil || !exists {
					t.Fatalf("read persisted document: %v", err)
				}
				// Use a plain wire probe so typed normalization cannot hide a
				// writer that reindents a newly stored canonical payload.
				var probe struct {
					Tasks []struct {
						TypedResult struct {
							Payload struct{ Value json.RawMessage } `json:"structured_payload"`
						} `json:"typed_result"`
					} `json:"tasks"`
				}
				if err := json.Unmarshal(stored, &probe); err != nil {
					t.Fatal(err)
				}
				sum := sha256.Sum256(probe.Tasks[0].TypedResult.Payload.Value)
				if matches := hex.EncodeToString(sum[:]) == original.SHA256; matches != (format == "checkpoint") {
					t.Fatal("new persistence changed canonical bytes or legacy fixture lost its indentation")
				}
				loaded, exists, err := LoadSessionReadOnly(workspace)
				if err != nil || !exists || loaded == nil || len(loaded.Tasks) != 1 {
					t.Fatalf("load canonical checkpoint: %v", err)
				}
				if err := ValidateRunInputSnapshot(&loaded.RunInputSnapshots[0]); err != nil || loaded.RunInputSnapshots[0].SnapshotHash != snapshot.SnapshotHash {
					t.Fatalf("checkpoint changed frozen inputs: %v", err)
				}
				if !reflect.DeepEqual(loaded.Tasks[0].ExecutionReceipt, receipt) || !reflect.DeepEqual(loaded.Tasks[0].TypedResult.RuntimeOutputs, outputs) || loaded.Tasks[0].TypedResult.RuntimeOutputsHash != outputsHash {
					t.Fatal("persistence changed canonical receipts or truncated runtime diagnostics")
				}
				restored = *loaded.Tasks[0].TypedResult.StructuredPayload
			} else {
				var data []byte
				if format == "indented" {
					data, err = json.MarshalIndent(original, "", "  ")
				} else {
					data, err = json.Marshal(original)
				}
				if err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(data, &restored); err != nil {
					t.Fatal(err)
				}
			}
			if restored.SHA256 != original.SHA256 || restored.Contract != original.Contract || !bytes.Equal(restored.Value, original.Value) {
				t.Fatal("JSON formatting changed the accepted payload or its identity")
			}
			source := &TodoItem{ID: "3", ResultContract: ref.clone(), TypedResult: &TaskResult{StructuredPayload: &restored}}
			if err := c.validateAcceptedDependencyPayload(source); err != nil {
				t.Fatalf("accepted payload failed dependency admission after persistence: %v", err)
			}
		})
	}
	data, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	var tampered ResultPayload
	if err := json.Unmarshal(bytes.Replace(data, []byte("retained"), []byte("changed"), 1), &tampered); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(tampered.Value)
	if tampered.SHA256 != original.SHA256 || hex.EncodeToString(sum[:]) == original.SHA256 {
		t.Fatal("decoding rewrote or concealed an invalid hash")
	}
	if err := c.validateAcceptedDependencyPayload(&TodoItem{ID: "3", ResultContract: ref.clone(), TypedResult: &TaskResult{StructuredPayload: &tampered}}); err == nil {
		t.Fatal("dependency admission accepted a changed payload")
	}
}

func TestValidateStructuredResultPayload(t *testing.T) {
	t.Parallel()
	compiled, ref := compiledReviewContract(t, true)
	valid, err := validateStructuredResultPayload(compiled, ref, []byte(`{"verdict":"approve","max_tokens":7,"findings":[{"summary":"ok"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	reordered, err := validateStructuredResultPayload(compiled, ref, []byte(`{ "findings":[{"summary":"ok"}], "max_tokens":7, "verdict":"approve" }`))
	if err != nil {
		t.Fatal(err)
	}
	if valid.SHA256 != reordered.SHA256 || string(valid.Value) != string(reordered.Value) || valid.Contract != ref {
		t.Fatalf("canonical payloads differ: %#v vs %#v", valid, reordered)
	}

	tests := []struct {
		name    string
		payload string
		want    string
	}{
		{name: "missing required", payload: `{"findings":[]}`, want: "verdict"},
		{name: "enum mismatch", payload: `{"verdict":"maybe"}`, want: "/verdict"},
		{name: "type mismatch", payload: `{"verdict":"approve","max_tokens":"seven"}`, want: "/max_tokens"},
		{name: "additional property", payload: `{"verdict":"approve","extra":1}`, want: "extra"},
		{name: "malformed JSON", payload: `{"verdict":`, want: "not a single JSON value"},
		{name: "trailing value", payload: `{"verdict":"approve"} {}`, want: "not a single JSON value"},
		{name: "secret-like content", payload: `{"verdict":"approve","findings":[{"summary":"Authorization: Bearer sk-live-abcdef123456"}]}`, want: "secret-like content"},
		{name: "oversized", payload: `{"verdict":"approve","findings":[{"summary":"` + strings.Repeat("x", resultPayloadMaxBytes) + `"}]}`, want: "byte limit"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := validateStructuredResultPayload(compiled, ref, []byte(tt.payload))
			if err == nil || !strings.Contains(err.Error(), structuredPayloadInvalidCode) || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want %s mentioning %q", err, structuredPayloadInvalidCode, tt.want)
			}
		})
	}
	if _, err := validateStructuredResultPayload(nil, ref, []byte(`{}`)); err == nil || !strings.Contains(err.Error(), resultContractDriftCode) {
		t.Fatalf("missing schema error = %v, want drift", err)
	}
}

func TestValidationErrorsAreBounded(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	properties := make([]string, 0, 30)
	for i := range 30 {
		properties = append(properties, `"p`+string(rune('a'+i%26))+strings.Repeat("x", i/26)+`":{"type":"integer"}`)
	}
	writeResultContractSchema(t, dir, "wide.json", `{"type":"object","properties":{`+strings.Join(properties, ",")+`}}`)
	compiled, err := compileResultContractSchema(dir, "wide.json")
	if err != nil {
		t.Fatal(err)
	}
	values := make([]string, 0, 30)
	for i := range 30 {
		values = append(values, `"p`+string(rune('a'+i%26))+strings.Repeat("x", i/26)+`":"not an integer"`)
	}
	_, err = validateStructuredResultPayload(compiled, compiled.ref(true), []byte(`{`+strings.Join(values, ",")+`}`))
	if err == nil {
		t.Fatal("invalid payload accepted")
	}
	lines := strings.Count(err.Error(), "\n- ")
	if lines > resultPayloadMaxErrors+1 || !strings.Contains(err.Error(), "more") {
		t.Fatalf("validation error has %d lines, want at most %d plus a summary: %v", lines, resultPayloadMaxErrors, err)
	}
}

func TestValidationErrorsExposeNestedReferenceLeafPaths(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeResultContractSchema(t, dir, "nested.json", `{
	  "type":"object", "properties":{"findings":{"type":"array","items":{"$ref":"#/$defs/finding"}}},
	  "$defs":{
	    "finding":{"type":"object","properties":{"sources":{"type":"array","items":{"$ref":"#/$defs/source"}}}},
	    "source":{"type":"object","required":["independence_group","a/b~c"],
	      "properties":{"page_status":{"enum":["fetched","inaccessible"]}},
	      "allOf":[{"if":{"properties":{"page_status":{"const":"fetched"}},"required":["page_status"]},
	        "then":{"required":["quote"],"properties":{"quote":{"type":"string","minLength":1}}}}]}
	  }
	}`)
	compiled, err := compileResultContractSchema(dir, "nested.json")
	if err != nil {
		t.Fatal(err)
	}
	_, err = validateStructuredResultPayload(compiled, compiled.ref(true), []byte(`{"findings":[{"sources":[{"page_status":"fetched"}]}]}`))
	if err == nil {
		t.Fatal("invalid nested source accepted")
	}
	for _, pointer := range []string{"/findings/0/sources/0/independence_group", "/findings/0/sources/0/a~1b~0c", "/findings/0/sources/0/quote"} {
		if !strings.Contains(err.Error(), pointer+": missing required property") {
			t.Errorf("diagnostic does not identify %s: %v", pointer, err)
		}
	}
	if strings.Contains(err.Error(), "validation failed") {
		t.Fatalf("wrapper replaced actionable leaves: %v", err)
	}
}

func TestValidationErrorBudgetCountsLeavesNotReferenceWrappers(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeResultContractSchema(t, dir, "many.json", `{"type":"array","items":{"$ref":"#/$defs/item"},"$defs":{"item":{"type":"object","required":["origin"]}}}`)
	compiled, err := compileResultContractSchema(dir, "many.json")
	if err != nil {
		t.Fatal(err)
	}
	_, err = validateStructuredResultPayload(compiled, compiled.ref(true), []byte("["+strings.Repeat("{},", 24)+"{}]"))
	if err == nil {
		t.Fatal("invalid payload accepted")
	}
	if got := strings.Count(err.Error(), "missing required property"); got != resultPayloadMaxErrors {
		t.Fatalf("actionable leaves = %d, want %d: %v", got, resultPayloadMaxErrors, err)
	}
	if !strings.Contains(err.Error(), "and 5 more") || strings.Contains(err.Error(), "validation failed") {
		t.Fatalf("unhelpful bounded diagnostic: %v", err)
	}
}

// A validated payload survives durable event redaction byte-for-byte, so
// its hash still matches after a round trip through the event store.
func TestStructuredPayloadIsStableAcrossEventRedaction(t *testing.T) {
	t.Parallel()
	compiled, ref := compiledReviewContract(t, true)
	payload, err := validateStructuredResultPayload(compiled, ref, []byte(`{"verdict":"approve","max_tokens":3,"findings":[{"summary":"password handling is correct"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(map[string]any{"typed_result": &TaskResult{Status: "success", Summary: "done", StructuredPayload: payload}})
	if err != nil {
		t.Fatal(err)
	}
	redacted, err := redactJSONPreservingRuntimeOutputs(encoded)
	if err != nil {
		t.Fatal(err)
	}
	// Mirror the event store append path, which compacts after redaction.
	var compact bytes.Buffer
	if err := json.Compact(&compact, redacted); err != nil {
		t.Fatal(err)
	}
	redacted = compact.Bytes()
	var decoded struct {
		TypedResult TaskResult `json:"typed_result"`
	}
	if err := json.Unmarshal(redacted, &decoded); err != nil {
		t.Fatal(err)
	}
	got := decoded.TypedResult.StructuredPayload
	if got == nil || string(got.Value) != string(payload.Value) || got.SHA256 != payload.SHA256 {
		t.Fatalf("payload after redaction = %#v, want %#v", got, payload)
	}
}

func resultContractCoordinator(t *testing.T, requireStructured bool) (*Coordinator, *TodoItem) {
	t.Helper()
	compiled, ref := compiledReviewContract(t, requireStructured)
	c := &Coordinator{
		taskTracker: NewTaskTracker(),
		session:     &TeamSession{ResultContracts: map[string]*CompiledResultContract{compiled.ID: compiled}},
	}
	item := c.taskTracker.TodoList().AddBatch([]TodoSpec{{
		Agent: "worker", Desc: "review", ResultContract: &ref,
		ExecutionTarget: execution.ExecutionTarget{Backend: "ollama", Model: "m"},
	}})[0]
	return c, item
}

func TestStructuredPayloadForSubmission(t *testing.T) {
	t.Parallel()
	c, item := resultContractCoordinator(t, true)
	if _, msg := c.structuredPayloadForSubmission(item.ID, nil); !strings.Contains(msg, structuredPayloadMissingCode) {
		t.Fatalf("missing required payload message = %q", msg)
	}
	if _, msg := c.structuredPayloadForSubmission(item.ID, json.RawMessage(`{"verdict":"nope"}`)); !strings.Contains(msg, structuredPayloadInvalidCode) {
		t.Fatalf("invalid payload message = %q", msg)
	}
	if got := c.takeResultValidationFailures(item.ID); got != 1 {
		t.Fatalf("validation failures = %d, want 1", got)
	}
	payload, msg := c.structuredPayloadForSubmission(item.ID, json.RawMessage(`{"verdict":"approve"}`))
	if msg != "" || payload == nil {
		t.Fatalf("valid payload = %#v, %q", payload, msg)
	}

	optional, optionalItem := resultContractCoordinator(t, false)
	if payload, msg := optional.structuredPayloadForSubmission(optionalItem.ID, json.RawMessage(`null`)); payload != nil || msg != "" {
		t.Fatalf("optional contract without a payload = %#v, %q", payload, msg)
	}

	plain := &Coordinator{taskTracker: NewTaskTracker(), session: &TeamSession{}}
	plainItem := plain.taskTracker.TodoList().AddBatch([]TodoSpec{{Agent: "worker", Desc: "plain"}})[0]
	if _, msg := plain.structuredPayloadForSubmission(plainItem.ID, json.RawMessage(`{"verdict":"approve"}`)); !strings.Contains(msg, "no result contract") {
		t.Fatalf("payload without a contract message = %q", msg)
	}

	drifted, driftedItem := resultContractCoordinator(t, true)
	for _, compiled := range drifted.session.ResultContracts {
		compiled.SchemaSHA256 = "changed"
	}
	if _, msg := drifted.structuredPayloadForSubmission(driftedItem.ID, json.RawMessage(`{"verdict":"approve"}`)); !strings.Contains(msg, resultContractDriftCode) {
		t.Fatalf("drifted contract message = %q", msg)
	}
}

func TestSubmitResultToolValidatesStructuredPayload(t *testing.T) {
	t.Parallel()
	c, item := resultContractCoordinator(t, true)
	tool := &submitResultTool{coordinator: c, todoID: item.ID}
	info := tool.Info()
	if _, ok := info.Parameters["structured_payload"]; !ok || !slices.Contains(info.Required, "structured_payload") {
		t.Fatalf("submit_result info lacks a required structured_payload: %#v / %v", info.Parameters["structured_payload"], info.Required)
	}

	rejected, err := tool.Run(occurrenceTestContext(c, item.ID, 1), fantasy.ToolCall{
		Name: "submit_result", Input: `{"status":"success","summary":"reviewed"}`,
	})
	if err != nil || !rejected.IsError || !strings.Contains(rejected.Content, structuredPayloadMissingCode) {
		t.Fatalf("submission without a payload = %#v, %v", rejected, err)
	}
	forged, err := tool.Run(occurrenceTestContext(c, item.ID, 1), fantasy.ToolCall{
		Name: "submit_result", Input: `{"status":"success","summary":"reviewed","structured_payload":{"verdict":"approve"},"contract":{"id":"forged"}}`,
	})
	if err != nil || !forged.IsError {
		t.Fatalf("submission with a forged contract field = %#v, %v", forged, err)
	}
	accepted, err := tool.Run(occurrenceTestContext(c, item.ID, 1), fantasy.ToolCall{
		Name: "submit_result", Input: `{"status":"success","summary":"reviewed","structured_payload":{"verdict":"approve"}}`,
	})
	if err != nil || accepted.IsError {
		t.Fatalf("valid submission = %#v, %v", accepted, err)
	}
	stored := c.GetTaskResult(item.ID)
	if stored == nil || stored.StructuredPayload == nil || stored.StructuredPayload.Contract != *item.ResultContract || string(stored.StructuredPayload.Value) != `{"verdict":"approve"}` {
		t.Fatalf("stored result = %#v", stored)
	}
	if !strings.Contains(stored.FormatForContext(), `Structured Payload (contract schemas/review.json`) {
		t.Fatalf("coordinator context omits the payload: %q", stored.FormatForContext())
	}
}

func TestProviderVisibleResultPayloadSchema(t *testing.T) {
	t.Parallel()
	compiled, ref := compiledReviewContract(t, true)
	// Local definitions are inlined and unsupported constraints stay at the
	// runtime boundary; the provider still sees required nested fields.
	projected := providerVisibleResultPayloadSchema(ref, compiled)
	if projected["type"] != "object" || !strings.Contains(projected["description"].(string), ref.ID) || projected["properties"] == nil || !dynamicSchemaEligible(projected) {
		t.Fatalf("projected property = %#v", projected)
	}
	dir := t.TempDir()
	writeResultContractSchema(t, dir, "simple.json", `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","required":["verdict"],"properties":{"verdict":{"type":"string","enum":["approve","reject"]}}}`)
	simple, err := compileResultContractSchema(dir, "simple.json")
	if err != nil {
		t.Fatal(err)
	}
	embedded := providerVisibleResultPayloadSchema(simple.ref(true), simple)
	if embedded["properties"] == nil || embedded["$schema"] != nil {
		t.Fatalf("embedded property = %#v", embedded)
	}
}

func TestResultContractPromptSection(t *testing.T) {
	t.Parallel()
	compiled, ref := compiledReviewContract(t, true)
	local := resultContractPromptSection(&ref, compiled, false)
	external := resultContractPromptSection(&ref, compiled, true)
	if !strings.Contains(local, "`structured_payload`") || !strings.Contains(local, "is required") || !strings.Contains(local, `"verdict"`) {
		t.Fatalf("local prompt = %q", local)
	}
	if !strings.Contains(external, "`structured_payload_json`") {
		t.Fatalf("external prompt = %q", external)
	}
	if resultContractPromptSection(nil, nil, false) != "" {
		t.Fatal("a task without a contract got a result contract prompt")
	}
}

func TestCanonicalExternalStructuredPayload(t *testing.T) {
	t.Parallel()
	compiled, ref := compiledReviewContract(t, true)
	text := func(s string) *string { return &s }
	contracted := AttemptRequest{Task: TaskDef{ResultContract: &ref}, resultContractSchema: compiled}
	tests := []struct {
		name     string
		request  AttemptRequest
		proposal *WorkerResultProposal
		want     string
		payload  bool
	}{
		{name: "valid payload", request: contracted, proposal: &WorkerResultProposal{StructuredPayloadJSON: text(`{"verdict":"reject"}`)}, payload: true},
		{name: "required payload missing", request: contracted, proposal: &WorkerResultProposal{}, want: structuredPayloadMissingCode},
		{name: "invalid payload", request: contracted, proposal: &WorkerResultProposal{StructuredPayloadJSON: text(`{"verdict":1}`)}, want: structuredPayloadInvalidCode},
		{name: "payload without a contract", request: AttemptRequest{}, proposal: &WorkerResultProposal{StructuredPayloadJSON: text(`{}`)}, want: "must be null"},
		{name: "null without a contract", request: AttemptRequest{}, proposal: &WorkerResultProposal{}},
		{name: "drifted schema", request: AttemptRequest{Task: TaskDef{ResultContract: &ref}}, proposal: &WorkerResultProposal{StructuredPayloadJSON: text(`{"verdict":"reject"}`)}, want: resultContractDriftCode},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payload, err := canonicalExternalStructuredPayload(tt.request, tt.proposal, nil)
			if tt.want != "" {
				if err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Fatalf("error = %v, want %q", err, tt.want)
				}
				return
			}
			if err != nil || (payload != nil) != tt.payload {
				t.Fatalf("payload = %#v, err = %v", payload, err)
			}
		})
	}
	if _, ok := codexWorkerResultProposalSchema()["properties"].(map[string]any)["structured_payload_json"]; !ok {
		t.Fatal("codex proposal schema lacks structured_payload_json")
	}
}

func TestApplyResultContractReceipt(t *testing.T) {
	t.Parallel()
	c, item := resultContractCoordinator(t, true)
	c.recordResultValidationFailure(item.ID)
	receipt := ExecutionReceipt{}
	c.applyResultContractReceipt(item.ID, nil, &receipt)
	if receipt.ResultContractID != item.ResultContract.ID || receipt.ResultValidation != ResultValidationInvalid || receipt.ResultValidationFailures != 1 {
		t.Fatalf("receipt after a rejected payload = %#v", receipt)
	}
	payload := &ResultPayload{Contract: *item.ResultContract, Value: json.RawMessage(`{}`), SHA256: "abc"}
	c.applyResultContractReceipt(item.ID, &TaskResult{StructuredPayload: payload}, &receipt)
	if receipt.ResultValidation != ResultValidationValid || receipt.ResultPayloadSHA256 != "abc" || receipt.ResultValidationFailures != 1 {
		t.Fatalf("receipt after a repaired payload = %#v", receipt)
	}
	metrics := RunMetrics{}
	accumulateResultContractMetrics(&metrics, receipt, "")
	if metrics.StructuredResultValidationFailures != 1 {
		t.Fatalf("metrics = %d, want 1", metrics.StructuredResultValidationFailures)
	}

	plain := &Coordinator{taskTracker: NewTaskTracker()}
	plainItem := plain.taskTracker.TodoList().AddBatch([]TodoSpec{{Agent: "worker", Desc: "plain"}})[0]
	plainReceipt := ExecutionReceipt{}
	plain.applyResultContractReceipt(plainItem.ID, nil, &plainReceipt)
	if plainReceipt.ResultContractID != "" || plainReceipt.ResultValidation != "" {
		t.Fatalf("receipt for a task without a contract = %#v", plainReceipt)
	}
}

// A require-structured task never completes from promoted free text.
func TestRequireStructuredTaskIsNeverPromotedFromFreeText(t *testing.T) {
	t.Parallel()
	ref := ResultContractRef{ID: "schemas/review.json", SchemaSHA256: "x", RequireStructured: true}
	task := TaskDef{Agent: "worker", Goal: "review", ResultContract: &ref}
	if promoted := promoteValidatedReadOnlyHandoff(task, "1", "worker", "## Review\nLooks good."); promoted != nil {
		t.Fatalf("require-structured task was promoted: %#v", promoted)
	}
	optional := ref
	optional.RequireStructured = false
	task.ResultContract = &optional
	if promoted := promoteValidatedReadOnlyHandoff(task, "1", "worker", "## Review\nLooks good."); promoted == nil {
		t.Fatal("an optional-contract task lost free-text promotion")
	}
}

// The resumed TaskDef keeps the admitted contract identity.
func TestTaskDefFromTodoItemKeepsResultContract(t *testing.T) {
	t.Parallel()
	ref := &ResultContractRef{ID: "schemas/review.json", SchemaSHA256: "x", RequireStructured: true}
	task := taskDefFromTodoItem(&TodoItem{ID: "1", Agent: "worker", Goal: "g", ResultContract: ref})
	if task.ResultContract == nil || *task.ResultContract != *ref || task.ResultContract == ref {
		t.Fatalf("resumed task contract = %#v", task.ResultContract)
	}
}

func TestResultProtocolInstructionsIncludeResultContract(t *testing.T) {
	t.Parallel()
	compiled, ref := compiledReviewContract(t, true)
	c := &Coordinator{session: &TeamSession{ResultContracts: map[string]*CompiledResultContract{compiled.ID: compiled}}}
	task := TaskDef{Agent: "worker", Execution: ExecutionContract{RequiresResult: true}, ResultContract: &ref}
	got := c.resultProtocolInstructions("", task, map[string]bool{"submit_result": true})
	if !strings.Contains(got, "## Result Contract") {
		t.Fatalf("instructions lack the result contract section: %q", got)
	}
	task.Execution.RequiresResult = false
	if got := c.resultProtocolInstructions("", task, map[string]bool{"submit_result": true}); got != "" {
		t.Fatalf("a task without a result protocol got instructions: %q", got)
	}
}
