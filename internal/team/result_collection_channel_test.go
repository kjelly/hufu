package team

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/modelprofile"
)

func TestResultCollectionResponseChannelsPreserveAdmissionAndBudget(t *testing.T) {
	for _, tc := range []struct {
		name         string
		mode         agent.CollectorResponseChannel
		first        string
		second       string
		text         string
		wantText     bool
		wantCalls    int32
		wantAccepted bool
	}{
		{name: "automatic fallback", mode: agent.CollectorResponseAuto, first: `{"result":"broken JSON"}`, text: `{"status":"success","summary":"saved report"}`, wantText: true, wantCalls: 2, wantAccepted: true},
		{name: "fallback still validates", mode: agent.CollectorResponseAuto, first: `{"result":[]}`, text: `{"status":"invented","summary":"saved report"}`, wantText: true, wantCalls: 2},
		{name: "fallback rejects prose", mode: agent.CollectorResponseAuto, first: `{"result":null}`, text: `analysis {"status":"success","summary":"saved report"}`, wantText: true, wantCalls: 2},
		{name: "semantic rejection stays on function", mode: agent.CollectorResponseAuto, first: `{"result":{"status":"invented","summary":"saved report"}}`, wantCalls: 2},
		{name: "explicit function", mode: agent.CollectorResponseFunction, first: `{"result":"broken JSON"}`, wantCalls: 2},
		{name: "legacy function", first: `{"result":"broken JSON"}`, wantCalls: 2},
		{name: "function repairs mixed envelope", mode: agent.CollectorResponseFunction, first: `{"result":{"status":"success","summary":"saved report"},"status":"success"}`, second: `{"result":{"status":"success","summary":"saved report"}}`, wantCalls: 2, wantAccepted: true},
		{name: "explicit text", mode: agent.CollectorResponseTextJSON, text: `{"status":"success","summary":"saved report"}`, wantText: true, wantCalls: 1, wantAccepted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/chat/completions" {
					_, _ = fmt.Fprint(w, `{"model":"test","parameters":"num_ctx 131072","capabilities":["completion","tools"]}`)
					return
				}
				var request map[string]any
				if err := json.UnmarshalRead(r.Body, &request); err != nil {
					t.Error(err)
					return
				}
				n := calls.Add(1)
				if n > tc.wantCalls {
					t.Error("collector exceeded bounded calls")
					http.Error(w, "extra call", http.StatusBadRequest)
					return
				}
				textChannel := tc.wantText && (tc.mode == agent.CollectorResponseTextJSON || n == 2)
				w.Header().Set("Content-Type", "text/event-stream")
				if textChannel {
					if tools, _ := request["tools"].([]any); len(tools) != 0 {
						t.Error("text channel exposed tools")
					}
					if choice, ok := request["tool_choice"]; ok && choice != "none" {
						t.Error("text channel allowed tool choice")
					}
					_, _ = fmt.Fprintf(w, "data: {\"id\":\"text\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"test\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":%q},\"finish_reason\":null}]}\n\ndata: {\"id\":\"text\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"test\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", tc.text)
					return
				}
				assertCollectorResponseChannel(t, request)
				arguments := tc.first
				if n == 2 && tc.second != "" {
					arguments = tc.second
				}
				_, _ = fmt.Fprintf(w, "data: {\"id\":\"function\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"test\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"return\",\"type\":\"function\",\"function\":{\"name\":\"return_result\",\"arguments\":%q}}]},\"finish_reason\":null}]}\n\ndata: {\"id\":\"function\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"test\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n", arguments)
			}))
			t.Cleanup(server.Close)
			c, item, ctx, receipt := resultCollectionProviderFixture(t, server.URL+"/v1", true, func(c *Coordinator) {
				c.session.Config.CollectorResponseChannel = tc.mode
			})
			worker := scriptWorker(textTurn("must not repeat work"))
			c.workerAgentOverride = worker
			err := c.collectReturnedWork(ctx, c.session.Agents[item.Agent], receipt, "saved report", "original task")
			if (err == nil) != tc.wantAccepted || calls.Load() != tc.wantCalls || worker.Calls() != 0 {
				t.Fatalf("accepted=%v calls=%d worker=%d err=%v", err == nil, calls.Load(), worker.Calls(), err)
			}
			if !tc.wantAccepted && !strings.Contains(err.Error(), "model or an upstream provider/adapter") {
				t.Fatal("terminal collector error lost the possible model/provider cause hint")
			}
			item = c.todoItemByID(item.ID)
			checkpoint := currentResultCollection(item)
			if checkpoint.TurnsUsed != int(tc.wantCalls) || checkpoint.SourceRunID != receipt.RunID || checkpoint.ModelExecutionID != receipt.ModelExecutionID {
				t.Fatal("channel selection changed work identity or model budget")
			}
			if tc.wantAccepted {
				accepted, err := c.acceptedCollectionResult(t.Context(), item, checkpoint)
				if err != nil || accepted.Summary != "saved report" {
					t.Fatalf("canonical admission: %v", err)
				}
			}
			c = reopenRecoveryCoordinator(t, c)
			checkpoint = currentResultCollection(c.todoItemByID(item.ID))
			if tc.wantText || tc.mode == agent.CollectorResponseFunction {
				wantChannel := agent.CollectorResponseFunction
				if tc.wantText {
					wantChannel = agent.CollectorResponseTextJSON
				}
				channel, err := c.collectionResponseChannel(t.Context(), checkpoint, modelprofile.CapabilityYes)
				if err != nil || channel != wantChannel {
					t.Fatalf("restart lost response channel: %s %v", channel, err)
				}
			}
			if tc.mode == agent.CollectorResponseAuto && tc.wantText && tc.wantCalls == 2 {
				events, err := c.EventJournal().ReadEvents(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				foundOriginal := false
				for _, event := range events {
					if event.Type != string(EventTaskResultCollectionCheckpointed) {
						continue
					}
					var payload resultCollectionEvent
					if err := json.Unmarshal(event.Payload, &payload, collectionDurationFormat); err != nil {
						t.Fatal(err)
					}
					prior := payload.Receipt.ResultCollection
					if prior.TurnsUsed == 1 && prior.State == ResultCollectionReceived {
						blob, err := c.readCollectionBlobRecord(t.Context(), prior, "response", prior.Response)
						if err == nil && strings.Contains(string(blob.Data), tc.first) {
							foundOriginal = true
						}
					}
				}
				if !foundOriginal {
					t.Fatal("channel fallback lost original rejected arguments")
				}
			}
		})
	}
}

