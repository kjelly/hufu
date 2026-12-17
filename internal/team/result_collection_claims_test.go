package team

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kjelly/hufu/internal/agent"
)

const collectedFindingSchema = `{"type":"object","additionalProperties":false,"required":["findings"],"properties":{"findings":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["summary"],"properties":{"summary":{"type":"string"}}}}}}`

const collectedConditionalFindingSchema = `{"type":"object","additionalProperties":false,"required":["findings"],"properties":{"findings":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["summary","status"],"properties":{"summary":{"type":"string"},"status":{"type":"string","enum":["unknown","violated"]},"finding_index":{"type":"integer","minimum":0}},"allOf":[{"if":{"properties":{"status":{"const":"unknown"}}},"then":{"not":{"required":["finding_index"]}}}]}}}}`

func TestResultCollectionPreparesStandaloneJSONFrames(t *testing.T) {
	const valid = "{\"status\":\"success\",\"summary\":\"original ``` text preserved\",\"structured_payload\":{\"findings\":[]}}"
	for _, tc := range []struct {
		name, body string
		accepted   bool
	}{
		{"plain", valid, true},
		{"json block", "```json\n" + valid + "\n```", true},
		{"unlabelled block", "```\n" + valid + "\n```", true},
		{"crlf block", "```json\r\n" + valid + "\r\n```", true},
		{"outer whitespace", " \t\n```json\n" + valid + "\n```\n ", true},
		{"leading prose", "result:\n```json\n" + valid + "\n```", false},
		{"trailing prose", "```json\n" + valid + "\n```\nextra", false},
		{"multiple blocks", "```json\n" + valid + "\n```\n```json\n" + valid + "\n```", false},
		{"multiple objects", "```json\n" + valid + "\n" + valid + "\n```", false},
		{"duplicate key", "```json\n" + strings.Replace(valid, `"status":`, `"status":"success","status":`, 1) + "\n```", false},
		{"duplicate nested key", "```json\n" + strings.Replace(valid, `"findings":[]`, `"findings":[],"findings":[]`, 1) + "\n```", false},
		{"wrong label", "```python\n" + valid + "\n```", false},
		{"empty block", "```json\n```", false},
		{"malformed JSON", "```json\n{\n```", false},
		{"array", "```json\n[]\n```", false},
		{"null", "```json\nnull\n```", false},
		{"invalid claims", "```json\n" + strings.Replace(valid, `"status":"success"`, `"status":42`, 1) + "\n```", false},
		{"unknown field", "```json\n" + strings.Replace(valid, `"status":`, `"unpublished":true,"status":`, 1) + "\n```", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, item, ctx, before := receivedCollectionClaimsFixture(t, collectedFindingSchema, tc.body)
			prepared, err := c.prepareCollectionClaims(ctx, before)
			if !tc.accepted {
				if err == nil || localResultRejectionReason(err) != RepairFailureInvalidSchema || currentResultCollection(c.todoItemByID(item.ID)).Prepared != nil {
					t.Fatalf("ambiguous or invalid claims were prepared: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			claims, err := c.readCollectionBlob(ctx, prepared, "claims", prepared.Prepared)
			if err != nil || string(claims) != valid {
				t.Fatal("transport normalization changed the JSON object")
			}
			response, err := c.readCollectionBlob(ctx, prepared, "response", prepared.Response)
			if err != nil || !bytes.Equal(response, []byte(tc.body)) || prepared.Work != before.Work || *prepared.Response != *before.Response {
				t.Fatal("normalization changed original response or work evidence")
			}
			// Prepared claims survive a new coordinator and remain locally
			// committable without any worker or additional collection turn.
			c = reopenRecoveryCoordinator(t, c)
			if err := c.commitPreparedCollection(WithSessionResume(t.Context()), prepared); err != nil {
				t.Fatal(err)
			}
			result := c.todoItemByID(item.ID)
			committed := currentResultCollection(result)
			if committed.State != ResultCollectionCommitted || committed.TurnsUsed != before.TurnsUsed || committed.Work != before.Work || *committed.Response != *before.Response || result.TypedResult == nil {
				t.Fatal("replay changed evidence or consumed another collection turn")
			}
		})
	}
}

func TestResultCollectionJSONFramePreservesRawByteLimit(t *testing.T) {
	raw := []byte("```json\n" + strings.Repeat(" ", resultCollectionResponseMaxBytes) + `{"status":"success","summary":"original"}` + "\n```")
	if normalized, wrapped := collectionResponseJSON(raw); wrapped || !bytes.Equal(normalized, raw) {
		t.Fatal("normalization bypassed the original response size limit")
	}
	c := newTestCoordinator(t)
	if _, err := c.decodeCollectionClaims("1", raw); err == nil || localResultRejectionReason(err) != RepairFailureInvalidSchema {
		t.Fatal("oversized wrapped claims were accepted")
	}
}

func preparedCollectionClaimsFixture(t *testing.T, schema, body string) (*Coordinator, *TodoItem, context.Context, *ResultCollectionCheckpoint) {
	t.Helper()
	c, item, ctx, cp := receivedCollectionClaimsFixture(t, schema, body)
	cp, err := c.prepareCollectionClaims(ctx, cp)
	if err != nil {
		t.Fatalf("portable schema should accept this representation: %v", err)
	}
	return c, item, ctx, cp
}

func receivedCollectionClaimsFixture(t *testing.T, schema, body string) (*Coordinator, *TodoItem, context.Context, *ResultCollectionCheckpoint) {
	t.Helper()
	compiled, err := CompileResultContractDocument("claims.json", []byte(schema))
	if err != nil {
		t.Fatal(err)
	}
	c, item, ctx, receipt := resultCollectionTaskFixture(t, "http://127.0.0.1:1/v1", false, func(spec *TodoSpec) {
		spec.ResultContract = new(compiled.ref(true))
	}, func(c *Coordinator) {
		c.session.ResultContracts = map[string]*CompiledResultContract{compiled.ID: compiled}
	})
	cp, err := c.beginResultCollection(ctx, item.ID, receipt, "completed original work")
	if err != nil {
		t.Fatal(err)
	}
	cp, err = c.reserveResultCollection(ctx, cp, "original-collector", []byte(`{"tools":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	cp, err = c.recordCollectionResponse(ctx, cp, []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return c, item, ctx, cp
}

func TestResultCollectionClassifiesCanonicalSchemaFailures(t *testing.T) {
	for _, tc := range []struct{ name, schema, payload string }{
		{"conditional not", collectedConditionalFindingSchema, `{"findings":[{"summary":"observed","status":"unknown","finding_index":0}]}`},
		{"allOf", `{"type":"object","properties":{"value":{"type":"string","allOf":[{"minLength":2},{"pattern":"^a"}]}}}`, `{"value":"b"}`},
		{"anyOf", `{"type":"object","properties":{"value":{"type":"string","anyOf":[{"pattern":"^a"},{"pattern":"^b"}]}}}`, `{"value":"c"}`},
		{"oneOf", `{"type":"object","properties":{"value":{"type":"string","oneOf":[{"pattern":"^a"},{"pattern":"a$"}]}}}`, `{"value":"a"}`},
		{"conditional else", `{"type":"object","properties":{"kind":{"type":"string"},"value":{"type":"string"}},"if":{"properties":{"kind":{"const":"large"}}},"then":{"properties":{"value":{"minLength":5}}},"else":{"properties":{"value":{"maxLength":2}}}}`, `{"kind":"small","value":"long"}`},
		{"length", `{"type":"object","properties":{"value":{"type":"string","maxLength":2}}}`, `{"value":"long"}`},
		{"pattern", `{"type":"object","properties":{"value":{"type":"string","pattern":"^ok$"}}}`, `{"value":"wrong"}`},
		{"property name enum", propertyNamesRefSchema, `{"labels":{"missing_context":"x"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"status":"success","summary":"completed original work","structured_payload":` + tc.payload + `}`
			c, item, ctx, cp := preparedCollectionClaimsFixture(t, tc.schema, body)
			err := c.commitPreparedCollection(ctx, cp)
			if err == nil || localResultRejectionReason(err) != RepairFailureInvalidSchema {
				t.Fatalf("canonical schema failure classified as %s: %v", localResultRejectionReason(err), err)
			}
			if c.todoItemByID(item.ID).TypedResult != nil || currentResultCollection(c.todoItemByID(item.ID)).TurnsUsed != 1 {
				t.Fatal("rejection published a result or changed the collector budget")
			}
		})
	}
}

// propertyNamesRefSchema limits a model-owned map's keys through $ref, as the
// hufu-pr report does, beside a runtime-owned /bound map with the same shape.
const propertyNamesRefSchema = `{"type":"object","$defs":{"key":{"enum":["patch_redaction"]}},"properties":{"bound":{"type":"object","propertyNames":{"$ref":"#/$defs/key"}},"labels":{"type":"object","propertyNames":{"$ref":"#/$defs/key"},"additionalProperties":{"type":"string"}}}}`

func TestPropertyNamesViolationNamesTheKeyAndStaysRepairable(t *testing.T) {
	for _, tc := range []struct {
		name, payload, pointer, key string
		want                        bool
	}{
		{"model key", `{"bound":{},"labels":{"missing_context":"x"}}`, "/labels/missing_context", "missing_context", true},
		{"escaped slash", `{"bound":{},"labels":{"a/b":"x"}}`, "/labels/a~1b", "a/b", true},
		{"escaped tilde", `{"bound":{},"labels":{"a~b":"x"}}`, "/labels/a~0b", "a~b", true},
		{"runtime-owned key", `{"bound":{"missing_context":"x"},"labels":{}}`, "/bound/missing_context", "missing_context", false},
		{"mixed model and runtime keys", `{"bound":{"stale":"x"},"labels":{"missing_context":"x"}}`, "/bound/stale", "stale", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			compiled, err := CompileResultContractDocument("claims.json", []byte(propertyNamesRefSchema))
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
			if got := collectionModelSchemaFailure(compiled, nil, err); got != tc.want {
				t.Fatalf("repairable=%t want=%t", got, tc.want)
			}
		})
	}
}

// jsonschema evaluates sibling properties in map order and reports a
// propertyNames error at a shared location slice, so the outcome must not
// depend on which sibling ran last.
func TestPropertyNamesViolationIgnoresSiblingEvaluationOrder(t *testing.T) {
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

func TestCollectionModelSchemaFailureProtectsRuntimeOwnedValues(t *testing.T) {
	for _, tc := range []struct {
		name, schema, payload string
		want                  bool
	}{
		{"model constraint", `{"type":"object","properties":{"bound":{"type":"string"},"model":{"type":"string","minLength":1}}}`, `{"bound":"trusted","model":""}`, true},
		{"runtime constraint", `{"type":"object","properties":{"bound":{"type":"string","minLength":10},"model":{"type":"string"}}}`, `{"bound":"trusted","model":"ok"}`, false},
		{"required model sibling", `{"type":"object","required":["bound","model/answer"]}`, `{"bound":"trusted"}`, true},
		{"required runtime field", `{"type":"object","required":["bound","model"]}`, `{}`, false},
		{"ancestor constraint", `{"type":"object","properties":{"bound":{"type":"string"}},"not":{"required":["bound"]}}`, `{"bound":"trusted"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			compiled, err := CompileResultContractDocument("claims.json", []byte(tc.schema))
			if err != nil {
				t.Fatal(err)
			}
			compiled.runtimeInputs = []resultRuntimeInputSpec{{Target: "/bound"}}
			_, err = validateStructuredResultPayload(compiled, compiled.ref(true), []byte(tc.payload))
			if err == nil || collectionModelSchemaFailure(compiled, nil, err) != tc.want {
				t.Fatalf("repairability=%t want=%t error=%v", collectionModelSchemaFailure(compiled, nil, err), tc.want, err)
			}
			if collectionModelSchemaFailure(compiled, nil, errors.New(err.Error())) {
				t.Fatal("untyped error text earned schema repair authority")
			}
		})
	}
}

func TestResultCollectionRepairsClaimsWithoutRepeatingWork(t *testing.T) {
	if testing.Short() {
		t.Skip("integration: mise run test-integration")
	}
	valid := `{"status":"success","summary":"review complete","findings":[{"summary":"observed finding"}],"structured_payload":{"findings":[{"summary":"observed finding"}]}}`
	conditionalValid := strings.Replace(valid, `"structured_payload":{"findings":[{"summary":"observed finding"}]}`, `"structured_payload":{"findings":[{"summary":"observed finding","status":"unknown"}]}`, 1)
	conditionalInvalid := strings.Replace(conditionalValid, `"status":"unknown"`, `"status":"unknown","finding_index":0`, 1)
	const severitySchema = `{"type":"object","required":["findings"],"properties":{"findings":{"type":"array","items":{"type":"object","required":["summary","severity","review_required"],"properties":{"summary":{"type":"string"},"severity":{"type":"string","enum":["warning","info"]},"review_required":{"type":"boolean"}},"allOf":[{"if":{"properties":{"severity":{"const":"warning"}}},"then":{"properties":{"review_required":{"const":true}}}}]}}}}`
	const requiredSiblingSchema = `{"type":"object","required":["findings","scope"],"properties":{"scope":{"const":"sealed"},"findings":{"type":"array","items":{"type":"object","properties":{"summary":{"type":"string"}}}}},"x-hufu-runtime-inputs":[{"target":"/scope","source_kind":"const"}]}`
	// A forecast-shaped contract: the runtime owns /scope, the model owns the
	// distribution and its selected category.
	const distributionSchema = `{"type":"object","additionalProperties":false,"required":["findings","scope","category","probabilities"],"properties":{"scope":{"const":"sealed"},"findings":{"type":"array","items":{"type":"object","properties":{"summary":{"type":"string"}}}},"category":{"enum":["up","down"]},"probabilities":{"type":"object","additionalProperties":false,"required":["up","down"],"properties":{"up":{"type":"integer","minimum":0,"maximum":100},"down":{"type":"integer","minimum":0,"maximum":100}}}},"x-hufu-runtime-inputs":[{"target":"/scope","source_kind":"const"}],"x-hufu-distributions":[{"values_pointer":"/probabilities","total":100,"selection_pointer":"/category"}]}`
	distributionValid := strings.Replace(valid, `"structured_payload":{"findings":[{"summary":"observed finding"}]}`, `"structured_payload":{"findings":[{"summary":"observed finding"}],"category":"up","probabilities":{"up":60,"down":40}}`, 1)
	distributionInvalid := strings.Replace(distributionValid, `"category":"up","probabilities":{"up":60,"down":40}`, `"category":"down","probabilities":{"up":50,"down":30}`, 1)
	missingFindings := strings.Replace(valid, `"structured_payload":{"findings":[{"summary":"observed finding"}]}`, `"structured_payload":{}`, 1)
	severityValid := strings.Replace(valid, `"structured_payload":{"findings":[{"summary":"observed finding"}]}`, `"structured_payload":{"findings":[{"summary":"observed finding","severity":"warning","review_required":true}]}`, 1)
	severityInvalid := strings.Replace(severityValid, `"summary":"observed finding","severity":"warning","review_required":true`, `"severity":"warning","review_required":false`, 1)
	mismatch := strings.Replace(valid, `"findings":[{"summary":"observed finding"}]`, `"findings":[{"summary":"different wording"}]`, 1)
	richSchema := strings.Replace(collectedFindingSchema, `"summary":{"type":"string"}`, `"summary":{"type":"string"},"location":{"type":"string"},"evidence":{"type":"array","items":{"type":"string"}}`, 1)
	richValid := `{"status":"success","summary":"review complete","findings":[{"summary":"one"},{"summary":"two"},{"summary":"three"}],"structured_payload":{"findings":[{"summary":"one","location":"a.go:1","evidence":["source-a"]},{"summary":"two","location":"b.go:2","evidence":["source-b"]},{"summary":"three","location":"c.go:3","evidence":["source-c"]}]}}`
	var invalid map[string]any
	if err := json.Unmarshal([]byte(richValid), &invalid); err != nil {
		t.Fatal(err)
	}
	invalid["gaps"] = []any{}
	for _, finding := range invalid["findings"].([]any) {
		finding.(map[string]any)["location"] = "wrong layer"
	}
	richInvalid, err := json.Marshal(invalid)
	if err != nil {
		t.Fatal(err)
	}
	forgedReceipt := strings.Replace(conditionalInvalid, `"status":"success"`, `"receipt_ids":["forged-receipt"],"status":"success"`, 1)
	forbiddenArtifact := strings.Replace(valid, `"status":`, `"artifacts":[{"path":"missing-report.md"}],"status":`, 1)
	for _, tc := range []struct {
		name            string
		first           string
		second          string
		schema          string
		contractFailure bool
		sourceFailure   bool
		failureReason   RepairFailureReason
		normalize       bool
		normalizerCalls int32
	}{
		{name: "multiple_wrong_layers", first: string(richInvalid), second: richValid, schema: richSchema},
		{name: "empty_response", second: valid},
		{name: "syntax_trailing_fields", first: strings.Replace(valid, `,"findings":`, `},"findings":`, 1), second: valid},
		{name: "syntax_repeated_rejection", first: strings.Replace(valid, `,"findings":`, `},"findings":`, 1), second: strings.Replace(valid, `,"findings":`, `},"findings":`, 1), failureReason: RepairFailureInvalidSchema},
		{name: "ordinary_invariant_field", first: strings.Replace(valid, `"status"`, `"invariant_assessments":[],"status"`, 1), second: valid},
		{name: "unknown_field", first: strings.Replace(valid, `"status"`, `"assumptions":[],"status"`, 1), second: valid},
		{name: "forbidden_artifact_is_repairable", first: forbiddenArtifact, second: valid},
		{name: "forbidden_artifact_cannot_mask_forged_receipt", first: strings.Replace(forbiddenArtifact, `"status":`, `"receipt_ids":["forged-receipt"],"status":`, 1), sourceFailure: true, failureReason: RepairFailureSource},
		{name: "projection_mismatch", first: mismatch, second: valid},
		{name: "projection_budget_exhausted", first: mismatch, second: mismatch},
		{name: "acceptance_failure", first: valid, contractFailure: true},
		{name: "canonical_conditional", first: conditionalInvalid, second: conditionalValid, schema: collectedConditionalFindingSchema},
		{name: "conditional_and_missing_field", first: strings.Replace(conditionalInvalid, `"summary":"observed finding","status"`, `"status"`, 1), second: conditionalValid, schema: collectedConditionalFindingSchema},
		{name: "conditional_const_and_missing_field", first: severityInvalid, second: severityValid, schema: severitySchema},
		{name: "canonical_conditional_budget", first: conditionalInvalid, second: conditionalInvalid, schema: collectedConditionalFindingSchema, failureReason: RepairFailureInvalidSchema},
		{name: "forged_receipt_with_conditional", first: forgedReceipt, schema: collectedConditionalFindingSchema, sourceFailure: true, failureReason: RepairFailureSource},
		{name: "normalized_schema_repair", first: conditionalInvalid, second: conditionalValid, schema: collectedConditionalFindingSchema, normalize: true, normalizerCalls: 2},
		{name: "normalized_missing_required_model_sibling", first: missingFindings, second: valid, schema: requiredSiblingSchema, normalize: true, normalizerCalls: 2},
		{name: "normalized_schema_repair_exhausted", first: conditionalInvalid, second: conditionalInvalid, schema: collectedConditionalFindingSchema, normalize: true, normalizerCalls: 1, failureReason: RepairFailureInvalidSchema},
		{name: "normalized_forged_receipt_fails_before_action", first: forgedReceipt, schema: collectedConditionalFindingSchema, normalize: true, sourceFailure: true, failureReason: RepairFailureSource},
		{name: "distribution_total_and_selection", first: distributionInvalid, second: distributionValid, schema: distributionSchema},
		{name: "distribution_budget", first: distributionInvalid, second: distributionInvalid, schema: distributionSchema, failureReason: RepairFailureInvalidSchema},
		{name: "normalizer_failure_stops_collection", first: valid, schema: collectedFindingSchema, normalize: true, normalizerCalls: 1, failureReason: RepairFailureAction},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls, normalizations atomic.Int32
			failFast := tc.contractFailure || tc.sourceFailure || tc.failureReason == RepairFailureAction
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/chat/completions" {
					_, _ = fmt.Fprint(w, `{"model":"test","parameters":"num_ctx 131072","model_info":{"general.architecture":"qwen2","qwen2.context_length":131072},"capabilities":["completion","tools"]}`)
					return
				}
				var request map[string]any
				if err := json.UnmarshalRead(r.Body, &request); err != nil {
					t.Error(err)
					return
				}
				if strings.HasPrefix(tc.name, "syntax_") {
					if tools, _ := request["tools"].([]any); len(tools) != 0 {
						t.Error("syntax repair exposed tools on the text channel")
					}
				} else {
					assertCollectorResponseChannel(t, request)
				}
				n := calls.Add(1)
				if n > 2 || (failFast && n > 1) {
					t.Error("unexpected repair turn")
					http.Error(w, "extra call", 400)
					return
				}
				body := tc.first
				if n == 2 {
					body = tc.second
					if tc.schema == richSchema || strings.HasPrefix(tc.name, "conditional_") || strings.HasPrefix(tc.name, "syntax_") {
						var feedback *collectionFormatFeedback
						for _, message := range request["messages"].([]any) {
							content, _ := message.(map[string]any)["content"].(string)
							_, suffix, ok := strings.Cut(content, `{"claims_schema":`)
							if !ok {
								continue
							}
							raw, readErr := jsontext.NewDecoder(strings.NewReader(`{"claims_schema":` + suffix)).ReadValue()
							if readErr != nil {
								t.Error(readErr)
								continue
							}
							var data struct {
								Feedback *collectionFormatFeedback `json:"format_feedback"`
								Previous string                    `json:"previous_response"`
							}
							if decodeErr := json.Unmarshal(raw, &data); decodeErr != nil {
								t.Error(decodeErr)
							}
							feedback = data.Feedback
							if strings.HasPrefix(tc.name, "syntax_") && data.Previous != tc.first {
								t.Error("syntax repair changed the complete rejected response")
							}
						}
						wantIssues := 4
						if strings.HasPrefix(tc.name, "conditional_") {
							wantIssues = 2
						}
						if strings.HasPrefix(tc.name, "syntax_") {
							wantIssues = 1
							if feedback == nil || feedback.Syntax == nil || feedback.Syntax.FirstValueEnd == 0 || !strings.Contains(fmt.Sprint(request["messages"]), "premature closing braces") {
								t.Error("syntax repair lost the broken top-level boundary")
							}
						}
						if feedback == nil || len(feedback.Issues) != wantIssues || feedback.Truncated {
							t.Errorf("incomplete repair feedback: %+v", feedback)
						}
					}
					if prompt := fmt.Sprint(request["messages"]); !strings.Contains(prompt, "format_diagnostic") || (tc.first != "" && !strings.Contains(prompt, "previous_response")) {
						t.Error("repair lost rejected claims or diagnostic")
					}
					if prompt := fmt.Sprint(request["messages"]); tc.schema == distributionSchema && (!strings.Contains(prompt, "values sum to 80, want exactly 100") || !strings.Contains(prompt, "/category: selects")) {
						t.Error("distribution repair lost the field errors")
					}
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, "data: {\"id\":\"claims\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"test\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":%q},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", body)
			}))
			t.Cleanup(server.Close)
			schema := collectedFindingSchema
			if tc.schema != "" {
				schema = tc.schema
			}
			compiled, err := CompileResultContractDocument("findings.json", []byte(schema))
			if err != nil {
				t.Fatal(err)
			}
			c, _, _, _ := resultCollectionProviderFixture(t, server.URL+"/v1", true, func(c *Coordinator) {
				c.session.ResultContracts = map[string]*CompiledResultContract{compiled.ID: compiled}
				ref := compiled.ref(true)
				if tc.normalize {
					ref.Normalizer, ref.NormalizerSHA256 = registerTestNormalizer(t, c, &mockNormalizerProvider{fn: func(_ context.Context, draft []byte) ([]byte, error) {
						normalizations.Add(1)
						if tc.failureReason == RepairFailureAction {
							return nil, errors.New("normalization fault")
						}
						return draft, nil
					}})
				}
				c.session.AgentResultContracts = map[string]ResultContractRef{"worker": ref}
				if strings.HasPrefix(tc.name, "syntax_") {
					c.session.Config.CollectorResponseChannel = agent.CollectorResponseTextJSON
				}
			})
			worker := scriptWorker(textTurn("Review complete: observed finding."))
			c.workerAgentOverride = worker
			c.providerBoundaryStart = func(context.Context, string) error { return nil }
			c.delegatedTasks = make(map[string]int)
			testTaskCache(c).entries = make(map[string][]cachedTaskEntry)
			assertions := []TaskResultAssertion{{Pointer: "/findings", Op: "equals_projection", Value: map[string]any{"pointer": "/structured_payload/value/findings", "fields": []string{"summary"}}}}
			if tc.contractFailure {
				assertions = append(assertions, TaskResultAssertion{Pointer: "/summary", Op: "equals", Value: "required acceptance"})
			}
			_, err = c.ExecuteTasks(t.Context(), []TaskDef{{ID: "review", Agent: "worker", Model: "ollama/test", Goal: "Review findings", SideEffect: SideEffectNone,
				Execution: ExecutionContract{RequiresResult: true, ForbidArtifacts: true}, VerifySpec: &VerificationSpec{Type: VerifyTaskResultAssert, TaskResultAssertions: assertions}}})
			item := c.taskTracker.TodoList().Items()[1]
			wantSuccess := tc.second == valid || tc.second == richValid || tc.second == conditionalValid || tc.second == severityValid || tc.second == distributionValid
			if (err == nil) != wantSuccess {
				t.Fatalf("status=%s detail=%s error=%v", item.Status, item.Detail, err)
			}
			wantCalls := int32(2)
			if failFast {
				wantCalls = 1
			}
			checkpoint := currentResultCollection(item)
			if worker.Calls() != 1 || calls.Load() != wantCalls || checkpoint == nil || checkpoint.TurnsUsed != int(wantCalls) {
				t.Fatalf("work=%d collection=%d checkpoint=%+v", worker.Calls(), calls.Load(), checkpoint)
			}
			if normalizations.Load() != tc.normalizerCalls {
				t.Fatalf("normalizations=%d, want %d", normalizations.Load(), tc.normalizerCalls)
			}
			if wantSuccess && (item.Status != TaskDone || checkpoint.State != ResultCollectionCommitted) {
				t.Fatal("repaired claims did not complete")
			}
			if tc.schema == severitySchema && (!strings.Contains(string(item.TypedResult.StructuredPayload.Value), `"severity":"warning"`) || !strings.Contains(string(item.TypedResult.StructuredPayload.Value), `"review_required":true`)) {
				t.Fatal("repair changed severity or lost the required review flag")
			}
			if (tc.schema == requiredSiblingSchema || (tc.schema == distributionSchema && wantSuccess)) && !strings.Contains(string(item.TypedResult.StructuredPayload.Value), `"scope":"sealed"`) {
				t.Fatal("repair lost the runtime-owned value")
			}
			if !wantSuccess && (item.TypedResult != nil || checkpoint.State != ResultCollectionBlocked) {
				t.Fatal("rejected claims published success")
			}
			if tc.failureReason != "" && checkpoint.FailureReason != tc.failureReason {
				t.Fatalf("failure reason=%s want=%s", checkpoint.FailureReason, tc.failureReason)
			}
			if tc.schema == richSchema {
				if item.TypedResult == nil || !strings.Contains(string(item.TypedResult.StructuredPayload.Value), `"source-c"`) || len(item.TypedResult.Findings) != 3 {
					t.Fatal("repair lost legal nested evidence or findings")
				}
			}
			events, readErr := c.EventJournal().ReadEvents(t.Context())
			if readErr != nil {
				t.Fatal(readErr)
			}
			replayed := ReduceToTodoList(events)[1]
			if replayed.Status != item.Status || currentResultCollection(replayed).TurnsUsed != checkpoint.TurnsUsed {
				t.Fatal("replay changed completion or budget")
			}
			if wantSuccess && (replayed.TypedResult == nil || string(replayed.TypedResult.StructuredPayload.Value) != string(item.TypedResult.StructuredPayload.Value)) {
				t.Fatal("replay changed nested findings or evidence")
			}
			if tc.normalize && wantSuccess {
				assertCollectionRejectsForeignNormalization(t, events, item.ID)
			}
			if tc.name == "normalized_schema_repair_exhausted" {
				ctx := WithResultOnlyRepair(t.Context(), item.ID)
				assessment, err := c.AssessResultCollectionRecovery(ctx, item.ID)
				if err != nil || assessment.Disposition != RecoveryBlocked || !slices.ContainsFunc(assessment.Checks, func(check ResultCollectionRecoveryCheck) bool {
					return check.Code == collectionSchemaBudgetCheck && !check.Passed
				}) {
					t.Fatalf("exhausted schema recovery = %+v, %v", assessment, err)
				}
				if err := c.authorizeOperatorResultRepair(ctx); err == nil || calls.Load() != wantCalls || worker.Calls() != 1 {
					t.Fatalf("operator recovery regranted a correction: %v", err)
				}
			}
		})
	}
}

