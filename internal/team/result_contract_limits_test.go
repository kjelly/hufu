package team

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kjelly/hufu/internal/agent"
)

func TestContractDataflowSchemaLimitOnFirstAndRepairRequests(t *testing.T) {
	const path = "/structured_payload/samples/0/rationale"
	for _, limit := range []int{180, 240} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			schema := fmt.Sprintf(`{
    "type":"object","additionalProperties":false,
    "x-hufu-pinned-candidate-repair":true,
    "x-hufu-condensable-fields":["/samples/*/rationale"],
    "x-hufu-submission-fields":["status","summary","structured_payload"],
    "required":["samples"],"properties":{
     "samples":{"type":"array","minItems":1,"maxItems":2,"items":{
      "type":"object","additionalProperties":false,"required":["rationale"],
      "properties":{"rationale":{"type":"string","minLength":1,"maxLength":%d}}
     }}
    }
   }`, limit)
			compiled, err := CompileResultContractDocument("samples.json", []byte(schema))
			if err != nil {
				t.Fatal(err)
			}
			var turns atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/chat/completions" {
					_, _ = fmt.Fprint(w, `{"model":"test","parameters":"num_ctx 131072","capabilities":["completion","tools"]}`)
					return
				}
				var request struct {
					Messages json.RawMessage
					Tools    []struct {
						Function struct {
							Name, Description string
							Parameters        map[string]any
						}
					}
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					return
				}
				n := turns.Add(1)
				var messages []struct{ Content any }
				if err := json.Unmarshal(request.Messages, &messages); err != nil {
					t.Error(err)
					return
				}
				prompt := fmt.Sprint(messages)
				want := fmt.Sprintf("at most %d characters", limit)
				for _, tool := range request.Tools {
					if tool.Function.Name != submitResultToolName {
						continue
					}
					params := tool.Function.Parameters
					data, _ := json.Marshal(params)
					t.Logf("turn %d parameters %d bytes, messages %d bytes, estimated content tokens %d", n, len(data), len(request.Messages), estimateTokenCount(prompt))
					switch n {
					case 1:
						field := candidateSchemaAt(params, path)
						rows := candidateSchemaAt(params, "/structured_payload/samples")
						if field["maxLength"] != nil || rows["maxItems"] != nil || !strings.Contains(fmt.Sprint(field["description"]), want) || !strings.Contains(fmt.Sprint(rows["description"]), "at most 2 items") {
							t.Errorf("first tool lost bounds: field=%v array=%v", field, rows["description"])
						}
						args := fmt.Sprintf(`{"status":"success","summary":"Checked","structured_payload":{"samples":[{"rationale":%q}]}}`, condensationText(limit+1))
						writePRCoordinatorTool(t, w, "test", submitResultToolName, args, 1)
						return
					case 2:
						if !strings.Contains(prompt, want) || !strings.Contains(prompt, path) || !strings.Contains(tool.Function.Description, fmt.Sprintf(`"expected":["%d"]`, limit)) {
							t.Errorf("repair lacks limit, path or diagnostic: %s", tool.Function.Description)
						}
						writePRCoordinatorTool(t, w, "test", submitResultToolName, fmt.Sprintf(`{"edits":[{"operation":"replace","path":%q,"value":%q}]}`, path, condensationText(limit+2)), 2)
						return
					}
				}
				t.Errorf("unexpected tool request at turn %d", n)
				http.Error(w, "unexpected request", 400)
			}))
			t.Cleanup(server.Close)
			c, _, _, _ := resultCollectionProviderFixture(t, server.URL+"/v1", false, func(c *Coordinator) {
				c.session.Agents["worker"].ResultTransport = agent.ResultTransportTool
				c.modelProfileRuntime = NewModelProfileRuntime(c.providerManager, false)
				c.providerBoundaryStarted = true
				c.session.ResultContracts = map[string]*CompiledResultContract{compiled.ID: compiled}
				c.session.AgentResultContracts = map[string]ResultContractRef{"worker": compiled.ref(true)}
			})
			c.providerBoundaryStart = func(context.Context, string) error { return nil }
			c.delegatedTasks = make(map[string]int)
			testTaskCache(c).entries = make(map[string][]cachedTaskEntry)
			_, err = c.ExecuteTasks(t.Context(), []TaskDef{{ID: "assess", Agent: "worker", Model: "ollama/test", Goal: "Assess samples", SideEffect: SideEffectNone, Execution: ExecutionContract{RequiresResult: true, ForbidArtifacts: true}}})
			items := c.taskTracker.TodoList().Items()
			if err == nil || turns.Load() != 2 || len(items) != 2 {
				t.Fatalf("expected rejected edit, turns=%d tasks=%d err=%v", turns.Load(), len(items), err)
			}
			item := items[1]
			if item.Status != TaskBlocked || item.ResultCandidate == nil || item.ResultCandidate.Version != 1 || item.ExecutionReceipt == nil || item.ExecutionReceipt.AcceptedResult != nil {
				t.Fatalf("expected blocked task with original candidate, status %s", item.Status)
			}
			receipt := item.ExecutionReceipt
			if receipt.WorkSubmissionFailure != RepairFailureInvalidSchema || !strings.Contains(receipt.WorkSubmissionRejection.Stderr, fmt.Sprintf("got %d, want %d", limit+1, limit)) {
				t.Fatalf("wrong original rejection: %s", receipt.WorkSubmissionRejection.Stderr)
			}
			for _, size := range []int{limit, limit + 1} {
				raw := fmt.Sprintf(`{"samples":[{"rationale":%q}]}`, condensationText(size))
				checkSubmissionAdapters(t, c, item, raw, size == limit)
			}
		})
	}
}

