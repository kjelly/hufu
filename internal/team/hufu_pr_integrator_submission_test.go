package team

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"charm.land/fantasy"
)

// assertPRIntegratorCounterEvidenceGuidance checks the system message sent to
// the integrator's provider. Whitespace is folded so Markdown can be rewrapped.
func assertPRIntegratorCounterEvidenceGuidance(t *testing.T, messages []byte) {
	t.Helper()
	var sent []struct {
		Role    string `json:"role"`
		Content any    `json:"content"`
	}
	if err := json.Unmarshal(messages, &sent); err != nil {
		t.Errorf("decode integrator messages: %v", err)
		return
	}
	var system strings.Builder
	for _, message := range sent {
		if text, ok := message.Content.(string); ok && message.Role == "system" {
			system.WriteString(text + "\n")
		}
	}
	guidance := strings.Join(strings.Fields(system.String()), " ")
	for _, want := range []string{
		"must contain exactly one observed discovery key from this task",
		"Aim for at most 300 characters in each `counter_evidence[].summary`.",
		"The hard limit is 400 characters per entry",
		"Keep the reason the candidate is wrong and the conditions under which that holds.",
		"Put positions in `locations` and the artifact key in `evidence`",
	} {
		if !strings.Contains(guidance, want) {
			t.Errorf("integrator request omitted %q", want)
		}
	}
}

// TestHufuPRIntegratorCounterEvidenceSummaryLimit submits two otherwise valid
// entries. Only the hard limit rejects, and the issue names the long entry.
func TestHufuPRIntegratorCounterEvidenceSummaryLimit(t *testing.T) {
	t.Parallel()
	schema, err := os.ReadFile(filepath.Join(hufuPRTeamDir(t), "schemas", "integration-v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name        string
		lengths     []int
		wantPointer string
	}{
		{"above the target", []int{300, 352}, ""},
		{"at the hard limit", []int{400, 352}, ""},
		{"first entry over the hard limit", []int{401, 352}, "/structured_payload/counter_evidence/0/summary"},
		{"second entry over the hard limit", []int{352, 401}, "/structured_payload/counter_evidence/1/summary"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := artifactKeysFixtureForSchema(t, string(schema))
			f.readSource(t)
			var entries []map[string]any
			for i, length := range tc.lengths {
				entries = append(entries, map[string]any{
					"candidate": []string{"2/0", "3/1"}[i],
					"summary":   strings.Repeat("字", length),
					"locations": []map[string]any{{"path": "source.go", "side": "new", "line": i + 1}},
					"evidence":  []string{f.key},
				})
			}
			input, err := json.Marshal(map[string]any{"status": "success", "summary": "Compared the claims.",
				"structured_payload": map[string]any{"report": "The guard contradicts both claims.",
					"findings": []any{}, "requests": []any{}, "limitations": []any{}, "counter_evidence": entries}})
			if err != nil {
				t.Fatal(err)
			}
			tool := &submitResultTool{coordinator: f.c, todoID: f.item.ID}
			response, err := tool.Run(f.ctx, fantasy.ToolCall{Name: submitResultToolName, Input: string(input)})
			if err != nil {
				t.Fatal(err)
			}
			result := f.c.GetTaskResult(f.item.ID)
			if tc.wantPointer == "" {
				if response.IsError || result == nil || result.StructuredPayload == nil {
					t.Fatalf("submission was rejected: %s", response.Content)
				}
				var stored struct {
					CounterEvidence []struct {
						Summary string `json:"summary"`
					} `json:"counter_evidence"`
				}
				if err := json.Unmarshal(result.StructuredPayload.Value, &stored); err != nil {
					t.Fatal(err)
				}
				var lengths []int
				for _, entry := range stored.CounterEvidence {
					lengths = append(lengths, len([]rune(entry.Summary)))
				}
				if !slices.Equal(lengths, tc.lengths) {
					t.Fatalf("stored summary lengths = %v, want %v", lengths, tc.lengths)
				}
				return
			}
			if !response.IsError || result != nil {
				t.Fatalf("submission was accepted: %s", response.Content)
			}
			candidate := f.c.todoItemByID(f.item.ID).ResultCandidate
			if candidate == nil || len(candidate.Issues) != 1 ||
				candidate.Issues[0].Code != "max_length" || candidate.Issues[0].Pointer != tc.wantPointer {
				t.Fatalf("rejection candidate = %+v, want one max_length issue at %s (%s)", candidate, tc.wantPointer, response.Content)
			}
		})
	}
}

var (
	promptJSONBlock   = regexp.MustCompile("(?s)```json\n(.*?)\n```")
	issuedEvidenceKey = regexp.MustCompile("(?m)^" + evidenceKeyPrefix + "[0-9a-f]{12}")
)