func assertCollectionRejectsForeignNormalization(t *testing.T, events []RunEvent, id string) {
	t.Helper()
	for _, event := range events {
		if event.TaskID != id || event.Type != string(EventTaskResultCollectionCheckpointed) {
			continue
		}
		var payload resultCollectionEvent
		if err := json.Unmarshal(event.Payload, &payload, collectionDurationFormat); err != nil {
			t.Fatal(err)
		}
		if payload.Result == nil {
			continue
		}
		normalization := payload.Result.StructuredPayload.Normalization
		if normalization == nil {
			t.Fatal("accepted collection lacks normalization")
		}
		normalization.OccurrenceSHA256 = sha256HexBytes([]byte("another collection occurrence"))
		var err error
		event.Payload, err = json.Marshal(payload, collectionDurationFormat)
		if err != nil {
			t.Fatal(err)
		}
		if err := validateResultCollectionEvent(event); err == nil {
			t.Fatal("replay accepted the immutable payload under a foreign collection occurrence")
		}
		return
	}
	t.Fatal("accepted collection event missing")
}

func TestResultCollectionSchemaProjectsOrdinaryInvariantClaims(t *testing.T) {
	c, item, _, _ := resultCollectionFixture(t)
	if _, exists := collectionSubmissionInfo(c, item.ID).Parameters["invariant_assessments"]; exists {
		t.Fatal("ordinary task advertises forbidden claims")
	}
	// Preserve the tool transport's legacy schema for existing sessions.
	if _, exists := localResultSubmissionInfo(c, item.ID).Parameters["invariant_assessments"]; !exists {
		t.Fatal("legacy schema changed")
	}
	items := c.taskTracker.TodoList().Items()
	items[0].InvariantVerification = InvariantVerificationMode("report")
	c.taskTracker.TodoList().Restore(items)
	info := collectionSubmissionInfo(c, item.ID)
	if _, exists := info.Parameters["invariant_assessments"]; !exists {
		t.Fatal("invariant task lost required claims")
	}
}

