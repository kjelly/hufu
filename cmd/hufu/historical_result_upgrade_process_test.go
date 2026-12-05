package main

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kjelly/hufu/internal/team"
)

const upgradeHistoricalBody = "V1_CONTRACT_HISTORICAL_BODY_517204"

// A team that replaces a worker's result contract cannot keep running in the
// branch that froze the old contract, yet its old accepted results must stay
// grantable. A derived new-task fork admits the new contract and still sees
// the parent lineage, so the same workspace can inherit a result saved under
// the old contract. Workspaces that ran with versioning off (the default)
// switch to required mode and snapshot the settled source before forking.
func TestHistoricalResultCrossesResultContractUpgradeThroughDerivedFork(t *testing.T) {
	if testing.Short() {
		t.Skip("integration: mise run test-integration")
	}
	for _, initialMode := range []string{"off", "required"} {
		t.Run(initialMode, func(t *testing.T) { historicalResultCrossesResultContractUpgrade(t, initialMode) })
	}
}

func historicalResultCrossesResultContractUpgrade(t *testing.T, initialMode string) {
	var chatRequests, coordinatorCalls atomic.Int64
	var researcherPayload atomic.Value
	researcherPayload.Store(`{"value":"` + upgradeHistoricalBody + `"}`)
	var sawHistoricalBody atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/v1/models" {
				_, _ = fmt.Fprint(w, `{"object":"list","data":[{"id":"test","object":"model"}]}`)
			} else {
				_, _ = fmt.Fprint(w, `{"model":"test","parameters":"num_ctx 32768","model_info":{"general.architecture":"qwen2","qwen2.context_length":32768},"capabilities":["completion","tools"]}`)
			}
			return
		}
		chatRequests.Add(1)
		var request contractChatRequest
		if err := json.UnmarshalRead(r.Body, &request); err != nil {
			t.Error(err)
			return
		}
		encoded, _ := json.Marshal(request)
		text := string(encoded)
		coordinator := false
		for _, tool := range request.Tools {
			if tool.Function.Name == "finish" || tool.Name == "finish" {
				coordinator = true
			}
		}
		tool, arguments := "submit_result", `{"status":"success","summary":"verified analysis","details":"verified"}`
		switch {
		case coordinator:
			switch coordinatorCalls.Add(1) {
			case 1:
				tool, arguments = "agent", `{"tasks":[{"agent":"researcher","goal":"Prepare an analysis.","contract_id":"prepare-analysis"}]}`
			case 2:
				tool, arguments = "agent", `{"tasks":[{"agent":"verifier","goal":"Verify the analysis.","contract_id":"verify-analysis"}]}`
			default:
				tool, arguments = "finish", `{"response":"analysis completed"}`
			}
		case strings.Contains(text, "Researcher worker"):
			if strings.Contains(text, "Explicit Historical Result") && strings.Contains(text, upgradeHistoricalBody) {
				sawHistoricalBody.Store(true)
			}
			arguments = `{"status":"success","summary":"structured analysis","details":"analysis","structured_payload":` + researcherPayload.Load().(string) + `}`
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"id\":\"upgrade\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"test\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call-%d\",\"type\":\"function\",\"function\":{\"name\":%q,\"arguments\":%q}}]},\"finish_reason\":null}]}\n\ndata: {\"id\":\"upgrade\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"test\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n", chatRequests.Load(), tool, arguments)
	}))
	t.Cleanup(server.Close)

	f := historicalRunProcessFixture{versionedCLIFixture: newVersionedCLIFixture(t)}
	t.Chdir(f.subject)
	globalConfig := filepath.Join(os.Getenv("HOME"), ".config", "hufu", "hufu.yaml")
	if err := os.WriteFile(globalConfig, []byte("workspace-versioning:\n  mode: "+initialMode+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.search = filepath.Join(f.subject, ".agent-teams")
	dir := filepath.Join(f.search, "dev")
	if err := os.MkdirAll(filepath.Join(dir, "schemas"), 0o700); err != nil {
		t.Fatal(err)
	}
	researcher := "---\nname: researcher\nrole: worker\nside_effect: none\nresult-contract:\n  schema: schemas/analysis-v1.json\n  require-structured: true\n---\nResearcher worker. Return a structured analysis.\n"
	files := map[string]string{
		"team.yaml": fmt.Sprintf(`name: dev
worker-model: ollama/test
coordinator-model: ollama/test
provider-url: %s/v1
context-window: 65536
result-transport: tool
goal-mode: outcome
timeout: 15
max-rounds: 6
max-retries: 0
workflow:
  phases: [prepare, verify]
policies:
  allow_phase_skip: true
  require_phase_success: true
delegation:
  bind-task-goal-contracts: true
  allowed-workers: [researcher, verifier]
acceptance:
  commands: ["true"]
  required-workers: [researcher, verifier]
  require-no-unresolved-tasks: true
contracts:
  - id: prepare-analysis
    agent: researcher
    phase: prepare
    goal: Prepare an analysis.
    execution: {requires-result: true}
    verify: "true"
  - id: verify-analysis
    agent: verifier
    phase: verify
    goal: Verify the analysis.
    execution: {requires-result: true}
    verify: "true"
`, server.URL),
		"coordinator.md":           "---\nname: coordinator\nrole: coordinator\n---\nFollow the declared contracts, then finish.\n",
		"researcher.md":            researcher,
		"verifier.md":              "---\nname: verifier\nrole: worker\nside_effect: none\n---\nVerifier worker. Verify the fresh output.\n",
		"schemas/analysis-v1.json": `{"type":"object","required":["value"],"properties":{"value":{"type":"string"}},"additionalProperties":false}`,
		"schemas/analysis-v2.json": `{"type":"object","required":["value","close"],"properties":{"value":{"type":"string"},"close":{"type":"number","exclusiveMinimum":0}},"additionalProperties":false}`,
	}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	binary := buildTestBinary(t)

	output, err, diagnostic := f.run(t, binary, nil, "Prepare the original analysis.")
	if err != nil || output.Outcome != "completed" {
		t.Fatalf("v1 run: %v\n%s", err, diagnostic)
	}
	source := upgradeResearcherResult(t, f.control)
	resultID := team.HistoricalResultID(source)

	upgraded := strings.Replace(researcher, "analysis-v1.json", "analysis-v2.json", 1)
	if err := os.WriteFile(filepath.Join(dir, "researcher.md"), []byte(upgraded), 0o600); err != nil {
		t.Fatal(err)
	}
	researcherPayload.Store(`{"value":"fresh","close":21000.5}`)
	grant := []string{"--inherit-result", "researcher=" + resultID}

	before := chatRequests.Load()
	if _, err, diagnostic := f.run(t, binary, grant, "Review the v1 analysis in the same branch."); err == nil || chatRequests.Load() != before ||
		!strings.Contains(diagnostic, "result_contracts") {
		t.Fatalf("same-branch upgrade was admitted or reached a model: %v, requests=%d\n%s", err, chatRequests.Load()-before, diagnostic)
	}

	if initialMode != "required" {
		if err := os.WriteFile(globalConfig, []byte("workspace-versioning:\n  mode: required\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := derivedNativeProcess(t, f, binary, "workspace", "version", "snapshot", "--workspace", f.control); err != nil {
			t.Fatalf("snapshot settled source: %v\n%s", err, out)
		}
	}
	if out, err := derivedNativeProcess(t, f, binary, "session", "fork", "--name", "contract-v2", "--new-task", "--workspace", f.control, "--json"); err != nil {
		t.Fatalf("derived fork after upgrade: %v\n%s", err, out)
	}
	coordinatorCalls.Store(0)
	output, err, diagnostic = f.run(t, binary, grant, "Review the v1 analysis under the v2 contract.")
	if err != nil || output.Outcome != "completed" || !sawHistoricalBody.Load() || len(output.Teams) != 1 {
		t.Fatalf("derived upgrade run: %v, historical=%t\n%s", err, sawHistoricalBody.Load(), diagnostic)
	}
	states := make(map[string]string)
	for _, grant := range output.Teams[0].ContextRouting.HistoricalGrants {
		states[grant.Grant.Recipient] = grant.State
	}
	if states["researcher"] != "dispatched" {
		t.Fatalf("v1 grant was not delivered after the upgrade: %v", states)
	}
	if after := upgradeResearcherResult(t, f.control); after.ID != source.ID || after.Hash != source.Hash {
		t.Fatal("upgrade rewrote the v1 result")
	}
}

// upgradeResearcherResult returns the first accepted researcher completion.
func upgradeResearcherResult(t *testing.T, workspace string) team.RunEvent {
	t.Helper()
	store, err := team.OpenEventStoreReadOnly(workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	events, err := store.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Type == string(team.EventTaskCompleted) && event.Actor == "researcher" {
			return event
		}
	}
	t.Fatal("v1 run saved no researcher result")
	return team.RunEvent{}
}
