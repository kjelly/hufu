package team

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func resumeEvidenceFixture(t *testing.T, includeInputEvent bool) (*Coordinator, *RunInputSnapshot) {
	t.Helper()
	return resumeEvidenceTasks(t, includeInputEvent, "6")
}

func resumeEvidenceTasks(t *testing.T, includeInputEvent bool, ids ...string) (*Coordinator, *RunInputSnapshot) {
	t.Helper()
	c, id, _ := toolEvidenceRepairFixture(t)
	base := todoByID(t, c, id)
	c.session.RunInputDefinitions = []RunInputDefinition{{Name: "count", Schema: RunInputSchema{Type: "integer"}, Required: true}}
	snapshot, err := ResolveRunInputSnapshot(c.session.RunInputDefinitions,
		[]RunInputAssignment{{Name: "count", RawValue: []byte("3"), Source: RunInputSourceCLI}}, c.executionRunID, "request", c.session.Config.Name)
	if err != nil {
		t.Fatal(err)
	}
	var audits []*TodoItem
	for _, taskID := range ids {
		audit := cloneTodoItem(base)
		audit.ID = taskID
		audit.Goal = audit.Desc
		audit.Phase, audit.ContractID = PhaseAudit, "review"
		audit.EvidenceFrom = []string{"4", "5"}
		c.taskTracker.TodoList().Restore([]*TodoItem{audit})
		audit = interruptedToolEvidenceFixture(t, c, audit.ID, taskDefFromTodoItem(audit), 2)
		audit.Status = TaskBlocked
		audit.Output = ""
		audit.RunInputSnapshotID, audit.RunInputSnapshotHash = snapshot.ID, snapshot.SnapshotHash
		audit.FailureEvent = &FailureEventPayload{TaskID: audit.ID, FailureClass: FailureProtocol, RetryDisposition: NeedsHuman}
		audit.ExecutionReceipt.RunInputSnapshotID, audit.ExecutionReceipt.RunInputSnapshotHash = snapshot.ID, snapshot.SnapshotHash
		audit.ExecutionReceipt.RepairProvenance = &RepairProvenance{Attempted: true, RepairAttempts: 2, FailureReason: RepairFailureNoToolCall,
			History: []RepairAttemptProvenance{{Attempt: 1, FailureReason: RepairFailureNoToolCall}, {Attempt: 2, FailureReason: RepairFailureNoToolCall}}}
		audit.ExecutionReceipt.ExitCode = new(1)
		audit.ExecutionReceipts = []ExecutionReceipt{cloneExecutionReceipt(audit.ExecutionReceipt)}
		audits = append(audits, audit)
	}
	audit := audits[0]
	items := []*TodoItem{}
	for _, sourceID := range audit.EvidenceFrom {
		transcript, err := newTaskTranscriptForAttempt(c.session.Workspace, sourceID, c.executionRunID, 1, "worker")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = transcript.Close() })
		if err := transcript.RecordToolCall("source-"+sourceID, "view", `{"file_path":"document-a"}`); err != nil {
			t.Fatal(err)
		}
		if err := transcript.RecordToolResult("source-"+sourceID, "view", `{"text":"the exact words in a document"}`, false); err != nil {
			t.Fatal(err)
		}
		ref, err := sealVerbatimTaskTranscript(transcript)
		if err != nil {
			t.Fatal(err)
		}
		payload, err := validateStructuredResultPayload(c.session.ResultContracts[audit.ResultContract.ID], *audit.ResultContract, []byte(evidenceTestPayload), transcript.evidenceRecords())
		if err != nil {
			t.Fatal(err)
		}
		receipt := &ExecutionReceipt{RunID: c.executionRunID, TaskID: sourceID, ProducerID: "worker", Attempt: 1, ExitCode: new(0), TranscriptRef: ref.ID,
			RunInputSnapshotID: snapshot.ID, RunInputSnapshotHash: snapshot.SnapshotHash, ResultContractID: audit.ResultContract.ID,
			ResultContractSHA256: audit.ResultContract.SchemaSHA256, ResultPayloadSHA256: payload.SHA256, ResultValidation: ResultValidationValid}
		items = append(items, &TodoItem{ID: sourceID, Agent: "worker", Status: TaskDone, ResultContract: audit.ResultContract.clone(),
			RunInputSnapshotID: snapshot.ID, RunInputSnapshotHash: snapshot.SnapshotHash, ExecutionReceipt: receipt, ExecutionReceipts: []ExecutionReceipt{*receipt},
			TypedResult: &TaskResult{Attempt: 1, TaskID: sourceID, Agent: "worker", Source: "submitted", Status: TaskResultStatusSuccess, Summary: "accepted original facts", StructuredPayload: payload}})
	}
	if len(ids) > 1 {
		items[0].VerifyResult = &VerificationResult{ExitCode: 0}
		old := &TodoItem{ID: "3", RunInputSnapshotID: snapshot.ID, RunInputSnapshotHash: snapshot.SnapshotHash, Agent: "worker", Status: TaskBlocked, ResultContract: audit.ResultContract.clone(),
			FailureEvent: &FailureEventPayload{TaskID: "3", FailureClass: FailureProtocol, RetryDisposition: NeedsHuman},
			Resolution:   &TaskResolution{Status: "superseded", ResolvedBy: "4"}}
		items = append(items, old)
		if err := ValidateResolution(old.Resolution, old.ID, items, snapshot.RunID); err != nil {
			t.Fatal(err)
		}
	}
	items = append(items, audits...)
	session := NewSession()
	session.Tasks, session.RunInputSnapshots, session.ActiveRunInputSnapshotID = items, []RunInputSnapshot{*snapshot}, snapshot.ID
	c.SetSessionData(session)
	c.executionRunID = "operator-repair-run"
	store, err := NewEventStore(c.session.Workspace, c.executionRunID, "resume")
	if err != nil {
		t.Fatal(err)
	}
	c.eventStore = store
	store.SetBranchID("main")
	c.SetEventJournal(eventStoreJournal{store: store})
	if err := SaveSessionTree(c.session.Workspace, NewSessionTree()); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if includeInputEvent {
		if err := store.Append(RunEvent{Type: string(EventRunInputsResolved), RunID: snapshot.RunID, Payload: raw}); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.selectRecoveryRunInputSnapshot(snapshot); err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if err := store.Append(RunEvent{Type: string(EventTaskCreated), TaskID: item.ID, RunID: c.executionRunID, Actor: item.Agent, Payload: mustProjectionJSON(t, item)}); err != nil {
			t.Fatal(err)
		}
	}
	c.saveCheckpoint()
	return c, snapshot
}