func TestResultCollectionResumesProjectionRepairWithOriginalBudget(t *testing.T) {
	for _, state := range []ResultCollectionState{ResultCollectionPrepared, ResultCollectionReceived} {
		t.Run(string(state), func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/chat/completions" {
					_, _ = fmt.Fprint(w, `{"model":"test","parameters":"num_ctx 131072","model_info":{"general.architecture":"qwen2","qwen2.context_length":131072},"capabilities":["completion","tools"]}`)
					return
				}
				calls.Add(1)
				body := `{"status":"success","summary":"review complete","findings":[{"summary":"observed"}],"structured_payload":{"findings":[{"summary":"observed"}]}}`
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, "data: {\"id\":\"repair\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"test\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":%q},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", body)
			}))
			t.Cleanup(server.Close)
			compiled, err := CompileResultContractDocument("findings.json", []byte(collectedFindingSchema))
			if err != nil {
				t.Fatal(err)
			}
			c, item, ctx, receipt := resultCollectionTaskFixture(t, server.URL+"/v1", true, func(spec *TodoSpec) {
				spec.ResultContract = new(compiled.ref(true))
				spec.VerifySpec = &VerificationSpec{Type: VerifyTaskResultAssert, TaskResultAssertions: []TaskResultAssertion{{Pointer: "/findings", Op: "equals_projection", Value: map[string]any{"pointer": "/structured_payload/value/findings", "fields": []string{"summary"}}}}}
			}, func(c *Coordinator) {
				c.session.ResultContracts = map[string]*CompiledResultContract{compiled.ID: compiled}
			})
			checkpoint, err := c.beginResultCollection(ctx, item.ID, receipt, "observed finding")
			if err != nil {
				t.Fatal(err)
			}
			checkpoint, err = c.reserveResultCollection(ctx, checkpoint, "first-collector", []byte(`{"tools":[]}`))
			if err != nil {
				t.Fatal(err)
			}
			checkpoint, err = c.recordCollectionResponse(ctx, checkpoint, []byte(`{"status":"success","summary":"review complete","findings":[{"summary":"different"}],"structured_payload":{"findings":[{"summary":"observed"}]}}`))
			if err != nil {
				t.Fatal(err)
			}
			checkpoint, err = c.prepareCollectionClaims(ctx, checkpoint)
			if err != nil {
				t.Fatal(err)
			}
			if err = c.commitPreparedCollection(ctx, checkpoint); err == nil || localResultRejectionReason(err) != RepairFailureInvalidSchema {
				t.Fatalf("unexpected admission error: %v", err)
			}
			if state == ResultCollectionReceived {
				if _, err = c.recordCollectionFormatFailure(ctx, checkpoint); err != nil {
					t.Fatal(err)
				}
			}
			events, err := c.EventJournal().ReadEvents(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			c.revokeTaskOccurrence(item.ID)
			c.taskTracker = NewTaskTracker()
			c.taskTracker.TodoList().AddReserved(ReduceToTodoList(events))
			worker := scriptWorker(textTurn("must never execute"))
			c.workerAgentOverride = worker
			restored := c.todoItemByID(item.ID)
			_, err = c.executeTask(WithSessionResume(t.Context()), taskDefFromTodoItem(restored), item.ID)
			if err != nil {
				t.Fatal(err)
			}
			current := c.todoItemByID(item.ID)
			if worker.Calls() != 0 || calls.Load() != 1 || current.Status != TaskDone || currentResultCollection(current).TurnsUsed != 2 || currentResultCollection(current).Work != checkpoint.Work {
				t.Fatal("resume replayed work, reset budget, or lost completion")
			}
		})
	}
}

