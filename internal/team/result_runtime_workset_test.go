package team

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const runtimeWorksetSchema = `{"type":"object","properties":{"record":{"$ref":"#/$defs/record"}},"required":["record"],"$defs":{"record":{"type":"object","properties":{"scope":{"type":"string"},"judgment":{"type":"string"}},"required":["scope","judgment"],"additionalProperties":false}},"x-hufu-runtime-inputs":[{"target":"/record/scope","source_kind":"workset_binding","output":"label"}]}`

func runtimeWorksetFixture(t *testing.T) (*Coordinator, *TodoItem, *CompiledResultContract) {
	t.Helper()
	c, children, compiled := runtimeWorksetChildrenFixture(t, 1)
	return c, children[0], compiled
}

func runtimeWorksetChildrenFixture(t *testing.T, count int) (*Coordinator, []*TodoItem, *CompiledResultContract) {
	t.Helper()
	c := newTestCoordinator(t)
	compiled, err := CompileResultContractDocument("workset-result.json", []byte(runtimeWorksetSchema))
	if err != nil {
		t.Fatal(err)
	}
	c.session.ResultContracts = map[string]*CompiledResultContract{compiled.ID: compiled}
	producer := c.taskTracker.TodoList().AddBatch([]TodoSpec{{Agent: "worker", PlanTaskID: "producer"}})[0]
	store, err := NewFileArtifactStore(c.session.Workspace, c.projectDir)
	if err != nil {
		t.Fatal(err)
	}
	var inputs []ArtifactRef
	workset := WorksetManifest{SchemaVersion: WorksetSchemaVersion}
	for i := range count {
		key := fmt.Sprintf("item-%d", i)
		row := WorksetItem{Key: key, Bindings: map[string]string{"label": "frozen-value"}}
		if count > 1 {
			input, err := store.Put(t.Context(), PutArtifactRequest{Kind: "input", Path: key + ".txt", Content: []byte(key), RunID: c.executionRunID, TaskID: producer.ID, Attempt: 1, Agent: producer.Agent})
			if err != nil {
				t.Fatal(err)
			}
			inputs = append(inputs, input.ArtifactRef)
			row.Inputs = []ArtifactRef{input.ArtifactRef}
		}
		workset.Items = append(workset.Items, row)
	}
	data, err := json.Marshal(workset)
	if err != nil {
		t.Fatal(err)
	}
	source, err := store.Put(t.Context(), PutArtifactRequest{Kind: "workset_manifest", Path: "manifest.json", Content: data, RunID: c.executionRunID, TaskID: producer.ID, Attempt: 1, Agent: producer.Agent})
	if err != nil {
		t.Fatal(err)
	}
	result := &TaskResult{TaskID: producer.ID, Agent: producer.Agent, Attempt: 1, Status: TaskResultStatusSuccess, Source: "runtime", Artifacts: append([]ArtifactRef{source.ArtifactRef}, inputs...)}
	c.storeSubmittedTaskResult(producer.ID, result)
	c.taskTracker.TodoList().UpdateStatus(producer.ID, TaskDone, "prepared")
	ref := compiled.ref(true)
	children, err := c.expandFanOutTasks(t.Context(), []TaskDef{{ID: "fanout", Agent: "worker", ResultContract: &ref, FanOut: &FanOutSpec{SourceArtifact: FactRef{TaskID: producer.ID, Artifact: source.ID}, GoalTemplate: "Evaluate {label}"}}})
	if err != nil {
		t.Fatal(err)
	}
	ids := c.taskTracker.TodoList().ReserveIDs(len(children))
	receipts, err := buildWorksetReceipts(children, ids, c.executionRunID)
	if err != nil {
		t.Fatal(err)
	}
	items := make([]*TodoItem, 0, len(children))
	for i, child := range children {
		item := todoItemFromSpec(TodoSpec{Agent: "worker", WorksetBinding: child.WorksetBinding, ResultContract: &ref}, ids[i])
		if i == 0 {
			item.WorksetReceipt = receipts[item.WorksetBinding.WorksetID]
		}
		items = append(items, item)
	}
	c.taskTracker.TodoList().AddReserved(items)
	return c, items, compiled
}