func TestOperatorResultRepairReusesCompletedSourcesAndOriginalObservations(t *testing.T) {
	t.Parallel()
	c, _ := resumeEvidenceFixture(t, true)
	worker := scriptWorker(scriptedTurn{err: errors.New("worker must not be replayed")})
	c.workerAgentOverride = worker
	repair := scriptWorker(submitEvidenceRepairTurn(t, c, "6"))
	c.repairAgentOverride = repair
	before := c.taskTracker.TodoList().Items()
	original := readStoredArtifact(t, c.session.Workspace, before[2].ExecutionReceipt.TranscriptRef)
	ctx := WithResultOnlyRepair(WithSessionResume(withTestProtocolRepairInvocationContext(t.Context())), "6")
	if err := c.validateResumeSources(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.authorizeOperatorResultRepair(ctx); err != nil {
		t.Fatal(err)
	}
	granted := todoByID(t, c, "6")
	if taskProtocolRepairAttemptLimit(granted) != 4 || len(granted.ExecutionReceipt.RepairProvenance.History) != 2 {
		t.Fatal("operator authorization erased history or failed to bound additional turns")
	}
	if _, err := c.resumeProtocolIncompleteTask(ctx, taskDefFromTodoItem(granted), granted); err != nil {
		t.Fatal(err)
	}
	if worker.Calls() != 0 || repair.Calls() != 1 {
		t.Fatalf("worker calls=%d repair calls=%d", worker.Calls(), repair.Calls())
	}
	for _, want := range []string{"the exact words in a document", before[0].TypedResult.StructuredPayload.SHA256, before[1].TypedResult.StructuredPayload.SHA256} {
		if !strings.Contains(repair.Prompt(t, 1), want) {
			t.Fatalf("repair lost original accepted evidence %q", want)
		}
	}
	for i, id := range []string{"4", "5"} {
		if !sameCanonicalEvidence(before[i], todoByID(t, c, id)) {
			t.Fatalf("completed source %s changed during repair", id)
		}
	}
	after := todoByID(t, c, "6")
	if after.Status != TaskDone || after.ExecutionReceipt.RunID != before[2].ExecutionReceipt.RunID ||
		after.ExecutionReceipt.TranscriptRef != before[2].ExecutionReceipt.TranscriptRef ||
		!bytes.Equal(original, readStoredArtifact(t, c.session.Workspace, after.ExecutionReceipt.TranscriptRef)) {
		t.Fatal("result-only repair changed the original execution identity or transcript")
	}
	events, err := c.eventStore.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := ReplayTodoList(events)
	if err != nil || len(replayed) != 3 || !sameCanonicalEvidence(after.ExecutionReceipt.RepairProvenance, replayed[2].ExecutionReceipt.RepairProvenance) {
		t.Fatalf("canonical replay lost operator grant or prior repairs: %v", err)
	}
}

func TestResultCollectionRecoveryGrantDiagnostics(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"proof", "source", "head", "budget", "cancelled"} {
		t.Run(scenario, func(t *testing.T) {
			c, id, cp := blockedRecoveryFixture(t, `{"status":"success","summary":"private original claim"}`, true, RepairFailureSource)
			c.executionRunID = "operator-diagnostics"
			a, err := c.AssessResultCollectionRecovery(t.Context(), id)
			if err != nil || validateRecoveryAssessment(a) != nil {
				t.Fatalf("assessment: %v", err)
			}
			grant := &ResultRepairGrant{RunID: c.executionRunID, BranchID: c.activeBranchID(), AfterAttempts: a.TurnsUsed, AdditionalAttempts: a.AdditionalTurns, TranscriptRef: a.TranscriptRef, Recovery: a}
			want, sentinel := "assessment proof", errResultCollectionStale
			ctx := t.Context()
			switch scenario {
			case "proof":
				grant.Recovery.Fingerprint = "invalid"
			case "source":
				want, sentinel = "work_sources_policy", errResultCollectionBlocked
				if err := os.WriteFile(filepath.Join(c.session.Workspace, logsDir, "artifacts", "data", cp.Work.ArtifactID), []byte("forged"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "head":
				want = "assessment changed"
				if _, err := c.EventJournal().Append(t.Context(), RunEvent{Type: runStallEventType, Actor: "operator", Payload: []byte(`{}`)}); err != nil {
					t.Fatal(err)
				}
			case "cancelled":
				want, sentinel = ErrInvocationStalled.Error(), ErrInvocationStalled
				var cancel context.CancelCauseFunc
				ctx, cancel = context.WithCancelCause(ctx)
				cancel(ErrInvocationStalled)
			case "budget":
				want = "budget or transcript changed"
				grant.AdditionalAttempts++
			}
			err = c.CommitTaskTransition(ctx, id, TaskBlocked, TaskProtocolIncomplete, "repair", "", map[string]any{"result_repair_grant": grant})
			if !errors.Is(err, sentinel) || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "private original claim") {
				t.Fatalf("grant diagnostic: %v", err)
			}
			if c.todoItemByID(id).Status != TaskBlocked || len(collectionRepairGrants(c.todoItemByID(id).ExecutionReceipt)) != 0 {
				t.Fatal("failed grant changed task authority")
			}
		})
	}
}

func TestResumeEvidencePreflightRejectsChangedSourcesBeforeRepair(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"missing_evidence", "changed_payload", "changed_inputs", "missing_inputs_event", "wrong_team", "changed_contract", "wrong_task"} {
		t.Run(mode, func(t *testing.T) {
			c, _ := resumeEvidenceFixture(t, mode != "missing_inputs_event")
			items := c.taskTracker.TodoList().Items()
			switch mode {
			case "missing_evidence":
				store := mustArtifactStore(t, c.session.Workspace)
				if err := os.Remove(filepath.Join(store.root, "data", items[0].ExecutionReceipt.TranscriptRef)); err != nil {
					t.Fatal(err)
				}
			case "changed_payload":
				items[0].TypedResult.StructuredPayload.SHA256 = strings.Repeat("0", 64)
			case "changed_inputs":
				items[0].RunInputSnapshotHash = "changed"
			case "changed_contract":
				c.session.ResultContracts[items[0].ResultContract.ID].SchemaSHA256 = "changed"
			case "wrong_team":
				c.session.Config.Name = "other"
			}
			c.taskTracker.TodoList().Restore(items)
			ctx := WithResultOnlyRepair(WithSessionResume(t.Context()), "6")
			if mode == "wrong_task" {
				ctx = WithResultOnlyRepair(ctx, "missing")
			}
			before, err := c.eventStore.ReadEvents()
			if err != nil {
				t.Fatal(err)
			}
			if err := c.validateResumeSources(ctx); err == nil || !strings.Contains(err.Error(), "available recovery branches") {
				t.Fatalf("invalid recovery accepted without sources diagnostic: %v", err)
			}
			after, err := c.eventStore.ReadEvents()
			if err != nil || len(before) != len(after) {
				t.Fatal("preflight refusal dispatched work or changed canonical evidence")
			}
		})
	}
}

