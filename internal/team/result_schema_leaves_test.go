package team

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

// propertyNamesRefSchema limits a model-owned map's keys through $ref, as the
// hufu-pr report does, beside a runtime-owned /bound map with the same shape.
const propertyNamesRefSchema = `{"type":"object","$defs":{"key":{"enum":["patch_redaction"]}},"properties":{"bound":{"type":"object","propertyNames":{"$ref":"#/$defs/key"}},"labels":{"type":"object","propertyNames":{"$ref":"#/$defs/key"},"additionalProperties":{"type":"string"}}}}`

// propertyNamesRuntimeSiblingSchema mirrors a runtime-owned /bound object
// whose own keys (such as "status") are valid, beside a model-owned /labels
// map whose keys are restricted by propertyNames + $ref.
const propertyNamesRuntimeSiblingSchema = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["bound", "labels"],
  "$defs": {"key": {"enum": ["patch_redaction"]}},
  "properties": {
    "bound": {"type": "object", "const": {"status": "ok"}},
    "labels": {"type": "object", "propertyNames": {"$ref": "#/$defs/key"}, "additionalProperties": {"type": "string"}}
  },
  "x-hufu-runtime-inputs": [{"target": "/bound", "source_kind": "const"}]
}`

func TestResultCollectionPropertyNamesViolationNamesTheKeyAndStaysRepairable(t *testing.T) {
	for _, tc := range []struct {
		name, schema, payload, pointer, forbiddenPointer, key string
		want                                                  bool
	}{
		{"model key", propertyNamesRefSchema, `{"bound":{},"labels":{"missing_context":"x"}}`, "/labels/missing_context", "", "missing_context", true},
		{"escaped slash", propertyNamesRefSchema, `{"bound":{},"labels":{"a/b":"x"}}`, "/labels/a~1b", "", "a/b", true},
		{"escaped tilde", propertyNamesRefSchema, `{"bound":{},"labels":{"a~b":"x"}}`, "/labels/a~0b", "", "a~b", true},
		{"runtime-owned key", propertyNamesRefSchema, `{"bound":{"missing_context":"x"},"labels":{}}`, "/bound/missing_context", "", "missing_context", false},
		{"mixed model and runtime keys", propertyNamesRefSchema, `{"bound":{"stale":"x"},"labels":{"missing_context":"x"}}`, "/bound/stale", "", "stale", false},
		{"colliding valid runtime key", propertyNamesRuntimeSiblingSchema, `{"bound":{"status":"ok"},"labels":{"status":"x"}}`, "/labels/status", "/bound/status", "status", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			compiled, err := CompileResultContractDocument("claims.json", []byte(tc.schema))
			if err != nil {
				t.Fatal(err)
			}
			compiled.runtimeInputs = []resultRuntimeInputSpec{{Target: "/bound"}}
			_, err = validateStructuredResultPayload(compiled, compiled.ref(true), []byte(tc.payload))
			if err == nil {
				t.Fatal("expected a propertyNames violation")
			}
			message := err.Error()
			if strings.Contains(message, "- /: ") || !strings.Contains(message, "- "+tc.pointer+": property name "+strconv.Quote(tc.key)+" is not allowed") {
				t.Fatalf("diagnostic lacks the full pointer and key %s:\n%s", tc.pointer, message)
			}
			if tc.forbiddenPointer != "" && strings.Contains(message, tc.forbiddenPointer) {
				t.Fatalf("diagnostic misattributed key to %s:\n%s", tc.forbiddenPointer, message)
			}
			if got := collectionModelSchemaFailure(compiled, nil, err); got != tc.want {
				t.Fatalf("repairable=%t want=%t", got, tc.want)
			}
		})
	}
}

// jsonschema evaluates sibling properties in map order and reports a
// propertyNames error at a shared location slice, so the outcome must not
// depend on which sibling ran last.
func TestResultCollectionPropertyNamesIgnoresSiblingEvaluationOrder(t *testing.T) {
	compiled, err := CompileResultContractDocument("claims.json", []byte(propertyNamesRefSchema))
	if err != nil {
		t.Fatal(err)
	}
	compiled.runtimeInputs = []resultRuntimeInputSpec{{Target: "/bound"}}
	for range 50 {
		_, err = validateStructuredResultPayload(compiled, compiled.ref(true), []byte(`{"bound":{"stale":"x"},"labels":{}}`))
		if err == nil || !strings.Contains(err.Error(), "- /bound/stale: property name") || collectionModelSchemaFailure(compiled, nil, err) {
			t.Fatalf("runtime-owned key violation was attributed elsewhere or repairable: %v", err)
		}
	}
}

func TestResultCollectionPropertyNamesAdmissionLocalExternalAndReplay(t *testing.T) {
	compiled, err := CompileResultContractDocument("claims.json", []byte(propertyNamesRuntimeSiblingSchema))
	if err != nil {
		t.Fatal(err)
	}
	c, item, _, _ := resultCollectionTaskFixture(t, "http://127.0.0.1:1/v1", false, func(spec *TodoSpec) {
		spec.ResultContract = new(compiled.ref(true))
	}, func(c *Coordinator) {
		c.session.ResultContracts = map[string]*CompiledResultContract{compiled.ID: compiled}
	})

	t.Run("local_and_external_parity_on_colliding_key", func(t *testing.T) {
		// Local admission injects runtime-owned /bound from const before
		// schema validation; external admission validates the assembled payload.
		_, localMsg, localRepairable := c.structuredPayloadForAdmission(item.ID, []byte(`{"labels":{"status":"x"}}`))
		_, externalErr := validateExternalResultPayload(
			AttemptRequest{resultContractSchema: compiled},
			nil,
			nil,
			compiled.ref(true),
			externalResultPayloadSources{runtimeInputs: map[string]any{"/bound": map[string]any{"status": "ok"}}},
			nil,
			[]byte(`{"bound":{"status":"ok"},"labels":{"status":"x"}}`),
		)
		if !localRepairable || !strings.Contains(localMsg, "- /labels/status: property name \"status\" is not allowed") || strings.Contains(localMsg, "/bound/status") {
			t.Fatalf("local admission repairable=%t msg=%q", localRepairable, localMsg)
		}
		if externalErr == nil || localResultRejectionReason(externalErr) != RepairFailureInvalidSchema || !strings.Contains(externalErr.Error(), "- /labels/status: property name \"status\" is not allowed") || strings.Contains(externalErr.Error(), "/bound/status") {
			t.Fatalf("external admission reason=%s err=%v", localResultRejectionReason(externalErr), externalErr)
		}
	})

	t.Run("runtime_owned_violation_stays_blocked_externally", func(t *testing.T) {
		refCompiled, err := CompileResultContractDocument("claims.json", []byte(propertyNamesRefSchema))
		if err != nil {
			t.Fatal(err)
		}
		refCompiled.runtimeInputs = []resultRuntimeInputSpec{{Target: "/bound"}}
		_, externalErr := validateExternalResultPayload(
			AttemptRequest{resultContractSchema: refCompiled},
			nil,
			nil,
			refCompiled.ref(true),
			externalResultPayloadSources{runtimeInputs: map[string]any{"/bound": map[string]any{"stale": "x"}}},
			nil,
			[]byte(`{"bound":{"stale":"x"},"labels":{"missing_context":"x"}}`),
		)
		if externalErr == nil || localResultRejectionReason(externalErr) == RepairFailureInvalidSchema || !strings.Contains(externalErr.Error(), "- /bound/stale: property name \"stale\" is not allowed") {
			t.Fatalf("runtime-owned propertyNames error was not blocked: reason=%s err=%v", localResultRejectionReason(externalErr), externalErr)
		}
		_, forgedErr := validateExternalResultPayload(
			AttemptRequest{resultContractSchema: refCompiled},
			nil,
			nil,
			refCompiled.ref(true),
			externalResultPayloadSources{runtimeInputs: map[string]any{"/bound": map[string]any{"patch_redaction": "expected"}}},
			nil,
			[]byte(`{"bound":{"patch_redaction":"forged"},"labels":{"patch_redaction":"ok"}}`),
		)
		if forgedErr == nil || localResultRejectionReason(forgedErr) != RepairFailureSource {
			t.Fatalf("forged runtime input was not blocked as source error: reason=%s err=%v", localResultRejectionReason(forgedErr), forgedErr)
		}
	})

	t.Run("mixed_forged_evidence_and_model_property_names_stays_blocked", func(t *testing.T) {
		const evidenceAndLabelsSchema = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["references", "labels"],
  "$defs": {"key": {"enum": ["patch_redaction"]}},
  "properties": {
    "references": {"type": "array", "items": {"type": "object", "required": ["producer", "paths"], "properties": {"producer": {"type": "string"}, "paths": {"type": "array", "items": {"type": "string"}}}}},
    "labels": {"type": "object", "propertyNames": {"$ref": "#/$defs/key"}, "additionalProperties": {"type": "string"}}
  },
  "x-hufu-evidence-references": {"items_pointer": "/references", "task_id_pointer": "/producer", "references_pointer": "/paths"}
}`
		evCompiled, err := CompileResultContractDocument("ev-claims.json", []byte(evidenceAndLabelsSchema))
		if err != nil {
			t.Fatal(err)
		}
		evCoord, evItem, _, _ := resultCollectionTaskFixture(t, "http://127.0.0.1:1/v1", false, func(spec *TodoSpec) {
			spec.ResultContract = new(evCompiled.ref(true))
		}, func(c *Coordinator) {
			c.session.ResultContracts = map[string]*CompiledResultContract{evCompiled.ID: evCompiled}
		})
		// Model supplies both a forged producer reference and an invalid propertyNames key.
		payload := []byte(`{"references":[{"producer":"forged-producer","paths":["a.go"]}],"labels":{"missing_context":"x"}}`)
		_, err, repairable := evCoord.validateStructuredPayloadClaims(t.Context(), evItem.ID, payload, false)
		if err == nil || repairable {
			t.Fatalf("forged evidence reference with propertyNames violation must stay blocked: repairable=%t err=%v", repairable, err)
		}
	})

	t.Run("prepared_claims_survive_coordinator_reopen_replay", func(t *testing.T) {
		validBody := `{"status":"success","summary":"completed original work","structured_payload":{"labels":{"patch_redaction":"ok"}}}`
		rc, rItem, rCtx, before := receivedCollectionClaimsFixture(t, propertyNamesRuntimeSiblingSchema, validBody)
		prepared, err := rc.prepareCollectionClaims(rCtx, before)
		if err != nil {
			t.Fatal(err)
		}
		rc = reopenRecoveryCoordinator(t, rc)
		if err := rc.commitPreparedCollection(WithSessionResume(t.Context()), prepared); err != nil {
			t.Fatal(err)
		}
		replayed := rc.todoItemByID(rItem.ID)
		committed := currentResultCollection(replayed)
		if committed.State != ResultCollectionCommitted || committed.TurnsUsed != before.TurnsUsed || committed.Work != before.Work || *committed.Response != *before.Response || replayed.TypedResult == nil || replayed.TypedResult.StructuredPayload == nil {
			t.Fatalf("replay altered evidence or failed to commit: %+v", committed)
		}
		if got := string(replayed.TypedResult.StructuredPayload.Value); !strings.Contains(got, `"bound":{"status":"ok"}`) || !strings.Contains(got, `"labels":{"patch_redaction":"ok"}`) {
			t.Fatalf("replayed payload lost bound or label fields: %s", got)
		}
	})
}