type prCounterEvidence struct {
	Candidate string           `json:"candidate"`
	Summary   string           `json:"summary"`
	Locations []map[string]any `json:"locations"`
	Evidence  []string         `json:"evidence"`
}

// prCounterEvidenceExample extracts the only submit_result example in the
// integrator prompt that carries counter evidence, and its single entry.
func prCounterEvidenceExample(prompt string) (map[string]any, prCounterEvidence, error) {
	var found map[string]any
	var entry prCounterEvidence
	for _, block := range promptJSONBlock.FindAllStringSubmatch(prompt, -1) {
		var call map[string]any
		var typed struct {
			Payload struct {
				CounterEvidence []prCounterEvidence `json:"counter_evidence"`
			} `json:"structured_payload"`
		}
		if err := json.Unmarshal([]byte(block[1]), &call); err != nil {
			return nil, entry, fmt.Errorf("decode integrator example: %w", err)
		}
		if err := json.Unmarshal([]byte(block[1]), &typed); err != nil {
			return nil, entry, fmt.Errorf("decode integrator counter evidence: %w", err)
		}
		if len(typed.Payload.CounterEvidence) == 0 {
			continue
		}
		if found != nil || len(typed.Payload.CounterEvidence) != 1 {
			return nil, entry, fmt.Errorf("integrator prompt needs one example with one counter-evidence entry")
		}
		found, entry = call, typed.Payload.CounterEvidence[0]
	}
	if found == nil {
		return nil, entry, fmt.Errorf("integrator prompt has no counter-evidence example")
	}
	return found, entry, nil
}

// checkPRIntegratorSubmissionContract validates every prompt example and the
// report limit against the submit_result schema advertised for item.
func checkPRIntegratorSubmissionContract(c *Coordinator, item *TodoItem, info fantasy.ToolInfo) error {
	prompt := c.session.Agents["integrator"].System
	examples := promptJSONBlock.FindAllStringSubmatch(prompt, -1)
	if len(examples) != 2 {
		return fmt.Errorf("integrator prompt has %d examples, want 2", len(examples))
	}
	for _, block := range examples {
		if err := validateToolArguments(block[1], info); err != nil {
			return fmt.Errorf("integrator example violates %s submission contract: %w", item.ContractID, err)
		}
		misplaced := strings.Replace(block[1], `"structured_payload": {`, `"findings": [], "structured_payload": {`, 1)
		if validateToolArguments(misplaced, info) == nil {
			return fmt.Errorf("%s accepted findings outside structured_payload", item.ContractID)
		}
	}
	contract := c.session.ResultContracts["schemas/integration-v1.json"]
	checkReport := func(size int) error {
		raw := fmt.Sprintf(`{"report":"%s","findings":[],"limitations":[]}`, strings.Repeat("x", size))
		return contract.ValidateStructuredPayload([]byte(raw))
	}
	if !strings.Contains(prompt, "4000 characters") || checkReport(4000) != nil || checkReport(4815) == nil {
		return fmt.Errorf("%s must advertise and enforce the integration report limit", item.ContractID)
	}
	return nil
}

// prCounterEvidenceTarget is the secondary reviewer's "Cleanup error", which
// the scripted verifier confirms despite the integrator's opinion.
func prCounterEvidenceTarget(c *Coordinator) string {
	for _, item := range c.taskTracker.TodoList().Items() {
		if item.ContractID == "analyze-pr" && item.ExecutionTarget.String() == "ollama/secondary" {
			return item.ID + "/2"
		}
	}
	return ""
}

// prCounterEvidencePayload fills the prompt example with the candidate, source
// location and evidence key available to the running integration task.
func prCounterEvidencePayload(c *Coordinator, artifactText string) (map[string]any, error) {
	call, entry, err := prCounterEvidenceExample(c.session.Agents["integrator"].System)
	if err != nil {
		return nil, err
	}
	entry.Candidate = prCounterEvidenceTarget(c)
	if !strings.Contains(artifactText, fmt.Sprintf(`"id":%q`, entry.Candidate)) {
		return nil, fmt.Errorf("claims omitted candidate %q", entry.Candidate)
	}
	// The first read is Inputs[0]. Its output starts a line with the issued key.
	key := issuedEvidenceKey.FindString(artifactText)
	if key == "" {
		return nil, fmt.Errorf("integration read did not issue an evidence key")
	}
	entry.Locations = []map[string]any{{"path": "source.go", "side": "new", "match": "preserve()"}}
	entry.Evidence = []string{key}
	payload, ok := call["structured_payload"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("integrator example has no structured_payload")
	}
	payload["counter_evidence"] = []prCounterEvidence{entry}
	return payload, nil
}