func checkSubmissionAdapters(t *testing.T, c *Coordinator, item *TodoItem, raw string, valid bool) {
	t.Helper()
	var reason RepairFailureReason
	if !valid {
		reason = RepairFailureInvalidSchema
	}
	if err := compareSubmissionAdapters(t.Context(), c, item, raw, reason); err != nil {
		t.Fatal(err)
	}
}

func compareSubmissionAdapters(ctx context.Context, c *Coordinator, item *TodoItem, raw string, want RepairFailureReason) error {
	request := AttemptRequest{
		Task:                 taskDefFromTodoItem(item),
		resultContractSchema: c.session.ResultContracts[item.ResultContract.ID],
		resultEvidenceInputs: c.dependencyResultsForTask(item.ID),
		resultRuntimeInputs: func(spec *CompiledResultContract) (map[string]any, error) {
			return c.resultRuntimeInputValuesWithContext(ctx, spec, item.ID)
		},
	}
	local, localErr, repairable := c.validateStructuredPayloadClaims(ctx, item.ID, []byte(raw), false)
	external, externalErr := canonicalExternalStructuredPayload(request, &WorkerResultProposal{Status: TaskResultStatusSuccess, StructuredPayloadJSON: &raw}, nil)
	if want == "" {
		if localErr != nil || externalErr != nil || local == nil || !sameCanonicalEvidence(local, external) {
			return fmt.Errorf("valid inputs diverge: local %v external %v", localErr, externalErr)
		}
	} else if localErr == nil || repairable != (want == RepairFailureInvalidSchema) || localResultRejectionReason(externalErr) != want || local != nil || external != nil {
		return fmt.Errorf("expected %s, got local %v repairable=%t external %v", want, localErr, repairable, externalErr)
	}
	return nil
}

func TestContractDataflowMappingAndConditionalGuidance(t *testing.T) {
	const schema = `{
  "type":"object","additionalProperties":false,"required":["state","notes","receipt"],
  "x-hufu-runtime-inputs":[{"target":"/receipt","source_kind":"const"}],
  "properties":{
   "state":{"type":"string","enum":["open","closed"]},
   "reason":{"type":"string","maxLength":12},
   "notes":{"type":"object","additionalProperties":{"type":"string","maxLength":3}},
   "receipt":{"type":"string","const":"hidden-value"}
  },
  "if":{"properties":{"state":{"const":"open"}}},"then":{"required":["reason"]}
 }`
	c, item, _, _ := resultCandidateFixtureWithSchema(t, schema)
	compiled := c.session.ResultContracts[item.ResultContract.ID]
	for _, external := range []bool{false, true} {
		prompt := resultContractPromptSection(item.ResultContract, compiled, external)
		if strings.Contains(prompt, "hidden-value") || !strings.Contains(prompt, `"then":{"required":["reason"]}`) || !strings.Contains(prompt, `"additionalProperties":{"maxLength":3`) {
			t.Fatalf("incorrect projected guidance: %s", prompt)
		}
	}
	for _, tc := range []struct {
		raw   string
		valid bool
	}{
		{`{"state":"closed","notes":{"a/~":"界界界"}}`, true},
		{`{"state":"open","notes":{}}`, false},
		{`{"state":"open","reason":"why","notes":{"a/~":"界界界界"}}`, false},
	} {
		checkSubmissionAdapters(t, c, item, tc.raw, tc.valid)
	}
}

func TestContractDataflowBoundDescriptionsPreserveShapeAtCapacity(t *testing.T) {
	field := map[string]any{"type": "string"}
	shape := map[string]any{"type": "object", "properties": map[string]any{"entry": field}, "required": []any{"entry"}}
	guidance := map[string]any{"type": "object", "properties": map[string]any{"entry": map[string]any{"type": "string", "maxLength": 12}}}
	shape["description"] = ""
	data, err := json.Marshal(shape)
	if err != nil {
		t.Fatal(err)
	}
	shape["description"] = strings.Repeat("x", maxDynamicDescriptorBytes-len(data))
	describeSubmissionBounds(shape, guidance)
	if !dynamicSchemaEligible(shape) || field["description"] != nil || candidateSchemaAt(shape, "/entry") == nil || fmt.Sprint(shape["required"]) != "[entry]" {
		t.Fatal("guidance displaced the bounded descriptor")
	}
}

func TestContractDataflowReferenceGuidanceByTransport(t *testing.T) {
	const fields = `"reference":{"type":"string","minLength":71,"pattern":"^sha256-[0-9a-f]{64}$"}`
	const contract = `{"type":"object","additionalProperties":false,
 "x-hufu-evidence-keys":{"pointers":["/reference"]},`
	const plain = contract + `"required":["reference"],"properties":{` + fields + `}}`
	const bound = contract + `"x-hufu-runtime-inputs":[{"target":"/receipt","source_kind":"const"}],
 "required":["reference","receipt"],"properties":{"receipt":{"type":"string","const":"hidden-value"},` + fields + `}}`
	for _, document := range []string{plain, bound} {
		compiled, err := CompileResultContractDocument("references.json", []byte(document))
		if err != nil {
			t.Fatal(err)
		}
		ref := compiled.ref(true)
		for _, external := range []bool{false, true} {
			prompt := resultContractPromptSection(&ref, compiled, external)
			if strings.Contains(prompt, "hidden-value") || !strings.Contains(prompt, "^sha256-") ||
				strings.Contains(prompt, evidenceKeyPattern) == external || strings.Contains(prompt, `"minLength":71`) != external {
				t.Errorf("wrong evidence constraints for external=%t: %s", external, prompt)
			}
		}
	}
}
