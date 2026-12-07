package team

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kjelly/hufu/internal/agent"
)

const arrayRestorationPayloadSchema = `{
	"type":"object",
	"required":["observations","judgment"],
	"properties":{
		"observations":{"type":"array","items":{
			"type":"object","required":["id","requested"],"additionalProperties":false,
			"properties":{"id":{"type":"string"},"requested":{"type":"array","items":{"type":"string"}}}
		}},
		"judgment":{"type":"integer"}
	},
	"additionalProperties":false
}`

const arrayRestorationPrior = `{"status":"success","summary":"prior","structured_payload":{"observations":[{"id":"adjacent","requested":[]},{"id":"affected","requested":[]}]}}`
const arrayRestorationLatest = `{"status":"success","summary":"current","structured_payload":{"observations":[{"id":"adjacent","requested":[]},{"id":"affected"}],"judgment":9007199254740993}}`
const arrayRestorationPointer = "/structured_payload/observations/1/requested"

type arrayRestorationFixture struct {
	schema string
	prior  string
	latest string
}

var singleArrayRestorationFixture = arrayRestorationFixture{
	schema: arrayRestorationPayloadSchema, prior: arrayRestorationPrior, latest: arrayRestorationLatest,
}

const nestedArrayRestorationPayloadSchema = `{
	"type":"object","required":["gaps"],"additionalProperties":false,
	"properties":{"gaps":{"type":"array","items":{
		"type":"object","required":["kind","requests"],"additionalProperties":false,
		"properties":{
			"kind":{"type":"string"},
			"requests":{"type":"array","items":{
				"type":"object","required":["path","ranges"],"additionalProperties":false,
				"properties":{"path":{"type":"string"},"ranges":{"type":"array","items":{"type":"string"}}}
			}}
		}
	}}}
}`

const nestedArrayRestorationPrior = `{"status":"success","summary":"prior","item":"extra","structured_payload":{"gaps":[{"kind":"first","requests":[{"path":"a","ranges":[]}]},{"kind":"second","requests":[{"path":"b","ranges":[]}]},{"kind":"third","requests":[{"path":"c","ranges":[]},{"path":"d","ranges":[]},{"path":"e","ranges":[]},{"path":"f","ranges":[]}]}]}}`

func nestedArrayRestorationFixture() arrayRestorationFixture {
	latest := strings.NewReplacer(`"summary":"prior"`, `"summary":"current"`, `,"item":"extra"`, "", `,"ranges":[]`, "").Replace(nestedArrayRestorationPrior)
	return arrayRestorationFixture{schema: nestedArrayRestorationPayloadSchema, prior: nestedArrayRestorationPrior, latest: latest}
}

func arrayRestorationFixtureSchema(t *testing.T, payload string) map[string]any {
	t.Helper()
	var schema map[string]any
	raw := `{"type":"object","required":["status","summary","structured_payload"],"properties":{"status":{"type":"string"},"summary":{"type":"string"},"structured_payload":` + payload + `},"additionalProperties":false}`
	if err := json.Unmarshal([]byte(raw), &schema); err != nil {
		t.Fatal(err)
	}
	return schema
}