// assertPRCounterEvidenceHandoff checks that the verifier's artifacts carry the
// example's opinion on its candidate only, with the pinned source attached.
func assertPRCounterEvidenceHandoff(t *testing.T, c *Coordinator) {
	t.Helper()
	_, example, err := prCounterEvidenceExample(c.session.Agents["integrator"].System)
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewFileArtifactStore(c.session.Workspace, c.projectDir)
	if err != nil {
		t.Fatal(err)
	}
	var integration *TodoItem
	var delivered []string
	items := c.taskTracker.TodoList().Items()
	for _, item := range items {
		if item.ContractID == "integrate-pr" {
			integration = item
		}
	}
	for _, item := range items {
		if item.ContractID != "verify-findings" {
			continue
		}
		for _, ref := range item.WorksetBinding.Inputs {
			reader, err := store.Open(t.Context(), ref.ID)
			if err != nil {
				t.Fatal(err)
			}
			var finding struct {
				Candidate struct {
					ID string `json:"id"`
				} `json:"candidate"`
				CounterEvidence []struct {
					Opinion  string   `json:"integration_opinion"`
					Evidence []string `json:"evidence"`
					Excerpts []struct {
						Text string `json:"text"`
						Gap  string `json:"gap"`
					} `json:"excerpts"`
				} `json:"counter_evidence"`
			}
			err = json.NewDecoder(reader).Decode(&finding)
			_ = reader.Close()
			if err != nil {
				t.Fatal(err)
			}
			for _, got := range finding.CounterEvidence {
				delivered = append(delivered, finding.Candidate.ID)
				if got.Opinion != example.Summary || !slices.Equal(got.Evidence, []string{integration.WorksetBinding.Inputs[0].ID}) ||
					len(got.Excerpts) != 1 || got.Excerpts[0].Gap != "" || !strings.Contains(got.Excerpts[0].Text, "preserve()") {
					t.Errorf("counter evidence delivered to the verifier = %+v", got)
				}
			}
		}
	}
	if want := []string{prCounterEvidenceTarget(c)}; !slices.Equal(delivered, want) {
		t.Errorf("counter evidence reached candidates %v, want %v", delivered, want)
	}
}

// TestHufuPRIntegratorCounterEvidenceExample submits the prompt example with
// different evidence keys. Only a key issued by a read in this task is accepted.
func TestHufuPRIntegratorCounterEvidenceExample(t *testing.T) {
	t.Parallel()
	session, err := LoadTeam(hufuPRTeamDir(t), nil, nil, DefaultProviderRegistry)
	if err != nil {
		t.Fatal(err)
	}
	prompt := session.Agents["integrator"].System
	schema := string(session.ResultContracts["schemas/integration-v1.json"].CanonicalSchema)
	call, entry, err := prCounterEvidenceExample(prompt)
	if err != nil {
		t.Fatal(err)
	}
	if keys := slices.Sorted(maps.Keys(call)); !slices.Equal(keys, []string{"status", "structured_payload", "summary"}) {
		t.Errorf("example outer keys = %v", keys)
	}
	if length := len([]rune(entry.Summary)); length == 0 || length > 300 {
		t.Errorf("example summary has %d characters, want 1 to 300", length)
	}
	if entry.Candidate == "" || len(entry.Locations) < 1 || len(entry.Locations) > 2 || len(entry.Evidence) != 1 {
		t.Errorf("example entry is incomplete: %+v", entry)
	}
	if !strings.Contains(prompt, "Never submit these example values.") {
		t.Error("prompt does not tell the integrator to replace the example values")
	}

	for _, tc := range []struct {
		name   string
		key    func(t *testing.T, f *artifactKeysFixture) string
		accept bool
	}{
		{"key read in this task", func(_ *testing.T, f *artifactKeysFixture) string { return f.key }, true},
		{"stored artifact that was not read", func(t *testing.T, f *artifactKeysFixture) string {
			store, err := NewFileArtifactStore(f.c.session.Workspace, f.c.projectDir)
			if err != nil {
				t.Fatal(err)
			}
			other, err := store.Put(t.Context(), PutArtifactRequest{Kind: "test", Path: "other.txt", Content: []byte("other source\n"), TaskID: "producer"})
			if err != nil {
				t.Fatal(err)
			}
			return other.ID
		}, false},
		{"example key left unchanged", func(*testing.T, *artifactKeysFixture) string { return entry.Evidence[0] }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := artifactKeysFixtureForSchema(t, schema)
			f.readSource(t)
			submitted := entry
			submitted.Evidence = []string{tc.key(t, f)}
			example, _, err := prCounterEvidenceExample(prompt)
			if err != nil {
				t.Fatal(err)
			}
			example["structured_payload"].(map[string]any)["counter_evidence"] = []prCounterEvidence{submitted}
			input, err := json.Marshal(example)
			if err != nil {
				t.Fatal(err)
			}
			tool := &submitResultTool{coordinator: f.c, todoID: f.item.ID}
			response, err := tool.Run(f.ctx, fantasy.ToolCall{Name: submitResultToolName, Input: string(input)})
			if err != nil {
				t.Fatal(err)
			}
			result := f.c.GetTaskResult(f.item.ID)
			if !tc.accept {
				if !response.IsError || result != nil || !strings.Contains(response.Content, "/structured_payload/counter_evidence/0/evidence/0: evidence_reference_unknown") {
					t.Fatalf("unread evidence key was not rejected: %s", response.Content)
				}
				return
			}
			if response.IsError || result == nil || result.StructuredPayload == nil {
				t.Fatalf("example was rejected: %s", response.Content)
			}
			var stored struct {
				CounterEvidence []prCounterEvidence `json:"counter_evidence"`
			}
			if err := json.Unmarshal(result.StructuredPayload.Value, &stored); err != nil {
				t.Fatal(err)
			}
			if len(stored.CounterEvidence) != 1 || stored.CounterEvidence[0].Summary != entry.Summary ||
				!slices.Equal(stored.CounterEvidence[0].Evidence, []string{f.ref.ID}) {
				t.Fatalf("stored counter evidence = %+v", stored.CounterEvidence)
			}
		})
	}
}