func TestCollectionProjectionFormatFailureKeepsContractBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name         string
		pointer      string
		source       string
		artifact     bool
		otherFailure bool
		want         bool
	}{
		{name: "findings", pointer: "/findings", source: "/structured_payload/value/findings", want: true},
		{name: "invariants", pointer: "/invariant_verification/assessments", source: "/structured_payload/value/findings", want: true},
		{name: "runtime_output", pointer: "/outputs", source: "/structured_payload/value/findings"},
		{name: "receipt_source", pointer: "/findings", source: "/outputs/findings"},
		{name: "materialized_artifact", pointer: "/findings", source: "/structured_payload/value/findings", artifact: true},
		{name: "other_contract_failure", pointer: "/findings", source: "/structured_payload/value/findings", otherFailure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := &TaskResult{Status: TaskResultStatusSuccess, Summary: "reviewed", Findings: []Finding{{Summary: "outer"}}, InvariantVerification: &InvariantVerificationResult{Assessments: []InvariantAssessment{{Summary: "outer"}}}, StructuredPayload: &ResultPayload{Value: []byte(`{"findings":[{"summary":"inner"}]}`)}}
			if tc.artifact {
				result.Artifacts = []ArtifactRef{{ID: "materialized"}}
			}
			assertions := []TaskResultAssertion{{Pointer: tc.pointer, Op: "equals_projection", Value: map[string]any{"pointer": tc.source, "fields": []string{"summary"}}}}
			if tc.otherFailure {
				assertions = append(assertions, TaskResultAssertion{Pointer: "/summary", Op: "equals", Value: "required acceptance"})
			}
			contract := taskResultSubmissionContract{SubmissionTaskResultAssertions: assertions}
			if got := submissionProjectionFormatFailure(contract, result); got != tc.want {
				t.Fatalf("repairable=%t, want %t", got, tc.want)
			}
		})
	}
}