func TestResultCollectionPropertyNamesRepairAndBudgetExhaustion(t *testing.T) {
	const invalidColliding = `{"status":"success","summary":"review complete","structured_payload":{"labels":{"status":"x"}}}`
	const repairedValid = `{"status":"success","summary":"review complete","structured_payload":{"labels":{"patch_redaction":"ok"}}}`

	for _, tc := range []struct {
		name        string
		second      string
		wantSuccess bool
	}{
		{name: "bounded_repair_succeeds_without_repeating_work", second: repairedValid, wantSuccess: true},
		{name: "budget_exhausted_preserves_candidate_and_blocks", second: invalidColliding, wantSuccess: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/chat/completions" {
					_, _ = fmt.Fprint(w, `{"model":"test","parameters":"num_ctx 131072","model_info":{"general.architecture":"qwen2","qwen2.context_length":131072},"capabilities":["completion","tools"]}`)
					return
				}
				bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
				if err != nil {
					t.Error(err)
					return
				}
				n := calls.Add(1)
				if n > 2 {
					t.Error("unexpected extra collection turn")
					http.Error(w, "extra call", 400)
					return
				}
				resp := invalidColliding
				if n == 2 {
					resp = tc.second
					prompt := string(bodyBytes)
					if !strings.Contains(prompt, `- /labels/status: property name`) || !strings.Contains(prompt, `is not allowed`) || strings.Contains(prompt, "/bound/status") || strings.Contains(prompt, "- /: ") {
						t.Errorf("repair prompt lacked exact propertyNames pointer or misattributed /bound:\n%s", prompt)
					}
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, "data: {\"id\":\"claims\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"test\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":%q},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", resp)
			}))
			t.Cleanup(server.Close)

			compiled, err := CompileResultContractDocument("claims.json", []byte(propertyNamesRuntimeSiblingSchema))
			if err != nil {
				t.Fatal(err)
			}
			c, _, _, _ := resultCollectionProviderFixture(t, server.URL+"/v1", true, func(c *Coordinator) {
				c.session.ResultContracts = map[string]*CompiledResultContract{compiled.ID: compiled}
				c.session.AgentResultContracts = map[string]ResultContractRef{"worker": compiled.ref(true)}
			})
			worker := scriptWorker(textTurn("Review complete."))
			c.workerAgentOverride = worker
			c.providerBoundaryStart = func(context.Context, string) error { return nil }
			c.delegatedTasks = make(map[string]int)
			testTaskCache(c).entries = make(map[string][]cachedTaskEntry)

			_, err = c.ExecuteTasks(t.Context(), []TaskDef{{
				ID:         "review",
				Agent:      "worker",
				Model:      "ollama/test",
				Goal:       "Review findings",
				SideEffect: SideEffectNone,
				Execution:  ExecutionContract{RequiresResult: true, ForbidArtifacts: true},
			}})
			item := c.taskTracker.TodoList().Items()[1]
			if (err == nil) != tc.wantSuccess {
				t.Fatalf("status=%s detail=%s error=%v", item.Status, item.Detail, err)
			}
			checkpoint := currentResultCollection(item)
			if worker.Calls() != 1 || calls.Load() != 2 || checkpoint == nil || checkpoint.TurnsUsed != 2 {
				t.Fatalf("worker=%d calls=%d checkpoint=%+v", worker.Calls(), calls.Load(), checkpoint)
			}
			if tc.wantSuccess {
				if item.Status != TaskDone || checkpoint.State != ResultCollectionCommitted || item.TypedResult == nil || item.TypedResult.StructuredPayload == nil {
					t.Fatalf("repaired result did not commit: status=%s checkpoint=%+v", item.Status, checkpoint)
				}
				got := string(item.TypedResult.StructuredPayload.Value)
				if !strings.Contains(got, `"bound":{"status":"ok"}`) || !strings.Contains(got, `"labels":{"patch_redaction":"ok"}`) {
					t.Fatalf("repaired payload lost runtime-owned or model field: %s", got)
				}
			} else {
				if item.TypedResult != nil || checkpoint.State != ResultCollectionBlocked || checkpoint.FailureReason != RepairFailureInvalidSchema || checkpoint.Response == nil {
					t.Fatalf("exhausted repair should preserve candidate and block as invalid_schema: item=%+v checkpoint=%+v", item.TypedResult, checkpoint)
				}
				rawResp, readErr := c.readCollectionBlob(t.Context(), checkpoint, "response", checkpoint.Response)
				if readErr != nil || string(rawResp) != invalidColliding {
					t.Fatalf("exhausted repair failed to preserve original candidate response: err=%v body=%q", readErr, rawResp)
				}
			}
			reopened := reopenRecoveryCoordinator(t, c)
			events, readErr := reopened.EventJournal().ReadEvents(t.Context())
			if readErr != nil {
				t.Fatal(readErr)
			}
			replayed := ReduceToTodoList(events)[1]
			if replayed.Status != item.Status || currentResultCollection(replayed).TurnsUsed != checkpoint.TurnsUsed {
				t.Fatalf("replay changed completion or budget: replayed=%+v", replayed)
			}
			if tc.wantSuccess && (replayed.TypedResult == nil || string(replayed.TypedResult.StructuredPayload.Value) != string(item.TypedResult.StructuredPayload.Value)) {
				t.Fatal("replay changed structured payload")
			}
		})
	}
}