func TestArrayRestorationVerifiesHistoricalLengthFeedback(t *testing.T) {
	t.Parallel()
	schema := map[string]any{"type": "string", "maxLength": 1}
	prior := `"two"`
	encoded, err := json.Marshal(map[string]any{"claims_schema": schema, "previous_response": prior,
		"format_feedback": collectionFormatFeedback{Issues: []ResultSubmissionIssue{{Code: "invalid_schema", Pointer: "", Expected: []string{"[maxLength]"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	request := frozenCollectionRequest{Prompt: fenceUntrusted("json", string(encoded)), ClaimsSchema: schema}
	if !verifiedArrayRestorationFeedback(request, []byte(prior)) {
		t.Fatal("historical maxLength feedback lost replay eligibility")
	}
}

func TestResultCollectionRestoresRequiredEmptyArrayFromPredecessor(t *testing.T) {
	t.Parallel()
	schema := arrayRestorationFixtureSchema(t, arrayRestorationPayloadSchema)
	for _, tc := range []struct {
		name, prior, latest string
		restores            bool
	}{
		{"missing exact field", arrayRestorationPrior, arrayRestorationLatest, true},
		{"changed owner", arrayRestorationPrior, strings.Replace(arrayRestorationLatest, "affected", "changed", 1), false},
		{"changed sibling", arrayRestorationPrior, strings.Replace(arrayRestorationLatest, "adjacent", "changed", 1), false},
		{"equivalent owners", strings.Replace(arrayRestorationPrior, "adjacent", "affected", 1), strings.Replace(arrayRestorationLatest, "adjacent", "affected", 1), false},
		{"reordered rows", arrayRestorationPrior, strings.Replace(arrayRestorationLatest, `{"id":"adjacent","requested":[]},{"id":"affected"}`, `{"id":"affected"},{"id":"adjacent","requested":[]}`, 1), false},
		{"nonempty predecessor", strings.Replace(arrayRestorationPrior, `"affected","requested":[]`, `"affected","requested":["positive claim"]`, 1), arrayRestorationLatest, false},
		{"predecessor issue in same array", strings.Replace(arrayRestorationPrior, `"adjacent","requested":[]`, `"adjacent"`, 1), arrayRestorationLatest, false},
		{"multiple missing properties", arrayRestorationPrior, strings.Replace(arrayRestorationLatest, `,"judgment":9007199254740993`, "", 1), false},
		{"predecessor was valid", strings.Replace(arrayRestorationPrior, `]}}`, `],"judgment":10}}`, 1), arrayRestorationLatest, false},
		{"existing property cannot be overwritten", arrayRestorationPrior, strings.Replace(arrayRestorationLatest, `"affected"}`, `"affected","requested":null}`, 1), false},
		{"duplicate property", arrayRestorationPrior, strings.Replace(arrayRestorationLatest, `"affected"}`, `"affected","id":"affected"}`, 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claims, pointers, err := deriveCollectionRequiredArrays([]byte(tc.prior), []byte(tc.latest), schema)
			if err != nil || (claims != nil) != tc.restores {
				t.Fatalf("claims=%s, pointers=%v, err=%v", claims, pointers, err)
			}
			if tc.restores {
				expected := strings.Replace(tc.latest, `"affected"}`, `"affected","requested":[]}`, 1)
				want, wantErr := decodeUniqueJSON([]byte(expected))
				got, gotErr := decodeUniqueJSON(claims)
				if !slices.Equal(pointers, []string{arrayRestorationPointer}) || wantErr != nil || gotErr != nil || !sameCanonicalEvidence(want, got) ||
					!strings.Contains(string(claims), `"judgment":9007199254740993`) {
					t.Fatalf("restoration changed other claims or lost number precision: %s at %v", claims, pointers)
				}
			}
		})
	}
}

func TestResultCollectionRestoresNestedEmptyArraysTogether(t *testing.T) {
	t.Parallel()
	fixture := nestedArrayRestorationFixture()
	schema := arrayRestorationFixtureSchema(t, fixture.schema)
	ambiguous := strings.NewReplacer(`"kind":"second"`, `"kind":"first"`, `"path":"b"`, `"path":"a"`)
	for _, tc := range []struct {
		name, prior, latest string
		restores            bool
	}{
		{"all six fields", fixture.prior, fixture.latest, true},
		{"unrelated schema issue", fixture.prior, strings.Replace(fixture.latest, `"summary":"current"`, `"summary":"current","item":"extra"`, 1), false},
		{"nonempty prior array", strings.Replace(fixture.prior, `"path":"e","ranges":[]`, `"path":"e","ranges":["observation"]`, 1), fixture.latest, false},
		{"present null array", fixture.prior, strings.Replace(fixture.latest, `"path":"e"`, `"path":"e","ranges":null`, 1), false},
		{"changed containing row", fixture.prior, strings.Replace(fixture.latest, `"kind":"first"`, `"kind":"changed"`, 1), false},
		{"reordered containing rows", fixture.prior, strings.Replace(fixture.latest,
			`{"kind":"first","requests":[{"path":"a"}]},{"kind":"second","requests":[{"path":"b"}]}`,
			`{"kind":"second","requests":[{"path":"b"}]},{"kind":"first","requests":[{"path":"a"}]}`, 1), false},
		{"ambiguous containing rows", ambiguous.Replace(fixture.prior), ambiguous.Replace(fixture.latest), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claims, pointers, err := deriveCollectionRequiredArrays([]byte(tc.prior), []byte(tc.latest), schema)
			if err != nil || (claims != nil) != tc.restores {
				t.Fatalf("restored=%t pointers=%v err=%v", claims != nil, pointers, err)
			}
			if tc.restores {
				want := strings.NewReplacer(`"summary":"prior"`, `"summary":"current"`, `,"item":"extra"`, "").Replace(tc.prior)
				expected, wantErr := decodeUniqueJSON([]byte(want))
				actual, gotErr := decodeUniqueJSON(claims)
				if len(pointers) != 6 || wantErr != nil || gotErr != nil || !sameCanonicalEvidence(expected, actual) {
					t.Fatalf("restoration changed the reported claims at %v", pointers)
				}
			}
		})
	}
}

func TestResultCollectionRestorationValidatesSavedPointerSets(t *testing.T) {
	t.Parallel()
	const singleton = "/record/gaps/0/ranges"
	for _, tc := range []struct {
		name    string
		version int
		pointer string
		set     []string
		valid   bool
	}{
		{"revision 20 singleton", 20, singleton, nil, true},
		{"revision 20 batch", 20, "", []string{"/a", "/b"}, false},
		{"revision 21 singleton", 21, singleton, nil, true},
		{"revision 21 batch", 21, "", []string{"/a", "/b"}, true},
		{"mixed representations", 21, singleton, []string{"/a", "/b"}, false},
		{"singleton in batch form", 21, "", []string{"/a"}, false},
		{"duplicate pointer", 21, "", []string{"/a", "/a"}, false},
		{"unsorted", 21, "", []string{"/b", "/a"}, false},
		{"overlap", 21, "", []string{"/a", "/a-1", "/a/b"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proof := ResultCollectionArrayRestoration{Pointer: tc.pointer, Pointers: tc.set}
			if proof.validPointers(tc.version) != tc.valid {
				t.Fatalf("revision %d pointer proof=%+v", tc.version, proof)
			}
		})
	}
}

func exhaustedArrayRestorationFixture(t *testing.T, fixture arrayRestorationFixture, schemaChange bool) (*Coordinator, string, *ResultCollectionCheckpoint) {
	t.Helper()
	compiled, err := CompileResultContractDocument("restoration.json", []byte(fixture.schema))
	if err != nil {
		t.Fatal(err)
	}
	c, item, ctx, receipt := resultCollectionTaskFixture(t, "http://127.0.0.1:1/v1", false, func(spec *TodoSpec) {
		spec.ResultContract = new(compiled.ref(true))
		spec.VerifySpec = &VerificationSpec{Type: VerifyTaskResultAssert, TaskResultAssertions: []TaskResultAssertion{
			{Pointer: "/summary", Op: "equals", Value: "current"},
		}}
	}, func(c *Coordinator) {
		c.session.ResultContracts = map[string]*CompiledResultContract{compiled.ID: compiled}
	})
	return exhaustArrayRestorationResponses(t, c, item, ctx, receipt, fixture, schemaChange, RepairFailureInvalidSchema)
}

func exhaustArrayRestorationResponses(t *testing.T, c *Coordinator, item *TodoItem, ctx context.Context, receipt ExecutionReceipt, fixture arrayRestorationFixture, schemaChange bool, terminalReason RepairFailureReason) (*Coordinator, string, *ResultCollectionCheckpoint) {
	t.Helper()
	cp, err := c.beginResultCollection(ctx, item.ID, receipt, "complete work report")
	if err != nil {
		t.Fatal(err)
	}
	for _, turn := range []struct{ id, body string }{
		{"original-collection", fixture.prior},
		{"original-correction", fixture.latest},
	} {
		schema := arrayRestorationFixtureSchema(t, fixture.schema)
		if schemaChange && turn.id == "original-correction" {
			schema["description"] = "changed in the second turn"
		}
		prompt := "sealed request"
		if turn.id == "original-correction" {
			issues, truncated, err := resultSubmissionIssuesForSchema(fixture.prior, schema)
			if err != nil || truncated {
				t.Fatalf("cannot build fixture feedback: %v", err)
			}
			data, err := json.Marshal(map[string]any{
				"claims_schema": schema, "previous_response": fixture.prior,
				"format_feedback": collectionFormatFeedback{Issues: issues},
			})
			if err != nil {
				t.Fatal(err)
			}
			prompt += "\n" + fenceUntrusted("json", string(data))
		}
		model := cp.ExecutionTarget.Model
		request, err := json.Marshal(frozenCollectionRequest{
			Version: resultCollectionVersion, Model: model, Generation: agent.GenerationParams{Model: model},
			InvocationID: turn.id, Prompt: prompt, ManifestFingerprint: "sealed-manifest",
			ClaimsSchema: schema,
		})
		if err != nil {
			t.Fatal(err)
		}
		cp, err = c.reserveResultCollection(ctx, cp, turn.id, request)
		if err == nil {
			cp, err = c.recordCollectionResponse(ctx, cp, []byte(turn.body))
		}
		if err != nil {
			t.Fatal(err)
		}
		correction := turn.id == "original-correction"
		if terminalReason == RepairFailureSource {
			want := RepairFailureInvalidSchema
			if correction {
				want = RepairFailureSource
			}
			if _, err := c.prepareCollectionClaims(ctx, cp); localResultRejectionReason(err) != want {
				t.Fatalf("turn %s rejection=%v, want %s", turn.id, err, want)
			}
		}
		if !correction || terminalReason == RepairFailureInvalidSchema {
			cp, err = c.recordCollectionFormatFailure(ctx, cp)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	cp, err = c.blockResultCollection(ctx, cp, terminalReason)
	if err != nil {
		t.Fatal(err)
	}
	c.recordCollectionStopReceipt(item.ID, &resultCollectionFailure{Reason: terminalReason, Checkpoint: cp})
	c.PersistFailureWithClassAndStatusAndOutput(item.Agent, item.Goal, item.ID, "collection blocked", NeedsHuman, FailureProtocol, TaskBlocked, "")
	return reopenRecoveryCoordinator(t, c), item.ID, cp
}

func TestResultCollectionRestorationUsesSealedHistoryAndReplays(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		schemaChange bool
	}{
		{"unchanged contract", false},
		{"different request schema", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, id, blocked := exhaustedArrayRestorationFixture(t, singleArrayRestorationFixture, tc.schemaChange)
			before := mustReadEvents(t, c.EventStore())
			a, err := c.AssessResultCollectionRecovery(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			if !sameCanonicalEvidence(mustReadEvents(t, c.EventStore()), before) {
				t.Fatal("preview changed the journal")
			}
			if tc.schemaChange {
				if a.Disposition != RecoveryBlocked || a.ArrayRestoration != nil || a.AdditionalTurns != 0 {
					t.Fatalf("schema change was admitted: %+v", a)
				}
				return
			}
			proof := a.ArrayRestoration
			if err := validateRecoveryAssessment(a); err != nil || a.Disposition != RecoveryCommitLocal || proof == nil ||
				proof.Pointer != arrayRestorationPointer || a.ContinuesWorkflow || a.TurnsUsed != 2 || a.AdditionalTurns != 0 {
				t.Fatalf("recovery assessment=%+v, err=%v", a, err)
			}
			c.executionRunID = "local-result-restoration"
			repair := context.WithValue(WithResultOnlyRepair(t.Context(), id), localCollectionCommitOnlyKey{}, true)
			if err := c.authorizeOperatorResultRepair(repair); err != nil {
				t.Fatal(err)
			}
			c = reopenRecoveryCoordinator(t, c)
			c.executionRunID = "local-result-restoration"
			assertLegacySingleArrayGrantReplays(t, mustReadEvents(t, c.EventStore()), id)
			foreign := mustReadEvents(t, c.EventStore())
			for i := range foreign {
				if foreign[i].ID == proof.PredecessorEventID {
					foreign[i].RunID = "unrelated-run"
				}
			}
			if err := validateCollectionRecoveryReplay(foreign); err == nil {
				t.Fatal("replay accepted a predecessor outside the correction's canonical run")
			}
			granted := currentResultCollection(c.todoItemByID(id))
			if granted.State != ResultCollectionPrepared || granted.Prepared == nil || *granted.Prepared != proof.Prepared ||
				*granted.Request != *blocked.Request || *granted.Response != *blocked.Response || granted.Work != blocked.Work {
				t.Fatalf("restored history changed prior evidence: %+v", granted)
			}
			worker := scriptWorker(textTurn("must never run"))
			c.workerAgentOverride = worker
			if _, err := c.executeTask(WithSessionResume(t.Context()), taskDefFromTodoItem(c.todoItemByID(id)), id); err != nil {
				t.Fatal(err)
			}
			done := c.todoItemByID(id)
			finished := currentResultCollection(done)
			if worker.Calls() != 0 || done.Status != TaskDone || finished.State != ResultCollectionCommitted ||
				finished.TurnsUsed != 2 || finished.TurnLimit != 2 || done.TypedResult == nil || done.TypedResult.Summary != "current" ||
				!isVerifySuccess(done.VerifyResult) || done.VerifyResult.Spec == nil || done.VerifyResult.Spec.Type != VerifyTaskResultAssert {
				t.Fatalf("result-only continuation replayed work or lost the current result: %+v", done)
			}
			replayed, err := ReplayTodoList(mustReadEvents(t, c.EventStore()))
			if err != nil {
				t.Fatal(err)
			}
			at := slices.IndexFunc(replayed, func(item *TodoItem) bool { return item.ID == id })
			if at < 0 || !sameCanonicalEvidence(replayed[at].TypedResult, done.TypedResult) {
				t.Fatal("accepted result changed on replay")
			}
		})
	}
}

func assertLegacySingleArrayGrantReplays(t *testing.T, events []RunEvent, taskID string) {
	t.Helper()
	for i := range events {
		if events[i].TaskID != taskID || events[i].Type != string(EventTaskProtocolIncomplete) {
			continue
		}
		var payload map[string]jsontext.Value
		var grant ResultRepairGrant
		var receipt ExecutionReceipt
		if err := json.Unmarshal(events[i].Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(payload["result_repair_grant"], &grant, collectionDurationFormat); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(payload["execution_receipt"], &receipt, collectionDurationFormat); err != nil {
			t.Fatal(err)
		}
		grant.Recovery.ValidatorRevision = resultRecoveryArrayRestorationRevision
		fingerprint, err := recoveryAssessmentFingerprint(grant.Recovery)
		if err != nil {
			t.Fatal(err)
		}
		grant.Recovery.Fingerprint = fingerprint
		receipt.RepairProvenance.OperatorGrants[0] = grant
		payload["result_repair_grant"], err = json.Marshal(grant, collectionDurationFormat)
		if err != nil {
			t.Fatal(err)
		}
		payload["execution_receipt"], err = json.Marshal(receipt, collectionDurationFormat)
		if err != nil {
			t.Fatal(err)
		}
		events[i].Payload, err = json.Marshal(payload, json.Deterministic(true))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ReplayTodoList(events); err != nil {
			t.Fatalf("stored revision 20 singleton did not replay: %v", err)
		}
		return
	}
	t.Fatal("test did not write a local repair grant")
}

func TestResultCollectionRestorationReplaysAtomicNestedGrant(t *testing.T) {
	t.Parallel()
	c, id, original := exhaustedArrayRestorationFixture(t, nestedArrayRestorationFixture(), false)
	plan, err := c.AssessResultCollectionRecovery(t.Context(), id)
	if err != nil || validateRecoveryAssessment(plan) != nil || plan.Disposition != RecoveryCommitLocal ||
		plan.ArrayRestoration == nil || plan.ArrayRestoration.Pointer != "" || len(plan.ArrayRestoration.Pointers) != 6 ||
		plan.TurnsUsed != 2 || plan.AdditionalTurns != 0 || plan.ContinuesWorkflow {
		t.Fatalf("nested atomic recovery plan=%+v error=%v", plan, err)
	}
	copy := cloneRecoveryAssessment(plan)
	copy.ArrayRestoration.Pointers[0] = "/different"
	if plan.ArrayRestoration.Pointers[0] == "/different" {
		t.Fatal("cloned proof shares its ordered pointers")
	}
	repair := context.WithValue(WithSessionResume(WithResultOnlyRepair(t.Context(), id)), localCollectionCommitOnlyKey{}, true)
	c.executionRunID = "local-nested-grant"
	if err := c.authorizeOperatorResultRepair(repair); err != nil {
		t.Fatal(err)
	}
	c = reopenRecoveryCoordinator(t, c)
	c.executionRunID = "local-nested-resume"
	worker := scriptWorker(textTurn("must never run"))
	c.workerAgentOverride = worker
	if _, err := c.ResumeInterruptedTasks(repair); err != nil {
		t.Fatal(err)
	}
	done := c.todoItemByID(id)
	committed := currentResultCollection(done)
	if done.Status != TaskDone || !isVerifySuccess(done.VerifyResult) || worker.Calls() != 0 ||
		committed.State != ResultCollectionCommitted || committed.TurnsUsed != original.TurnsUsed || committed.TurnLimit != original.TurnLimit ||
		committed.Work != original.Work || !sameCollectionResponse(committed, original) ||
		len(collectionRepairGrants(done.ExecutionReceipt)) != 1 || *committed.Prepared != plan.ArrayRestoration.Prepared {
		t.Fatalf("nested restoration changed work or budget: %+v", done)
	}
}

const worksetArrayRestorationSchema = `{
	"type":"object","required":["record"],"additionalProperties":false,
	"properties":{"record":{
		"type":"object","required":["assignments","judgment","kind"],"additionalProperties":false,
		"properties":{
			"assignments":{"type":"array","items":{"type":"object","required":["id"],"properties":{"id":{"type":"string"}}}},
			"judgment":{"type":"boolean"},
			"kind":{"const":"review"}
		}
	}},
	"x-hufu-runtime-inputs":[{"target":"/record/kind","source_kind":"const"}],
	"x-hufu-workset-inputs":{"items_pointer":"/record/assignments","item_id_pointer":"/id","binding":"assigned_ids"}
}`

const worksetArrayRestorationPrior = `{"status":"success","summary":"prior","item":"extra","structured_payload":{"record":{"judgment":false,"assignments":[]}}}`
const worksetArrayRestorationLatest = `{"status":"success","summary":"current","structured_payload":{"record":{"judgment":true}}}`
const worksetArrayRestorationPointer = "/structured_payload/record/assignments"

func TestResultCollectionRestoresOnlyMissingRequiredWorksetArray(t *testing.T) {
	t.Parallel()
	schema := arrayRestorationFixtureSchema(t, worksetArrayRestorationModelSchema(t))
	for _, tc := range []struct {
		name, prior, latest, pointer string
		restores                     bool
	}{
		{"sole missing field despite changed judgment", worksetArrayRestorationPrior, worksetArrayRestorationLatest, worksetArrayRestorationPointer, true},
		{"another schema issue", worksetArrayRestorationPrior, strings.Replace(worksetArrayRestorationLatest, `"judgment":true`, `"judgment":null`, 1), worksetArrayRestorationPointer, false},
		{"present null", worksetArrayRestorationPrior, strings.Replace(worksetArrayRestorationLatest, `"judgment":true`, `"judgment":true,"assignments":null`, 1), worksetArrayRestorationPointer, false},
		{"present empty", worksetArrayRestorationPrior, strings.Replace(worksetArrayRestorationLatest, `"judgment":true`, `"judgment":true,"assignments":[]`, 1), worksetArrayRestorationPointer, false},
		{"prior omitted", strings.Replace(worksetArrayRestorationPrior, `,"assignments":[]`, "", 1), worksetArrayRestorationLatest, worksetArrayRestorationPointer, false},
		{"prior had positive claims", strings.Replace(worksetArrayRestorationPrior, `"assignments":[]`, `"assignments":[{"id":"assigned"}]`, 1), worksetArrayRestorationLatest, worksetArrayRestorationPointer, false},
		{"different workset path", worksetArrayRestorationPrior, worksetArrayRestorationLatest, "/structured_payload/record/judgment", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claims, err := restoreMissingWorksetArray([]byte(tc.prior), []byte(tc.latest), schema, tc.pointer)
			if err != nil || (claims != nil) != tc.restores {
				t.Fatalf("restored=%t, err=%v", claims != nil, err)
			}
			if tc.restores {
				want := `{"status":"success","summary":"current","structured_payload":{"record":{"judgment":true,"assignments":[]}}}`
				got, err := decodeUniqueJSON(claims)
				expected, _ := decodeUniqueJSON([]byte(want))
				if err != nil || !sameCanonicalEvidence(got, expected) {
					t.Fatalf("restoration changed other claims: %s", claims)
				}
			}
		})
	}
}

func worksetArrayRestorationModelSchema(t *testing.T) string {
	t.Helper()
	compiled, err := CompileResultContractDocument("assignment.json", []byte(worksetArrayRestorationSchema))
	if err != nil {
		t.Fatal(err)
	}
	schema, err := json.Marshal(visibleResultPayloadSchema(compiled.ref(true), compiled, false))
	if err != nil {
		t.Fatal(err)
	}
	return string(schema)
}

func exhaustedWorksetArrayRestorationFixture(t *testing.T, ids, prior string) (*Coordinator, string, *ResultCollectionCheckpoint, *RunInputSnapshot) {
	t.Helper()
	c, item, ctx, receipt, snapshot := worksetArrayCollectionFixture(t, ids)
	fixture := arrayRestorationFixture{schema: worksetArrayRestorationModelSchema(t), prior: prior, latest: worksetArrayRestorationLatest}
	c, id, checkpoint := exhaustArrayRestorationResponses(t, c, item, ctx, receipt, fixture, false, RepairFailureSource)
	return c, id, checkpoint, snapshot
}

func worksetArrayCollectionFixture(t *testing.T, ids string) (*Coordinator, *TodoItem, context.Context, ExecutionReceipt, *RunInputSnapshot) {
	t.Helper()
	compiled, err := CompileResultContractDocument("assignment.json", []byte(worksetArrayRestorationSchema))
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := ResolveRunInputSnapshot(nil, nil, "run-test", "inv-test", "test")
	if err != nil {
		t.Fatal(err)
	}
	var binding *WorksetBinding
	c, item, ctx, receipt := resultCollectionIdentityFixture(t, "http://127.0.0.1:1/v1", false, "", func(spec *TodoSpec) {
		spec.ResultContract = new(compiled.ref(true))
		spec.RunInputSnapshotID, spec.RunInputSnapshotHash = snapshot.ID, snapshot.SnapshotHash
		spec.WorksetBinding = binding
		spec.VerifySpec = &VerificationSpec{Type: VerifyTaskResultAssert, TaskResultAssertions: []TaskResultAssertion{
			{Pointer: "/structured_payload/value/record/judgment", Op: "equals", Value: true},
			{Pointer: "/structured_payload/value/record/kind", Op: "equals", Value: "review"},
		}}
	}, func(c *Coordinator, spec *TodoSpec, childIDs []string) {
		receipts, err := buildWorksetReceipts([]TaskDef{{WorksetBinding: binding}}, childIDs, c.executionRunID)
		if err != nil {
			t.Fatal(err)
		}
		spec.WorksetReceipt = receipts[binding.WorksetID]
	}, func(c *Coordinator) {
		c.session.ResultContracts = map[string]*CompiledResultContract{compiled.ID: compiled}
		c.SetSessionData(&SessionData{RunInputSnapshots: []RunInputSnapshot{*snapshot}, ActiveRunInputSnapshotID: snapshot.ID})
		binding = collectionFrozenPathProducer(t, c, snapshot, new(ArtifactRef), nil, "", map[string]string{"assigned_ids": ids})
	})
	receipt.RunInputSnapshotID, receipt.RunInputSnapshotHash = snapshot.ID, snapshot.SnapshotHash
	return c, item, ctx, receipt, snapshot
}

func TestResultCollectionWorksetArrayRestorationReplaysSourceProof(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, assigned, prior string
		restores              bool
	}{
		{"sealed empty binding", `[]`, worksetArrayRestorationPrior, true},
		{"assigned positive IDs", `["assigned"]`, strings.Replace(worksetArrayRestorationPrior, `"assignments":[]`, `"assignments":[{"id":"assigned"}]`, 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, id, original, snapshot := exhaustedWorksetArrayRestorationFixture(t, tc.assigned, tc.prior)
			repair := WithSessionResume(WithResultOnlyRepair(t.Context(), id))
			if original.LastRejectedTurn != 1 || original.FailureReason != RepairFailureSource || c.ResultRepairRequiresLocalCommit(repair) != tc.restores {
				t.Fatalf("unexpected recovery classification: %+v", original)
			}
			plan, err := c.AssessResultCollectionRecovery(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.restores {
				if plan.Disposition != RecoveryBlocked || plan.ArrayRestoration != nil || plan.AdditionalTurns != 0 {
					t.Fatalf("admitted invalid workset claims: %+v", plan)
				}
				return
			}
			proof := plan.ArrayRestoration
			if validateRecoveryAssessment(plan) != nil || plan.Disposition != RecoveryCommitLocal || proof == nil ||
				proof.Pointer != worksetArrayRestorationPointer || proof.WorksetBinding != "assigned_ids" || !proof.matchesWorksetBinding(c.todoItemByID(id).WorksetBinding) ||
				plan.TurnsUsed != 2 || plan.AdditionalTurns != 0 || plan.ContinuesWorkflow {
				t.Fatalf("workset repair plan=%+v", plan)
			}
			c.executionRunID = "workset-array-grant"
			repair = c.withLocalCollectionCommit(repair)
			selectWorksetRestorationInputs(t, c, repair, snapshot)
			if err := c.authorizeOperatorResultRepair(repair); err != nil {
				t.Fatal(err)
			}
			assertWorksetRestorationRejectsChangedReplay(t, c, id, proof)
			c = reopenRecoveryCoordinator(t, c)
			c.executionRunID = "workset-array-resume"
			selectWorksetRestorationInputs(t, c, repair, snapshot)
			assertWorksetRestorationRechecksSource(t, c, id, repair)
			worker := scriptWorker(textTurn("must never run"))
			c.workerAgentOverride = worker
			if _, err := c.ResumeInterruptedTasks(repair); err != nil {
				t.Fatal(err)
			}
			done := c.todoItemByID(id)
			committed := currentResultCollection(done)
			if done.Status != TaskDone || !isVerifySuccess(done.VerifyResult) || worker.Calls() != 0 || committed.State != ResultCollectionCommitted ||
				committed.TurnsUsed != original.TurnsUsed || committed.TurnLimit != original.TurnLimit || committed.Work != original.Work ||
				!sameCollectionResponse(committed, original) || *committed.Prepared != proof.Prepared {
				t.Fatalf("workset restoration changed sealed work or budget: %+v", done)
			}
			if _, err := ReplayTodoList(mustReadEvents(t, c.EventStore())); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func selectWorksetRestorationInputs(t *testing.T, c *Coordinator, repair context.Context, snapshot *RunInputSnapshot) {
	t.Helper()
	c.SetSessionData(&SessionData{RunInputSnapshots: []RunInputSnapshot{*snapshot}, ActiveRunInputSnapshotID: snapshot.ID})
	if err := c.resolveRunInputsForInvocation(repair, ""); err != nil {
		t.Fatal(err)
	}
}

func assertWorksetRestorationRechecksSource(t *testing.T, c *Coordinator, id string, repair context.Context) {
	t.Helper()
	item := c.todoItemByID(id)
	store, err := NewFileArtifactStore(c.session.Workspace, c.projectDir)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(store.root, "data", item.WorksetBinding.SourceArtifactID)
	missing := path + ".held"
	if err := os.Rename(path, missing); err != nil {
		t.Fatal(err)
	}
	admissionErr := c.validateResumeRepairSources(repair, id)
	if err := os.Rename(missing, path); err != nil {
		t.Fatal(err)
	}
	if admissionErr == nil {
		t.Fatal("pending restoration admitted with its frozen workset manifest missing")
	}
	if err := c.validateResumeRepairSources(repair, id); err != nil {
		t.Fatalf("pending restoration rejected with the intact frozen workset: %v", err)
	}
}

func assertWorksetRestorationRejectsChangedReplay(t *testing.T, c *Coordinator, id string, proof *ResultCollectionArrayRestoration) {
	t.Helper()
	for _, tc := range []struct{ eventType, field string }{
		{string(EventTaskProtocolIncomplete), "workset_binding"},
		{string(EventTaskBlocked), "workset_binding"},
		{string(EventTaskResultCollectionCheckpointed), "execution_receipt"},
	} {
		events := mustReadEvents(t, c.EventStore())
		changed := false
		for i, event := range events {
			if event.TaskID != id || event.Type != tc.eventType || tc.field == "execution_receipt" && event.ID != proof.ResponseEventID {
				continue
			}
			var payload map[string]jsontext.Value
			if err := json.Unmarshal(event.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			if tc.field == "workset_binding" {
				binding := cloneWorksetBinding(c.todoItemByID(id).WorksetBinding)
				binding.Bindings[proof.WorksetBinding] = `["foreign"]`
				payload[tc.field] = mustProjectionJSON(t, binding)
			} else {
				checkpoint, err := decodeResultCollectionEvent(event)
				if err != nil {
					t.Fatal(err)
				}
				ref := checkpoint.Receipt.ResultCollection.Response
				ref.SHA256 = strings.Repeat("f", 64)
				ref.ArtifactID = "sha256-" + ref.SHA256
				payload[tc.field] = mustProjectionJSON(t, checkpoint.Receipt)
			}
			events[i].Payload = mustProjectionJSON(t, payload)
			changed = true
			break
		}
		if !changed || validateCollectionRecoveryReplay(events) == nil {
			t.Fatalf("replay allowed a changed %s at the proof boundary", tc.field)
		}
	}
}

type cancellationOnCollectionCommit struct {
	EventJournal
	cancel context.CancelFunc
}

func (j cancellationOnCollectionCommit) Append(ctx context.Context, event RunEvent) (RunEvent, error) {
	if event.Type == string(EventTaskResultCollectionCheckpointed) {
		j.cancel()
	}
	return j.EventJournal.Append(ctx, event)
}

func TestResultCollectionRestorationContinuesOnlyWithIntactPreparedClaims(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		damaged bool
	}{
		{"cancelled before commit", false},
		{"damaged prepared claims", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, id, _ := exhaustedArrayRestorationFixture(t, singleArrayRestorationFixture, false)
			repair := context.WithValue(WithSessionResume(WithResultOnlyRepair(t.Context(), id)), localCollectionCommitOnlyKey{}, true)
			c.executionRunID = "local-result-grant"
			if err := c.authorizeOperatorResultRepair(repair); err != nil {
				t.Fatal(err)
			}
			c = reopenRecoveryCoordinator(t, c)
			c.executionRunID = "local-result-retry"
			item := c.todoItemByID(id)
			prepared := currentResultCollection(item)
			worker := scriptWorker(textTurn("must never run"))
			c.workerAgentOverride = worker
			if tc.damaged {
				path := filepath.Join(c.artifactStoreRootPath(), logsDir, "artifacts", "data", prepared.Prepared.ArtifactID)
				if err := os.WriteFile(path, []byte("corrupt fixture claims"), 0o600); err != nil {
					t.Fatal(err)
				}
				if _, err := c.ResumeInterruptedTasks(repair); err == nil {
					t.Fatal("continuation accepted damaged claims")
				}
				if current := c.todoItemByID(id); current.Status != TaskProtocolIncomplete || worker.Calls() != 0 {
					t.Fatal("refused continuation changed the task or replayed work")
				}
				return
			}
			cancelled, stop := context.WithCancel(repair)
			defer stop()
			journal := c.EventJournal()
			c.SetEventJournal(cancellationOnCollectionCommit{EventJournal: journal, cancel: stop})
			_, err := c.ResumeInterruptedTasks(cancelled)
			if err == nil || !errors.Is(context.Cause(cancelled), context.Canceled) {
				t.Fatalf("fixture did not reach its cancellation boundary: %v", err)
			}
			c.SetEventJournal(journal)
			if current := c.todoItemByID(id); current.Status != TaskProtocolIncomplete || !HasPendingLocalResultRestoration(current) {
				t.Fatalf("cancellation lost the resumable grant: %s", current.Status)
			}
			c = reopenRecoveryCoordinator(t, c)
			c.executionRunID = "local-result-after-cancellation"
			c.workerAgentOverride = worker
			if _, err := c.ResumeInterruptedTasks(repair); err != nil {
				t.Fatal(err)
			}
			done := c.todoItemByID(id)
			if done.Status != TaskDone || worker.Calls() != 0 || len(collectionRepairGrants(done.ExecutionReceipt)) != 1 ||
				currentResultCollection(done).TurnsUsed != prepared.TurnsUsed {
				t.Fatal("continuation replayed work or renewed the original grant")
			}
		})
	}
}