func TestResultCollectionDecodesAdvertisedFileEntries(t *testing.T) {
	c, item, _, _ := resultCollectionFixture(t)
	for _, tc := range []struct {
		name   string
		fields string
		valid  bool
	}{
		{name: "strings", fields: `"files_read":["source.go"],"files_modified":["result.go"]`, valid: true},
		{name: "mixed", fields: `"files_read":["source.go",{"path":"other.go","purpose":"verified"}]`, valid: true},
		{name: "literal_path", fields: `"files_read":["[source].go"]`, valid: true},
		{name: "scalar", fields: `"files_read":"source.go"`},
		{name: "number", fields: `"files_read":[42]`},
		{name: "unknown_member", fields: `"files_read":[{"path":"source.go","unexpected":true}]`},
		{name: "duplicate_member", fields: `"files_read":[{"path":"source.go","path":"other.go"}]`},
		{name: "runtime_override", fields: `"files_read":["source.go"],"outputs":{"accepted":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := `{"status":"success","summary":"reviewed",` + tc.fields + `}`
			info := collectionSubmissionInfo(c, item.ID)
			if tc.valid && validateToolArguments(raw, info) != nil {
				t.Fatal("schema did not advertise fixture")
			}
			input, err := c.decodeCollectionClaims(item.ID, []byte(raw))
			if (err == nil) != tc.valid {
				t.Fatalf("input=%+v err=%v", input, err)
			}
			if tc.valid && (len(input.FilesRead) == 0 || input.FilesRead[0].Path == "") {
				t.Fatal("file path lost")
			}
			if tc.name == "strings" && (input.FilesRead[0].Path != "source.go" || input.FilesModified[0].Path != "result.go") {
				t.Fatal("string paths changed")
			}
			if tc.name == "mixed" && (len(input.FilesRead) != 2 || input.FilesRead[1].Purpose != "verified") {
				t.Fatal("object fields changed")
			}
		})
	}
}

func TestResultCollectionFailureProjectsCollectorDiagnostic(t *testing.T) {
	for _, reason := range []RepairFailureReason{RepairFailureInvalidSchema, RepairFailureContract, RepairFailureSource} {
		t.Run(string(reason), func(t *testing.T) {
			c, item, ctx, checkpoint := beginCollectionFixture(t)
			cause := errors.New("/files_read/0: expected path; api_token=collector-secret")
			failure := c.collectionFailure(ctx, checkpoint, reason, cause)
			c.recordCollectionStopReceipt(item.ID, failure)
			current := todoByID(t, c, item.ID)
			current.LastOperation = "view"
			event := c.failureEventForItem(current, FailureProtocol, NeedsHuman, "result collection failed", FailureFingerprint{Digest: "stable"}, item.ID)
			if event.Command != "result_collection" || !strings.Contains(event.Stderr, "/files_read/0") || strings.Contains(event.Hint, submitResultToolName) || strings.Contains(event.Stderr, "collector-secret") {
				t.Fatalf("wrong collector failure: %+v", event)
			}
			if event.Fingerprint != "stable" {
				t.Fatal("diagnostic changed failure fingerprint")
			}
			if current.ExecutionReceipt.RepairProvenance.Error == "" {
				t.Fatal("terminal diagnostic was not retained")
			}
			c.PersistFailureWithClassAndStatusAndOutput(item.Agent, item.Goal, item.ID, "collection stopped", NeedsHuman, FailureProtocol, TaskBlocked, "original report")
			events, err := c.EventJournal().ReadEvents(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			replayed := ReduceToTodoList(events)[0]
			if replayed.FailureEvent == nil || replayed.FailureEvent.Command != "result_collection" || replayed.ExecutionReceipt.RepairProvenance.Error != current.ExecutionReceipt.RepairProvenance.Error {
				t.Fatal("replay lost the collector failure and exact diagnostic")
			}
		})
	}
}

func TestResultCollectionInterruptedCheckpointProjectsCurrentFailure(t *testing.T) {
	for _, state := range []ResultCollectionState{ResultCollectionPending, ResultCollectionInFlight, ResultCollectionReceived, ResultCollectionPrepared} {
		t.Run(string(state), func(t *testing.T) {
			c, item, ctx, checkpoint := beginCollectionFixture(t)
			var err error
			if state != ResultCollectionPending {
				checkpoint, err = c.reserveResultCollection(ctx, checkpoint, "interrupted-collector", []byte(`{"tools":[]}`))
				if err != nil {
					t.Fatal(err)
				}
			}
			if state == ResultCollectionReceived || state == ResultCollectionPrepared {
				checkpoint, err = c.recordCollectionResponse(ctx, checkpoint, []byte(`{"status":"success","summary":"complete report"}`))
				if err != nil {
					t.Fatal(err)
				}
			}
			if state == ResultCollectionPrepared {
				checkpoint, err = c.prepareCollectionClaims(ctx, checkpoint)
				if err != nil {
					t.Fatal(err)
				}
			}
			expired, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
			defer cancel()
			failure := c.collectionFailure(expired, checkpoint, RepairFailureCommit, fmt.Errorf("read artifact metadata: %w", expired.Err()))
			c.recordCollectionStopReceipt(item.ID, failure)
			current := todoByID(t, c, item.ID)
			current.LastOperation = "old_failed_tool"
			event := c.failureEventForItem(current, FailureProtocol, NeedsHuman, failure.Error(), FailureFingerprint{}, item.ID)
			if event.Command != "result_collection" || event.Phase != "protocol" || event.FailureType != FailureTypeResultCollection || !strings.Contains(event.Stderr, context.DeadlineExceeded.Error()) {
				t.Fatalf("interrupted collector attributed to earlier work: %+v", event)
			}
			c.PersistFailureWithClassAndStatusAndOutput(item.Agent, item.Goal, item.ID, failure.Error(), NeedsHuman, FailureProtocol, TaskBlocked, "complete work report")
			events, err := c.EventJournal().ReadEvents(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			replayed := ReduceToTodoList(events)[0]
			if replayed.FailureEvent.Command != "result_collection" || replayed.ExecutionReceipt.ResultCollection.State != state || replayed.ExecutionReceipt.ResultCollection.Work != checkpoint.Work {
				t.Fatal("terminal replay lost the diagnostic or original collection progress")
			}
			current.ExecutionReceipt.RepairProvenance.RepairAttempts++
			if _, ok := resultCollectionFailureDiagnostic(current); ok {
				t.Fatal("diagnostic accepted provenance for another collection turn")
			}
		})
	}
}