func TestResultCollectionPropertyNamesLargeRepeatedRowsBoundedAndFailClosed(t *testing.T) {
	const rowCount = 1000
	rows := make([]map[string]any, rowCount)
	for i := range rows {
		rows[i] = map[string]any{"missing_context": "x"}
	}

	t.Run("1000_model_rows_bounded_and_repairable", func(t *testing.T) {
		const schema = `{
  "type": "object",
  "required": ["bound", "rows"],
  "properties": {
    "bound": {"type": "object"},
    "rows": {"type": "array", "items": {"type": "object", "propertyNames": {"enum": ["patch_redaction"]}}}
  }
}`
		compiled, err := CompileResultContractDocument("claims.json", []byte(schema))
		if err != nil {
			t.Fatal(err)
		}
		compiled.runtimeInputs = []resultRuntimeInputSpec{{Target: "/bound"}}
		raw, err := json.Marshal(map[string]any{
			"bound": map[string]any{"status": "ok"},
			"rows":  rows,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = validateStructuredResultPayload(compiled, compiled.ref(true), raw)
		if err == nil {
			t.Fatal("expected propertyNames violation")
		}
		msg := err.Error()
		if !strings.Contains(msg, `- /rows/0/missing_context: property name "missing_context" is not allowed`) ||
			!strings.Contains(msg, "- ... and ") ||
			strings.Contains(msg, "- /: ") ||
			strings.Contains(msg, "/bound") {
			t.Fatalf("unexpected bounded diagnostic:\n%s", msg)
		}
		if !collectionModelSchemaFailure(compiled, nil, err) {
			t.Fatalf("model-only repeated rows should stay repairable:\n%s", msg)
		}
	})

	t.Run("1000_rows_plus_runtime_owned_holder_beyond_cap_stays_blocked", func(t *testing.T) {
		const schema = `{
  "type": "object",
  "required": ["a_rows", "bound"],
  "properties": {
    "a_rows": {"type": "array", "items": {"type": "object", "propertyNames": {"enum": ["patch_redaction"]}}},
    "bound": {"type": "object", "propertyNames": {"enum": ["patch_redaction"]}}
  }
}`
		compiled, err := CompileResultContractDocument("claims.json", []byte(schema))
		if err != nil {
			t.Fatal(err)
		}
		compiled.runtimeInputs = []resultRuntimeInputSpec{{Target: "/bound"}}
		raw, err := json.Marshal(map[string]any{
			"a_rows": rows,
			"bound":  map[string]any{"missing_context": "x"},
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = validateStructuredResultPayload(compiled, compiled.ref(true), raw)
		if err == nil {
			t.Fatal("expected propertyNames violation")
		}
		msg := err.Error()
		if !strings.Contains(msg, `- /a_rows/0/missing_context: property name "missing_context" is not allowed`) || strings.Contains(msg, "- /: ") {
			t.Fatalf("unexpected diagnostic:\n%s", msg)
		}
		if collectionModelSchemaFailure(compiled, nil, err) {
			t.Fatalf("runtime-owned holder beyond cap must stay fail-closed:\n%s", msg)
		}
	})

	t.Run("1000_distinct_invalid_keys_bounded_and_repairable", func(t *testing.T) {
		const schema = `{
  "type": "object",
  "required": ["bound", "rows"],
  "properties": {
    "bound": {"type": "object"},
    "rows": {"type": "array", "items": {"type": "object", "propertyNames": {"enum": ["patch_redaction"]}}}
  }
}`
		compiled, err := CompileResultContractDocument("claims.json", []byte(schema))
		if err != nil {
			t.Fatal(err)
		}
		compiled.runtimeInputs = []resultRuntimeInputSpec{{Target: "/bound"}}
		distinctRows := make([]map[string]any, rowCount)
		for i := range distinctRows {
			distinctRows[i] = map[string]any{fmt.Sprintf("bad_%04d", i): "x"}
		}
		raw, err := json.Marshal(map[string]any{
			"bound": map[string]any{"status": "ok"},
			"rows":  distinctRows,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = validateStructuredResultPayload(compiled, compiled.ref(true), raw)
		if err == nil {
			t.Fatal("expected propertyNames violations")
		}
		msg := err.Error()
		if !strings.Contains(msg, `- /rows/0/bad_0000: property name "bad_0000" is not allowed`) ||
			!strings.Contains(msg, "- ... and ") ||
			strings.Contains(msg, "- /: ") ||
			strings.Contains(msg, "/bound") {
			t.Fatalf("unexpected diagnostic for distinct keys:\n%s", msg)
		}
		if !collectionModelSchemaFailure(compiled, nil, err) {
			t.Fatalf("model-only distinct-key rows should stay repairable:\n%s", msg)
		}
	})
}