func TestResumePreflightSharesVerifiedWorksetManifest(t *testing.T) {
	t.Parallel()
	c, children, _ := runtimeWorksetChildrenFixture(t, 32)
	store, err := NewEventStore(c.session.Workspace, c.executionRunID, c.session.Config.Name)
	if err != nil {
		t.Fatal(err)
	}
	c.eventStore = store
	ctx := c.withWorksetManifestValidation(t.Context())
	validation := c.worksetManifestValidation(ctx)
	id := children[0].WorksetBinding.WorksetID
	var original *WorksetExpansionReceipt
	for _, child := range children {
		binding, err := c.verifiedResultWorksetBinding(ctx, child.ID)
		if err != nil || !sameCanonicalEvidence(binding, child.WorksetBinding) {
			t.Fatalf("child %s lost its original verified binding: %v", child.ID, err)
		}
		proof := validation.manifests[id]
		if original == nil {
			original = proof.receipt
		}
		if len(validation.manifests) != 1 || len(proof.rows) != len(children) || proof.receipt != original {
			t.Fatal("siblings did not share one complete manifest proof")
		}
	}
}

func TestResumePreflightWorksetProbeHonorsCancellation(t *testing.T) {
	t.Parallel()
	c := newTestCoordinator(t)
	store, err := NewEventStore(c.session.Workspace, c.executionRunID, c.session.Config.Name)
	if err != nil {
		t.Fatal(err)
	}
	c.eventStore = store
	warmed := c.withWorksetManifestValidation(t.Context())
	if c.worksetManifestValidation(warmed) == nil {
		t.Fatal("fixture failed to establish a reusable proof scope")
	}
	for _, name := range []string{"create", "reuse"} {
		t.Run(name, func(t *testing.T) {
			store.lock()
			defer store.release()
			ctx, cancel := context.WithCancel(warmed)
			defer cancel()
			started := make(chan struct{})
			done := make(chan bool, 1)
			go func() {
				close(started)
				if name == "create" {
					ctx = c.withWorksetManifestValidation(ctx)
				}
				done <- c.worksetManifestValidation(ctx) != nil
			}()
			<-started
			cancel()
			select {
			case reusable := <-done:
				if reusable {
					t.Fatal("cancelled validation retained a reusable proof")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("cancelled validation waited on the journal lock")
			}
		})
	}
}

func TestResumePreflightWorksetReuseRejectsChangedEvidence(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"assigned_bytes", "assigned_metadata", "uncached_sibling_bytes", "fresh_sibling_bytes", "changed_head", "substituted_child", "changed_origin", "cancelled", "cycle", "bounded_read"} {
		t.Run(scenario, func(t *testing.T) {
			c, children, _ := runtimeWorksetChildrenFixture(t, 2)
			store, err := NewEventStore(c.session.Workspace, c.executionRunID, c.session.Config.Name)
			if err != nil {
				t.Fatal(err)
			}
			c.eventStore = store
			ctx := c.withWorksetManifestValidation(t.Context())
			if scenario != "uncached_sibling_bytes" {
				if _, err := c.verifiedResultWorksetBinding(ctx, children[0].ID); err != nil {
					t.Fatal(err)
				}
			}
			child := children[1]
			tamper := func(dir, name string) {
				t.Helper()
				path := filepath.Join(c.session.Workspace, logsDir, "artifacts", dir, name)
				if err := os.WriteFile(path, []byte("tampered"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var failureClass error
			inputID := child.WorksetBinding.Inputs[0].ID
			switch scenario {
			case "assigned_bytes":
				tamper("data", inputID)
			case "assigned_metadata":
				tamper("meta", inputID+".json")
			case "uncached_sibling_bytes", "fresh_sibling_bytes", "changed_head":
				tamper("data", inputID)
				child = children[0]
				if scenario == "fresh_sibling_bytes" {
					ctx = c.withWorksetManifestValidation(t.Context())
				}
				if scenario == "changed_head" {
					appendBranchEvent(t, store, RunEvent{Type: "validation_fixture", Actor: "runtime"})
					if c.worksetManifestValidation(ctx) != nil || c.recoveryEvidenceReplay(ctx) != nil {
						t.Fatal("changed journal head retained the earlier source proof")
					}
				}
			case "substituted_child":
				list := c.taskTracker.TodoList()
				list.mu.Lock()
				list.items[2].WorksetBinding.Inputs[0] = children[0].WorksetBinding.Inputs[0]
				list.mu.Unlock()
			case "changed_origin":
				producerID := child.WorksetBinding.SourceArtifact.TaskID
				producer := c.occurrenceController(producerID)
				producer.mu.Lock()
				result := producer.result
				result.Attempt++
				for i := range result.Artifacts {
					result.Artifacts[i].Attempt++
				}
				producer.mu.Unlock()
			case "cancelled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
				failureClass = context.Canceled
			case "cycle":
				ctx = context.WithValue(ctx, worksetSourceVerificationKey{}, &worksetSourceVerification{taskID: child.ID})
			case "bounded_read":
				ctx, _ = WithArtifactReadBudget(ctx, 1)
				failureClass = ErrReadLimit
				if c.worksetManifestValidation(ctx) != nil {
					t.Fatal("bounded check used the admission cache")
				}
			}
			_, err = c.verifiedResultWorksetBinding(ctx, child.ID)
			if err == nil || failureClass != nil && !errors.Is(err, failureClass) {
				t.Fatalf("workset check accepted changed evidence or lost its failure class: %v", err)
			}
		})
	}
}

func TestRuntimeResultInputsBindFrozenWorksetValues(t *testing.T) {
	t.Parallel()
	c, item, compiled := runtimeWorksetFixture(t)
	info := (&submitResultTool{coordinator: c, todoID: item.ID}).Info()
	shape := info.Parameters["structured_payload"].(map[string]any)
	recordShape := shape["properties"].(map[string]any)["record"].(map[string]any)
	if _, visible := recordShape["properties"].(map[string]any)["scope"]; visible {
		t.Fatal("runtime-owned workset field advertised to the model")
	}
	for _, external := range []bool{false, true} {
		for _, override := range []bool{true, false} {
			raw := `{"record":{"judgment":"uncertain"}}`
			if override {
				raw = `{"record":{"scope":"frozen-value","judgment":"uncertain"}}`
			}
			var payload *ResultPayload
			var rejection string
			if external {
				proposal := raw
				request := AttemptRequest{Task: taskDefFromTodoItem(item), resultContractSchema: compiled, resultRuntimeInputs: func(spec *CompiledResultContract) (map[string]any, error) {
					return c.resultRuntimeInputValues(spec, item.ID)
				}}
				var err error
				payload, err = canonicalExternalStructuredPayload(request, &WorkerResultProposal{StructuredPayloadJSON: &proposal}, nil)
				if err != nil {
					rejection = err.Error()
				}
			} else {
				payload, rejection = c.structuredPayloadForSubmission(item.ID, []byte(raw))
			}
			if override {
				if payload != nil || !strings.Contains(rejection, "runtime-owned") {
					t.Fatalf("override accepted external=%t: %s", external, rejection)
				}
				continue
			}
			if rejection != "" {
				t.Fatal(rejection)
			}
			value, err := decodeUniqueJSON(payload.Value)
			if err != nil {
				t.Fatal(err)
			}
			record := value.(map[string]any)["record"].(map[string]any)
			if record["scope"] != "frozen-value" || record["judgment"] != "uncertain" {
				t.Fatal("runtime changed the judgment or binding")
			}
			encoded, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			var restored ResultPayload
			if err := json.Unmarshal(encoded, &restored); err != nil {
				t.Fatal(err)
			}
			if err := c.validateSubmittedEvidenceInputs(t.Context(), item.ID, &restored); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, scenario := range []string{"unbound", "receipt", "binding", "missing_key", "source"} {
		t.Run(scenario, func(t *testing.T) {
			before := c.taskTracker.TodoList().Items()
			items := c.taskTracker.TodoList().Items()
			child := todoItemByID(items, item.ID)
			defer c.taskTracker.TodoList().Restore(before)
			switch scenario {
			case "unbound":
				child.WorksetBinding = nil
			case "receipt":
				child.WorksetReceipt.Children[child.WorksetBinding.ItemKey] = "another-child"
			case "binding":
				child.WorksetBinding.Bindings["label"] = "forged"
			case "missing_key":
				delete(child.WorksetBinding.Bindings, "label")
			case "source":
				child.WorksetBinding.SourceSHA256 = strings.Repeat("a", 64)
			}
			c.taskTracker.TodoList().Restore(items)
			if _, err := c.resultRuntimeInputValues(compiled, item.ID); err == nil {
				t.Fatal("invalid workset source accepted")
			}
		})
	}
}

func TestRuntimeResultInputsResolveWorksetOncePerSubmission(t *testing.T) {
	t.Parallel()
	c := newRecoveredArtifactCoordinator(t)
	child := c.todoItemByID("2")
	single, err := CompileResultContractDocument("single-binding.json", []byte(runtimeWorksetSchema))
	if err != nil {
		t.Fatal(err)
	}
	before := c.eventStore.cacheHitCount
	if _, err := c.resultRuntimeInputValues(single, child.ID); err != nil {
		t.Fatal(err)
	}
	oneBindingReads := c.eventStore.cacheHitCount - before
	before = c.eventStore.cacheHitCount
	document := strings.Replace(runtimeWorksetSchema, `"scope":{"type":"string"}`, `"scope":{"type":"string"},"copy":{"type":"string"}`, 1)
	document = strings.Replace(document, `"output":"label"}]`, `"output":"label"},{"target":"/record/copy","source_kind":"workset_binding","output":"label"}]`, 1)
	compiled, err := CompileResultContractDocument("multiple-bindings.json", []byte(document))
	if err != nil {
		t.Fatal(err)
	}
	values, err := c.resultRuntimeInputValues(compiled, child.ID)
	if reads := c.eventStore.cacheHitCount - before; reads != oneBindingReads {
		t.Fatalf("two scalars required %d event reads, one required %d", reads, oneBindingReads)
	}
	if err != nil || values["/record/scope"] != "frozen-value" || values["/record/copy"] != "frozen-value" {
		t.Fatalf("bindings=%v err=%v", values, err)
	}
	// A later call must revalidate the frozen row, with no cached authority
	// surviving a submission or allowing a mutated consumer binding.
	list := c.taskTracker.TodoList()
	list.mu.Lock()
	for _, item := range list.items {
		if item.ID == child.ID {
			item.WorksetBinding.Bindings["label"] = "changed"
		}
	}
	list.mu.Unlock()
	if _, err := c.resultRuntimeInputValues(compiled, child.ID); err == nil {
		t.Fatal("binding proof was reused across submissions")
	}
}

func TestRuntimeResultInputsRecoveredWorksetValues(t *testing.T) {
	t.Parallel()
	c := newRecoveredArtifactCoordinator(t)
	compiled, err := CompileResultContractDocument("workset-result.json", []byte(runtimeWorksetSchema))
	if err != nil {
		t.Fatal(err)
	}
	ctx := c.withWorksetManifestValidation(t.Context())
	for _, child := range []string{"2", "3"} {
		values, err := c.resultRuntimeInputValuesWithContext(ctx, compiled, child)
		if err != nil || values["/record/scope"] != "frozen-value" {
			t.Fatalf("recovered child %s values=%v err=%v", child, values, err)
		}
	}
	c.executionRunID = "unadmitted-invocation"
	if _, err := c.resultRuntimeInputValuesWithContext(ctx, compiled, "2"); err == nil {
		t.Fatal("unadmitted invocation borrowed a historical workset")
	}
}

func TestRuntimeResultInputsModelLeafUsesCanonicalWorksetOwner(t *testing.T) {
	t.Parallel()
	parent, item, compiled := runtimeWorksetFixture(t)
	leaf := newTestCoordinator(t)
	leaf.modelFanout = &modelFanoutBinding{parent: parent, taskID: item.ID}
	// A model leaf owns only its worker projection; the parent retains the
	// producer and shared expansion receipt, which can be on another child.
	copy := cloneTodoItem(item)
	copy.WorksetReceipt = nil
	leaf.taskTracker.TodoList().Restore([]*TodoItem{copy})
	values, err := leaf.resultRuntimeInputValues(compiled, item.ID)
	if err != nil || values["/record/scope"] != "frozen-value" {
		t.Fatalf("leaf values=%v err=%v", values, err)
	}
}

func TestRuntimeResultInputsWorksetSchemaBoundaries(t *testing.T) {
	t.Parallel()
	for _, change := range []struct{ name, from, to string }{
		{"source_task", `"source_kind":"workset_binding"`, `"source_kind":"workset_binding","source_task":"another-task"`},
		{"missing_binding", `"output":"label"`, `"output":""`},
		{"external_ref", `"$ref":"#/$defs/record"`, `"$ref":"https://invalid.example/record"`},
		{"cyclic_ref", `"$ref":"#/$defs/record"`, `"$ref":"#/properties/record"`},
		{"ref_sibling", `"$ref":"#/$defs/record"`, `"$ref":"#/$defs/record","properties":{"scope":{"type":"number"}}`},
	} {
		t.Run(change.name, func(t *testing.T) {
			if _, err := CompileResultContractDocument("invalid.json", []byte(strings.Replace(runtimeWorksetSchema, change.from, change.to, 1))); err == nil {
				t.Fatal("invalid workset input schema accepted")
			}
		})
	}
	text := strings.Replace(runtimeWorksetSchema, `"required":["record"]`, `"required":["record"],"description":"stable"`, 1)
	compiled, err := CompileResultContractDocument("alias.json", []byte(text))
	if err != nil {
		t.Fatal(err)
	}
	value, err := decodeResultContractJSON(compiled.CanonicalSchema)
	if err != nil {
		t.Fatal(err)
	}
	root := value.(map[string]any)
	root["properties"].(map[string]any)["other"] = map[string]any{"$ref": "#/$defs/record"}
	if err := omitRuntimeResultInputs(root, compiled.runtimeInputs); err != nil {
		t.Fatal(err)
	}
	other, err := runtimeInputSchemaAt(root, "/other/scope")
	if err != nil || other["type"] != "string" {
		t.Fatal("runtime omission erased an unrelated shared-reference field")
	}
}

func TestContractRecoveryRejectsUnavailableWorksetRuntimeInput(t *testing.T) {
	t.Parallel()
	c, source, id := contractCollectionFixture(t, researchCollectionResponse(t, 14), SideEffectNone)
	compiled := c.session.ResultContracts["research.json"]
	value, err := decodeResultContractJSON(compiled.CanonicalSchema)
	if err != nil {
		t.Fatal(err)
	}
	document := value.(map[string]any)
	document["x-hufu-runtime-inputs"] = []any{map[string]any{"target": "/findings", "source_kind": "workset_binding", "output": "missing"}}
	data, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	compiled, err = CompileResultContractDocument(compiled.ID, data)
	if err != nil {
		t.Fatal(err)
	}
	c.session.ResultContracts[compiled.ID] = compiled
	ref := compiled.ref(true)
	c.session.ContractTasks[0].ResultContract = &ref
	before := mustReadEvents(t, c.eventStore)
	if _, err := c.AssessContractRecovery(contractCollectionContext(t, id), source); err == nil || !strings.Contains(err.Error(), "runtime inputs") {
		t.Fatalf("unavailable target binding was not refused in preview: %v", err)
	}
	after := mustReadEvents(t, c.eventStore)
	if len(before) != len(after) {
		t.Fatal("rejected preview published events")
	}
}

func TestResultCollectionRecoveryMissingRuntimePayload(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, body       string
		allowed, corrupt bool
	}{
		{"missing", `{"status":"success","summary":"stored work"}`, true, false},
		{"null", `{"status":"success","summary":"stored work","structured_payload":null}`, true, false},
		{"string_envelope", `{"result":"{\"status\":\"success\"}"}`, true, false},
		{"forged_receipt", `{"status":"success","summary":"stored work","receipt_ids":["invented"]}`, false, false},
		{"changed_binding", `{"status":"success","summary":"stored work"}`, false, true},
		{"malformed_payload", `{"status":"success","summary":"stored work","structured_payload":[]}`, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			c, item, compiled := runtimeWorksetFixture(t)
			if test.corrupt {
				item.WorksetBinding.Bindings["label"] = "changed"
			}
			var checks []ResultCollectionRecoveryCheck
			check := func(code string, err error) bool {
				checks = append(checks, ResultCollectionRecoveryCheck{Code: code, Passed: err == nil})
				return err == nil
			}
			allowed := c.validateRecoveryIndependentClaims(t.Context(), &ResultCollectionCheckpoint{TaskID: item.ID, Attempt: 1}, &resultCollectionWork{Workspace: c.projectDir}, compiled, test.body, check)
			if allowed != test.allowed {
				t.Fatalf("allowed=%t checks=%+v", allowed, checks)
			}
		})
	}
}