func TestOperatorResultRepairExhaustionDoesNotGrantOrReplayAutomatically(t *testing.T) {
	t.Parallel()
	c, _ := resumeEvidenceFixture(t, true)
	worker := scriptWorker(scriptedTurn{err: errors.New("worker replay forbidden")})
	c.workerAgentOverride = worker
	repair := scriptWorker(textTurn("report ready"))
	c.repairAgentOverride = repair
	ctx := WithResultOnlyRepair(withTestProtocolRepairInvocationContext(t.Context()), "6")
	if err := c.authorizeOperatorResultRepair(ctx); err != nil {
		t.Fatal(err)
	}
	item := todoByID(t, c, "6")
	if _, err := c.resumeProtocolIncompleteTask(ctx, taskDefFromTodoItem(item), item); err == nil {
		t.Fatal("missing submissions accepted")
	}
	item = todoByID(t, c, "6")
	if repair.Calls() != 2 || worker.Calls() != 0 || item.Status != TaskBlocked || len(item.ExecutionReceipt.RepairProvenance.History) != 4 {
		t.Fatal("operator cycle was not bounded or lost old repair history")
	}
	if err := c.authorizeOperatorResultRepair(ctx); err == nil {
		t.Fatal("same invocation granted itself more submission turns")
	}
	if _, err := c.resumeProtocolIncompleteTask(ctx, taskDefFromTodoItem(item), item); err == nil || repair.Calls() != 2 || worker.Calls() != 0 {
		t.Fatal("exhausted repair replayed a model or worker")
	}
	if n, err := c.ResumeInterruptedTasks(WithSessionResume(t.Context())); err != nil || n != 0 || repair.Calls() != 2 {
		t.Fatalf("ordinary resume silently granted another cycle: n=%d err=%v", n, err)
	}
}