func TestResultCollectionDistinguishesOutputLimitFromInvalidClaims(t *testing.T) {
	for _, test := range []struct {
		name        string
		body        string
		finish      string
		providerCap bool
		reason      RepairFailureReason
		corrects    bool
		calls       int32
	}{
		{name: "empty at limit", finish: "length", reason: repairFailureCollectionOutputLimit, calls: 2},
		{name: "partial at limit", body: `{"status":"success","summary":"saved`, finish: "length", reason: repairFailureCollectionOutputLimit, calls: 2},
		{name: "ordinary correction after capped response", finish: "length", corrects: true, calls: 2},
		{name: "provider default keeps ordinary reason", finish: "length", providerCap: true, reason: RepairFailureInvalidSchema, calls: 2},
		{name: "provider default keeps correction", finish: "length", providerCap: true, corrects: true, calls: 2},
		{name: "partial without limit", body: `{"status":"success","summary":"saved`, finish: "stop", reason: RepairFailureInvalidSchema, calls: 2},
		{name: "empty without limit", finish: "stop", reason: RepairFailureInvalidSchema, calls: 2},
		{name: "complete invalid at limit", body: `{"status":"invented"}`, finish: "length", reason: RepairFailureInvalidSchema, calls: 2},
		{name: "complete valid at limit", body: `{"status":"success","summary":"saved report"}`, finish: "length", calls: 1},
		{name: "unclosed fence at limit", body: "```json\n{\"status\":\"success\",\"summary\":\"saved report\"}", finish: "length", reason: repairFailureCollectionOutputLimit, calls: 2},
		{name: "unclosed fence without limit", body: "```json\n{\"status\":\"success\",\"summary\":\"saved report\"}", finish: "stop", reason: RepairFailureInvalidSchema, calls: 2},
		{name: "complete fence at limit", body: "```json\n{\"status\":\"success\",\"summary\":\"saved report\"}\n```", finish: "length", calls: 1},
		{name: "partial opening fence before trailing space at limit", body: "```json ", finish: "length", reason: RepairFailureInvalidSchema, calls: 2},
		{name: "partial closing fence before trailing space at limit", body: "```json\n{\"status\":\"success\",\"summary\":\"saved report\"}\n`` ", finish: "length", reason: RepairFailureInvalidSchema, calls: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int32
			var firstMaxTokens atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/chat/completions" {
					_, _ = fmt.Fprint(w, `{"model":"test","parameters":"num_ctx 131072","capabilities":["completion","tools"]}`)
					return
				}
				var request struct {
					MaxTokens *int           `json:"max_tokens"`
					Messages  jsontext.Value `json:"messages"`
				}
				if err := json.UnmarshalRead(r.Body, &request); err != nil {
					t.Error(err)
					return
				}
				if (request.MaxTokens == nil) != test.providerCap {
					t.Errorf("collector request max_tokens = %v, provider default = %t", request.MaxTokens, test.providerCap)
				}
				body, finish := test.body, test.finish
				switch calls.Add(1) {
				case 1:
					if request.MaxTokens != nil {
						firstMaxTokens.Store(int64(*request.MaxTokens))
					}
				case 2:
					if request.MaxTokens != nil && int64(*request.MaxTokens) != firstMaxTokens.Load() {
						t.Errorf("ordinary correction max_tokens = %d, want the original %d", *request.MaxTokens, firstMaxTokens.Load())
					}
					messages := string(request.Messages)
					capped := test.finish == "length" && incompleteCollectionJSON([]byte(test.body))
					hasDiagnostic := strings.Contains(messages, collectionOutputLimitDiagnostic)
					hasGuidance := strings.Contains(messages, "## Previous response reached the output limit")
					if hasDiagnostic != capped || hasGuidance != capped {
						t.Errorf("ordinary correction output-limit diagnostic = %t, guidance = %t, want %t", hasDiagnostic, hasGuidance, capped)
					}
					if test.body == "" && !strings.Contains(messages, "collector returned no result") {
						t.Error("ordinary correction lost the empty-response diagnostic")
					}
					if test.corrects {
						body, finish = `{"status":"success","summary":"saved report"}`, "stop"
					}
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, `data: {"id":"collector","object":"chat.completion.chunk","created":1,"model":"test","choices":[{"index":0,"delta":{"role":"assistant","content":%q},"finish_reason":null}]}`+"\n\n", body)
				_, _ = fmt.Fprintf(w, `data: {"id":"collector","object":"chat.completion.chunk","created":1,"model":"test","choices":[{"index":0,"delta":{},"finish_reason":%q}]}`+"\n\ndata: [DONE]\n\n", finish)
			}))
			t.Cleanup(server.Close)
			c, item, ctx, receipt := resultCollectionProviderFixture(t, server.URL+"/v1", true, func(c *Coordinator) {
				c.session.Config.CollectorResponseChannel = agent.CollectorResponseTextJSON
				if !test.providerCap {
					c.session.Agents["worker"].Generation.MaxTokens = "32768"
				}
			})
			worker := scriptWorker(textTurn("must not repeat work"))
			c.workerAgentOverride = worker
			err := c.collectReturnedWork(ctx, c.session.Agents[item.Agent], receipt, "saved report", "original task")
			if test.reason == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if failure, ok := errors.AsType[*resultCollectionFailure](err); !ok || failure.Reason != test.reason {
				t.Errorf("collector failure = %v, want %q", err, test.reason)
			}
			if calls.Load() != test.calls || worker.Calls() != 0 {
				t.Fatalf("collector calls = %d, want %d, worker calls = %d", calls.Load(), test.calls, worker.Calls())
			}
			before := currentResultCollection(c.todoItemByID(item.ID))
			reopened := reopenRecoveryCoordinator(t, c)
			item = reopened.todoItemByID(item.ID)
			after := currentResultCollection(item)
			if !sameCanonicalEvidence(before, after) || after.TurnsUsed != int(test.calls) {
				t.Fatal("replay changed the collection checkpoint or budget")
			}
			if test.reason == "" {
				accepted, err := reopened.acceptedCollectionResult(t.Context(), item, after)
				if err != nil || accepted.Summary != "saved report" {
					t.Fatalf("canonical admission after replay: %v", err)
				}
			}
		})
	}
}