func TestHufuPRIntegratorRepairsCounterEvidenceCitation(t *testing.T) {
	for _, stop := range []bool{false, true} {
		t.Run(fmt.Sprintf("unresolved=%t", stop), func(t *testing.T) {
			testPRCitationRepair(t, stop)
		})
	}
}

func testPRCitationRepair(t *testing.T, stop bool) {
	const path = "/structured_payload/counter_evidence/0/evidence"
	w := startCondenseWorkflow(t)
	w.dispatchUntilIntegration(t)
	parts := w.acceptedParts(t)
	w.repairPrompt = "exactly one observed"
	w.integrate = func(_ *TodoItem, read string) (map[string]any, string, error) {
		payload, err := prCounterEvidencePayload(w.c, read)
		if err != nil {
			return nil, "", err
		}
		entry := &payload["counter_evidence"].([]prCounterEvidence)[0]
		key := entry.Evidence[0]
		entry.Evidence = []string{key, key}
		w.edits = fmt.Sprintf(`{"edits":[{"operation":"replace","path":%q,"value":[%q]}]}`, path, key)
		if stop {
			w.edits = fmt.Sprintf(`{"edits":[{"operation":"replace","path":%q,"value":[]}]}`, path)
		}
		return payload, "success", nil
	}
	err := w.dispatch("integrate-pr")
	if stop {
		item := w.item("integrate-pr")
		if err == nil || item.Status != TaskBlocked || item.ResultCandidate == nil || item.ResultCandidate.Version != 1 ||
			item.ResultCandidate.Prepared || !strings.Contains(candidateReviewHint(item), path) || !maps.Equal(parts, w.acceptedParts(t)) || w.counts() != [4]int32{2, 1, 1, 0} {
			t.Fatalf("unresolved evidence: status=%s, candidate=%+v, calls=%v, err=%v", item.Status, item.ResultCandidate, w.counts(), err)
		}
		original, err := resolveJSONPointer(candidateArguments(t, w.c, item.ResultCandidate), path)
		keys, ok := original.([]any)
		if err != nil || !ok || len(keys) != 2 || keys[0] != keys[1] {
			t.Fatalf("lost original references: %v (%v)", original, err)
		}
		w.assertNoDownstream(t)
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if len(w.requests) != 1 || !strings.Contains(w.requests[0], path) || !strings.Contains(w.requests[0], "preserve()") {
		t.Fatal("missing repair context")
	}
	w.restart(t)
	w.finish(t)
	assertPRCounterEvidenceHandoff(t, w.c)
	calls := githubCalls(t, w.logPath)
	w.restart(t)
	assertVerifierPlanReplay(t, w)
	assertPRCounterEvidenceHandoff(t, w.c)
	if !maps.Equal(parts, w.acceptedParts(t)) || w.counts() != [4]int32{2, 1, 1, 0} || calls != githubCalls(t, w.logPath) {
		t.Fatalf("changed or repeated accepted work: %v", w.counts())
	}
}