func TestResumePreflightDirectRepair(t *testing.T) {
	t.Parallel()
	for _, ids := range [][]string{{"6"}, {"7", "6"}} {
		t.Run(strings.Join(ids, "_"), func(t *testing.T) { checkDirectRepair(t, ids) })
	}
}

func checkDirectRepair(t *testing.T, ids []string) {
	t.Helper()
	c, _ := resumeEvidenceTasks(t, true, ids...)
	c.session.Config.Workflow.Phases = []string{"prepare", "audit", "verify"}
	c.session.Config.Policies.AllowPhaseSkip = true
	c.session.ContractTasks = []TaskDef{{ID: "prepare", Agent: "worker", Phase: PhasePrepare}, {ID: "review", Agent: "worker", Phase: PhaseAudit}, {ID: "verify", Agent: "worker", Phase: PhaseVerify}}
	var err error
	c.phaseWorkflow, err = newRuntimeWorkflow(c.session)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.phaseWorkflow.restore(PhaseFailed, map[Phase]PhaseResult{PhasePrepare: {Status: PhaseStatusSuccess}, PhaseAudit: {Status: PhaseStatusBlocked, Errors: []ExecutionError{{Phase: PhaseAudit, Component: "worker", Source: "worker", Category: "TASK_BLOCKED"}}}}, "", NewRetryState()); err != nil {
		t.Fatal(err)
	}
	preview, err := NewDryRunCoordinator(DryRunCoordinatorParams{Session: c.session, DefaultProviderURL: "http://127.0.0.1:1/v1", MaxConcurrent: 1})
	if err != nil {
		t.Fatal(err)
	}
	c.providerManager, c.projectDir, c.maxConcurrent = preview.providerManager, preview.projectDir, preview.maxConcurrent
	if err := c.prepareRecoveryValidation(nil); err != nil {
		t.Fatal(err)
	}
	if err := c.FreezeExecutionPolicyAtStartup(); err != nil {
		t.Fatal(err)
	}
	c.saveCheckpoint()
	t.Run("primary decision", func(t *testing.T) {
		state := c.collectionWorkflowSnapshot()
		primary, err := ProjectPrimaryDecisionOccurrence(universalDecisionLifecycleEvents(t)[2])
		if err != nil {
			t.Fatal(err)
		}
		primary.Status = TaskInProgress
		state.Tasks = append(state.Tasks, primary)
		if _, err := c.directRepairPhase(state, "6"); err != nil {
			t.Fatal(err)
		}
	})
	if len(ids) > 1 {
		state := c.collectionWorkflowSnapshot()
		todoItemByID(state.Tasks, "4").VerifyResult = &VerificationResult{ExitCode: 1}
		if _, err := c.directRepairPhase(state, "6"); err == nil {
			t.Fatal("accepted invalid replacement")
		}
	}
	for _, change := range []string{"other_task", "unrelated_failure", "uncertain_effect"} {
		t.Run(change, func(t *testing.T) {
			state := c.collectionWorkflowSnapshot()
			switch change {
			case "other_task":
				state.Tasks = append(state.Tasks, &TodoItem{ID: "other", Status: TaskBlocked})
			case "unrelated_failure":
				state.PhaseResults[PhaseAudit] = PhaseResult{Status: PhaseStatusFailure}
			case "uncertain_effect":
				todoItemByID(state.Tasks, "6").RecoveryState = RecoveryStateUnknown
			}
			if _, err := c.directRepairPhase(state, "6"); err == nil {
				t.Fatal("unrelated or uncertain workflow admitted")
			}
		})
	}
	for index, id := range ids {
		source, err := ReadResumeSource(c.session.Workspace, "main", "")
		if err != nil {
			t.Fatal(err)
		}
		before := source.eventHead
		a, err := preview.AssessResumeResultCollection(t.Context(), source, id)
		if err != nil {
			t.Fatal(err)
		}
		if a.Disposition != "repair_submission" || a.AdditionalTurns != 2 || a.AcceptedTasks == nil || *a.AcceptedTasks != 2+index || a.ContinuesWorkflow != (index == len(ids)-1) {
			t.Fatalf("preview=%+v", a)
		}
		after, err := ReadResumeSource(c.session.Workspace, "main", "")
		if err != nil || after.eventHead != before || preview.eventStore != nil {
			t.Fatalf("preview modified source: %v", err)
		}

		ctx := WithResultOnlyRepair(withTestProtocolRepairInvocationContext(t.Context()), id)
		if err := c.admitFailedWorkflowResultRepair(ctx); err != nil {
			t.Fatal(err)
		}
		if err := c.authorizeOperatorResultRepair(ctx); err != nil {
			t.Fatal(err)
		}
		c.repairAgentOverride = scriptWorker(submitEvidenceRepairTurn(t, c, id))
		item := todoByID(t, c, id)
		if _, err := c.resumeProtocolIncompleteTask(ctx, taskDefFromTodoItem(item), item); err != nil {
			t.Fatalf("%v: %s", err, todoByID(t, c, id).ExecutionReceipt.RepairProvenance.Error)
		}
		c = reopenCollectedWorkflowCoordinator(t, c)
		events, err := c.readActiveLineageEvents(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(events) <= len(source.lineage) || !sameCanonicalEvidence(events[:len(source.lineage)], source.lineage) {
			t.Fatal("repair changed original history")
		}
		original := todoItemByID(source.Session.Tasks, id).ExecutionReceipt
		accepted := todoByID(t, c, id).ExecutionReceipt
		if original.ExitCode == nil || *original.ExitCode != 1 || !accepted.Succeeded() || original.TranscriptRef != accepted.TranscriptRef {
			t.Fatal("lost failed receipt or accepted result")
		}

		if index < len(ids)-1 {
			if err := c.reconcileCollectedWorkflow(ctx); err != nil || c.phaseWorkflow.State() != PhaseFailed || todoByID(t, c, ids[index+1]).Status != TaskBlocked {
				t.Fatalf("partial repair reopened workflow or changed sibling: %v", err)
			}
			c.executionRunID = c.eventStore.runID
		}
	}
	ctx := t.Context()
	proof, err := c.completedCollectionWorkflowProof(ctx)
	if err != nil || proof == nil {
		t.Fatalf("missing durable completion proof: %v", err)
	}
	if len(ids) > 1 {
		events, err := c.readActiveLineageEvents(ctx)
		if err != nil {
			t.Fatal(err)
		}
		replayed, err := ReplayTodoList(events)
		if err != nil {
			t.Fatal(err)
		}
		heads, err := collectionFailureJournalHeads(events, c.activeBranchID())
		if err != nil {
			t.Fatal(err)
		}
		current := c.collectionWorkflowSnapshot()
		for _, e := range events {
			if e.TaskID == ids[1] {
				delete(heads, e.ID)
			}
		}
		if incomplete, err := c.completedDirectWorkflowProof(ctx, current, events, replayed, heads); incomplete != nil || !errors.Is(err, errResultCollectionStale) {
			t.Fatalf("missing sibling proof: %+v %v", incomplete, err)
		}
	}
	if err := c.reconcileCollectedWorkflow(ctx); err != nil || c.phaseWorkflow.State() != PhaseAudit {
		t.Fatalf("failure still active: %v", err)
	}

	if err := c.phaseWorkflow.observe(c.taskTracker.TodoList().Items()); err != nil || c.phaseWorkflow.State() != PhaseVerify {
		t.Fatalf("repaired phase did not advance: %v", err)
	}
}

func TestResultRepairTargetNamesWhyRepairIsUnavailable(t *testing.T) {
	t.Parallel()
	contract := &ResultContractRef{ID: "schemas/review.json", SchemaSHA256: "x", RequireStructured: true}
	blocked := func(proof *RepairProvenance) *TodoItem {
		receipt := &ExecutionReceipt{TranscriptRef: "transcript-1", RepairProvenance: proof}
		return &TodoItem{
			ID: "2", Status: TaskBlocked, ResultContract: contract,
			FailureEvent:     &FailureEventPayload{FailureClass: FailureProtocol},
			ExecutionReceipt: receipt,
		}
	}
	blockedSchema := func(proof *RepairProvenance) *TodoItem {
		item := blocked(proof)
		item.ExecutionReceipt.WorkSubmissionFailure = RepairFailureInvalidSchema
		return item
	}
	missing := blocked(nil)
	tests := []struct {
		name      string
		item      *TodoItem
		want      string // empty means the target is repairable
		notWanted string
	}{
		{name: "no receipt", item: missing, want: "none is recorded"},
		{name: "rejected but never repaired", item: blocked(&RepairProvenance{FailureReason: RepairFailureSource, SubmissionReceiptID: "receipt-3ec9", Error: "rejected"}), want: "receipt-3ec9"},
		{name: "non-terminal failure never repaired", item: blocked(&RepairProvenance{FailureReason: RepairFailureNoToolCall}), want: "repair never started"},
		{name: "already repaired", item: blocked(&RepairProvenance{Attempted: true, Success: true}), want: "already repaired"},
		{name: "attempted failed submission", item: blocked(&RepairProvenance{Attempted: true, FailureReason: RepairFailureNoToolCall}), want: ""},
		{
			name: "preparation stop with candidate review marker",
			item: blockedSchema(&RepairProvenance{
				Attempted:      true,
				RepairAttempts: 1,
				FailureReason:  repairFailurePreparation,
				Error:          "prepare protocol repair prompt: candidate_requires_review: /structured_payload/extra has no declared destination",
				History:        []RepairAttemptProvenance{{Attempt: 1, FailureReason: repairFailurePreparation}},
			}),
			want:      "stopped during preparation before using the schema correction: /structured_payload/extra has no declared destination",
			notWanted: "already consumed",
		},
		{
			name: "preparation stop without marker",
			item: blockedSchema(&RepairProvenance{
				Attempted:      true,
				RepairAttempts: 1,
				FailureReason:  repairFailurePreparation,
				Error:          "prepare protocol repair prompt: generic failure",
				History:        []RepairAttemptProvenance{{Attempt: 1, FailureReason: repairFailurePreparation}},
			}),
			want:      "stopped during preparation before using the schema correction",
			notWanted: "already consumed",
		},
		{
			name: "consumed schema correction",
			item: blockedSchema(&RepairProvenance{
				Attempted:      true,
				RepairAttempts: 1,
				FailureReason:  RepairFailureInvalidSchema,
				History:        []RepairAttemptProvenance{{Attempt: 1, FailureReason: RepairFailureInvalidSchema, Generation: RepairGenerationDiagnostic{Steps: 1, ToolCalls: 1}}},
			}),
			want: "already consumed the schema correction",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateResultRepairTarget(tt.item)
			switch {
			case tt.want == "" && err != nil:
				t.Fatalf("repairable target rejected: %v", err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Fatalf("error = %v, want mention of %q", err, tt.want)
			}
			if tt.notWanted != "" && err != nil && strings.Contains(err.Error(), tt.notWanted) {
				t.Fatalf("error = %v, must not mention %q", err, tt.notWanted)
			}
			if tt.name == "rejected but never repaired" && strings.Contains(err.Error(), "original failed submission receipt") {
				t.Fatalf("rejected submission reported as a missing receipt: %v", err)
			}
		})
	}
}