func TestResultCollectionStreamWhitespace(t *testing.T) {
	const claimsPrefix = `{"status":`
	const claimsSuffix = `"success","summary":"saved report"}`
	const claims = claimsPrefix + claimsSuffix
	reasoningPrefix := "Preparing claims" + strings.Repeat(" ", 75)
	for _, test := range []struct {
		name      string
		reasoning []string
		response  string
		wantAbort bool
	}{
		{name: "reasoning in one delta", reasoning: []string{reasoningPrefix + "now"}, response: claims},
		{name: "reasoning split after whitespace", reasoning: []string{reasoningPrefix, "now"}, response: claims},
		{name: "whitespace in claims", response: claimsPrefix + strings.Repeat(" ", 100) + claimsSuffix},
		{name: "reasoning without progress", reasoning: []string{strings.Repeat(" ", maxConsecutiveWhitespaceRunes-1), "\t"}, response: claims, wantAbort: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/chat/completions" {
					_, _ = fmt.Fprint(w, `{"model":"test","parameters":"num_ctx 131072","capabilities":["completion","tools"]}`)
					return
				}
				calls.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				writeDelta := func(field, value string) {
					_, _ = fmt.Fprintf(w, `data: {"id":"whitespace","object":"chat.completion.chunk","created":1,"model":"test","choices":[{"index":0,"delta":{%q:%q},"finish_reason":null}]}`+"\n\n", field, value)
				}
				for _, delta := range test.reasoning {
					writeDelta("reasoning_content", delta)
				}
				writeDelta("content", test.response)
				_, _ = fmt.Fprint(w, `data: {"id":"whitespace","object":"chat.completion.chunk","created":1,"model":"test","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
			}))
			t.Cleanup(server.Close)
			c, item, ctx, receipt := resultCollectionProviderFixture(t, server.URL+"/v1", true, func(c *Coordinator) {
				c.session.Config.CollectorResponseChannel = agent.CollectorResponseTextJSON
			})
			worker := scriptWorker(textTurn("must not repeat work"))
			c.workerAgentOverride = worker
			err := c.collectReturnedWork(ctx, c.session.Agents[item.Agent], receipt, "saved report", "original task")
			if calls.Load() != 1 || worker.Calls() != 0 {
				t.Fatal("collection repeated work or exceeded one call")
			}
			if test.wantAbort {
				failure, ok := errors.AsType[*resultCollectionFailure](err)
				if !ok || failure.Reason != repairFailureCollectionUnavailable || !errors.Is(err, ErrDegenerateRepetitionLoop) {
					t.Fatalf("expected collection to abort on the whitespace limit, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}

			c = reopenRecoveryCoordinator(t, c)
			item = c.todoItemByID(item.ID)
			checkpoint := currentResultCollection(item)
			if checkpoint.TurnsUsed != 1 ||
				checkpoint.SourceRunID != receipt.RunID || checkpoint.ModelExecutionID != receipt.ModelExecutionID {
				t.Fatal("collection changed the work identity or exceeded its budget")
			}
			accepted, err := c.acceptedCollectionResult(t.Context(), item, checkpoint)
			if err != nil || accepted.Summary != "saved report" {
				t.Fatalf("canonical admission after reopen: %v", err)
			}
			blob, err := c.readCollectionBlobRecord(t.Context(), checkpoint, "response", checkpoint.Response)
			if err != nil {
				t.Fatal(err)
			}
			if string(blob.Data) != test.response {
				t.Errorf("saved collector response = %q, want %q", blob.Data, test.response)
			}
		})
	}
}

func TestResultCollectionChannelFallbackSurvivesRestartBeforeDispatch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"model":"test","parameters":"num_ctx 131072","capabilities":["completion","tools"]}`)
	}))
	t.Cleanup(server.Close)
	c, item, ctx, receipt := resultCollectionProviderFixture(t, server.URL+"/v1", true, func(c *Coordinator) {
		c.session.Config.CollectorResponseChannel = agent.CollectorResponseAuto
	})
	checkpoint, err := c.beginResultCollection(ctx, item.ID, receipt, "saved report")
	if err != nil {
		t.Fatal(err)
	}
	_, request, err := c.prepareCollectionInvocation(ctx, c.session.Agents[item.Agent], checkpoint, "first-function", "")
	if err != nil {
		t.Fatal(err)
	}
	checkpoint, err = c.reserveResultCollection(ctx, checkpoint, "first-function", request)
	if err != nil {
		t.Fatal(err)
	}
	channel, err := c.collectionResponseChannel(t.Context(), checkpoint, modelprofile.CapabilityYes)
	if err != nil || channel != agent.CollectorResponseFunction {
		t.Fatalf("missing response triggered fallback: %s %v", channel, err)
	}
	raw := `{"result":"malformed claims"}`
	checkpoint, err = c.recordCollectionResponseUsage(ctx, checkpoint, []byte(raw), ExecutionUsage{}, &agent.StructuredResponseIssue{Code: "type", Pointer: "/result", Expected: "object", Actual: "string"})
	if err != nil {
		t.Fatal(err)
	}
	work := checkpoint.Work
	c = reopenRecoveryCoordinator(t, c)
	checkpoint = currentResultCollection(c.todoItemByID(item.ID))
	channel, err = c.collectionResponseChannel(t.Context(), checkpoint, modelprofile.CapabilityYes)
	if err != nil || channel != agent.CollectorResponseTextJSON || checkpoint.TurnsUsed != 1 || checkpoint.Work != work {
		t.Fatalf("restart changed channel/budget/work: %s %v", channel, err)
	}
	c.session.Config.CollectorResponseChannel = agent.CollectorResponseFunction
	c.executionPolicy, err = newExecutionPolicyState(c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.collectionResponseChannel(t.Context(), checkpoint, modelprofile.CapabilityYes); err == nil {
		t.Fatal("current configuration bypassed frozen channel policy")
	}
}
