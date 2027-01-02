package team

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"charm.land/fantasy"
)

func TestIsolatedPhaseConvergence(t *testing.T) {
	for _, tc := range []struct {
		name    string
		retries int
		want    StopReason
	}{
		{"repair criterion", 1, ""},
		{"changed dependency", 1, ""},
		{"missing dependency", 0, StopReasonExternalBlockage},
		{"unchanged dependency", 0, ""},
		{"persistent conflict", 2, StopReasonBudgetExceeded},
		{"resolved conflict", 1, ""},
		{"unattributed rejection", 0, StopReasonAcceptanceFailed},
		{"verifier mutated candidate", 0, StopReasonPolicyViolation},
		{"dependency drift during checks", 0, StopReasonPolicyViolation},
		{"missing dependency after rejection", 0, StopReasonPolicyViolation},
		{"manual recovery", 0, StopReasonExternalBlockage},
		{"exhausted retries", 0, StopReasonExternalBlockage},
		{"exhausted task with workflow retries", 0, StopReasonExternalBlockage},
		{"uncertain publish", 0, StopReasonExternalBlockage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			c, group, _, base := phaseWriterFixture(t, "true")
			group = []isolatedPhaseMember{group[0], group[2]}
			writer, other := group[0].item, group[1].item
			writer.Kind, writer.Advances, writer.MaxRetries = TaskKindOutcome, []string{"compatible"}, 8
			spec := AcceptanceSpec{Commands: []string{"true"}, Criteria: []AcceptanceCriterion{{
				ID: "compatible", Required: true, Verify: VerificationSpec{Type: VerifyFileExists, Path: "ready"},
			}}}
			dependency := "original"
			path := "ready"
			switch tc.name {
			case "repair criterion", "missing dependency after rejection":
				path = "incompatible"
			case "changed dependency":
				dependency = "changed"
			case "missing dependency":
				dependency = ""
			case "persistent conflict", "resolved conflict":
				path = "other"
			case "verifier mutated candidate":
				spec.Commands = []string{"rm ready && exit 1"}
			case "unattributed rejection":
				spec.Commands = []string{"false"}
			case "manual recovery":
				writer.Recovery = RecoveryManual
				path = "incompatible"
			case "exhausted task with workflow retries":
				session := workflowTestSession(t)
				session.Config.Retry.Repair.MaxAttemptsPerFailureSignature = 1
				workflow, err := newRuntimeWorkflow(session)
				if err != nil {
					t.Fatal(err)
				}
				c.phaseWorkflow = workflow
				fallthrough
			case "exhausted retries":
				writer.MaxRetries = 0
				path = "incompatible"
			}
			if err := c.SetAcceptanceSpec(spec); err != nil {
				t.Fatal(err)
			}
			writer.WorkItem.Dependencies = []WorkItemDependency{{TaskID: "source", Digest: "original"}}
			writer.WorkItem.Digest = workItemBindingDigest(writer.WorkItem)
			current := func(task, work string) string {
				if task != "source" || work != "" {
					t.Fatalf("unexpected source %q %q", task, work)
				}
				observed := dependency
				if tc.name == "dependency drift during checks" {
					dependency = "changed"
				}
				if tc.name == "missing dependency after rejection" {
					dependency = ""
				}
				return observed
			}
			var p phaseConvergence
			var retained *stagedContribution
			var got phaseDecision
			calls := 0
			publish := func(_ context.Context, s *isolatedPhaseSnapshot, r *phaseAcceptance) error {
				calls++
				if !r.Checks.IsPassed() || len(r.Contributions) != 2 || r.Contributions[0] != retained.contributionEvidence ||
					r.Contributions[1].BindingDigest != writer.WorkItem.Digest || r.Contributions[1].Attempt != tc.retries+1 || r.seal == "" {
					t.Fatalf("wrong handoff %+v", r)
				}
				if tc.name == "uncertain publish" {
					return errPhasePending
				}
				return nil
			}
			stage := func(s *isolatedPhaseSnapshot, item *TodoItem, path string) {
				stagePublishWriter(t, c, s, item, path, item.ID)
				registry := c.workItemOwnershipRegistry()
				lease, ok := registry.ActiveOwner(item.WorkItem.WorkItemID)
				if !ok || registry.Release(lease) != nil {
					t.Fatal("writer lease not released")
				}
			}
			for round := 0; ; round++ {
				if round > tc.retries {
					t.Fatal("unexpected retry")
				}
				if round > 0 {
					// Represent a freshly admitted occurrence in the scheduler fixture.
					c.taskTracker.TodoList().DeleteIDs(writer.ID)
					writer = cloneTodoItem(writer)
					group[0].item = writer
					writer.Retries++
					writer.OccurrenceRevision += 2
					writer.WorkItem.Dependencies[0].Digest = dependency
					writer.WorkItem.Digest = workItemBindingDigest(writer.WorkItem)
					if tc.name != "persistent conflict" {
						path = "ready"
					}
				}
				s, err := c.freezeIsolatedPhase(ctx, PhaseExecute, group)
				if err != nil {
					t.Fatal(err)
				}
				if round == 0 {
					stage(s, other, "other")
					retained, err = c.lookupContribution(ctx, other)
					if err != nil || retained == nil {
						t.Fatalf("missing original %v", err)
					}
				}
				stage(s, writer, path)
				got = p.advance(ctx, c, s, nil, current, publish)
				if len(got.retry) == 0 {
					break
				}
				if !slices.Equal(got.retry, []string{"writer"}) || got.disposition != RetryWorker || calls != 0 {
					t.Fatalf("round %d decision %+v", round, got)
				}
			}
			if p.rounds != tc.retries+1 || got.published != (tc.want == "") {
				t.Fatalf("rounds %d decision %+v", p.rounds, got)
			}
			if tc.want != "" && (got.stopped == nil || got.stopped.StopReason != tc.want || got.stopped.GoalSatisfied) {
				t.Fatalf("stop %+v, cause %v", got.stopped, got.cause)
			}
			late := p.advance(ctx, c, p.previous, nil, current, publish)
			if late.stopped != got.stopped || late.published != got.published || (calls == 1) != (got.published || tc.name == "uncertain publish") || calls > 1 {
				t.Fatalf("late decision %+v, publish calls %d", late, calls)
			}
			if tc.name == "uncertain publish" && (got.disposition != ReconcileOnly || !errors.Is(got.cause, errPhasePending)) {
				t.Fatal("publish replay permitted")
			}
			if digest, err := isolatedPhaseBaseline(ctx, c.projectDir); err != nil || digest != base {
				t.Fatal("subject changed")
			}
		})
	}
}

func TestIsolatedPhaseInterruption(t *testing.T) {
	for _, tc := range []struct {
		name string
		want StopReason
	}{
		{"deadline", StopReasonBudgetExceeded},
		{"tokens", StopReasonBudgetExceeded},
		{"rate limited", StopReasonExternalBlockage},
		{"cancelled", StopReasonCancelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, s, _ := acceptedPhaseFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c.SetBudget(0, 100)
			reservation, err := c.reserveTokenStep(100)
			if err != nil || c.Budget().Reserved() != 100 {
				t.Fatalf("reservation %v", err)
			}
			usage := int64(1)
			switch tc.name {
			case "deadline":
				var done context.CancelFunc
				ctx, done = context.WithDeadline(ctx, time.Now().Add(-time.Second))
				defer done()
			case "tokens":
				usage = 100
			case "rate limited":
				err = &fantasy.ProviderError{StatusCode: 429}
			case "cancelled":
				cancel()
			}
			c.commitTokenStep(&reservation, usage)
			var p phaseConvergence
			publish := func(context.Context, *isolatedPhaseSnapshot, *phaseAcceptance) error {
				t.Fatal("published after stop")
				return nil
			}
			d := p.advance(ctx, c, s, err, nil, publish)
			if d.stopped == nil || d.stopped.StopReason != tc.want || d.published || len(d.retry) != 0 {
				t.Fatalf("stop %+v, err %v", d.stopped, d.cause)
			}
			late := p.advance(t.Context(), c, s, nil, nil, publish)
			if late.stopped != d.stopped || c.Budget().Reserved() != 0 || c.TokensUsed() != usage {
				t.Fatal("late result changed terminal state or accounting")
			}
		})
	}
}

func TestIsolatedPhaseCancellationAfterDrain(t *testing.T) {
	c, scheduler, _, worker := newDispatchAdmissionScheduler(t, 500)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	scheduler.launchReady(ctx)
	waitForStarted(t, worker, 2)
	if c.Budget().Reserved() == 0 {
		t.Fatal("dispatch holds missing")
	}
	cancel()
	_, err := scheduler.run(ctx)
	var p phaseConvergence
	d := p.advance(ctx, c, nil, err, nil, nil)
	if !errors.Is(err, context.Canceled) || d.stopped == nil || d.stopped.Outcome != RunOutcomeCancelled || scheduler.inProgress != 0 ||
		len(scheduler.sem) != 0 || c.Budget().Reserved() != 0 || len(scheduler.dispatchHolds) != 0 {
		t.Fatalf("drain %v decision %+v", err, d)
	}
}

func TestIsolatedPhaseFailedWorker(t *testing.T) {
	for _, tc := range []struct {
		name        string
		disposition RetryDisposition
	}{
		{"retryable", RetryWorker},
		{"strict profile", ReconcileOnly},
		{"incomplete evidence", ReplanRequired},
		{"blocked", NeedsHuman},
		{"policy denial", ReplanRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, group, _, _ := phaseWriterFixture(t, "true")
			if err := c.SetAcceptance("true"); err != nil {
				t.Fatal(err)
			}
			item := group[0].item
			item.MaxRetries = 5
			item.Status = TaskError
			item.FailureEvent = &FailureEventPayload{FailureClass: FailureExecution, RetryDisposition: RetryNone}
			switch tc.name {
			case "strict profile":
				c.SetExecutionProfile(BuiltinProfiles()[ProfileStrictVerification])
			case "incomplete evidence":
				item.FailureEvent.RetryDisposition = ReplanRequired
			case "blocked":
				item.Status = TaskBlocked
				item.FailureEvent.RetryDisposition = NeedsHuman
			case "policy denial":
				item.FailureEvent.FailureClass = FailurePolicy
			}
			c.taskTracker.TodoList().AddReserved([]*TodoItem{item})
			var p phaseConvergence
			for round := 1; round <= 2; round++ {
				s, err := c.freezeIsolatedPhase(t.Context(), PhaseExecute, group[:1])
				if err != nil {
					t.Fatal(err)
				}
				d := p.advance(t.Context(), c, s, errors.New("worker failed"), nil, nil)
				if round == 2 {
					if d.stopped == nil || d.stopped.StopReason != StopReasonBudgetExceeded || len(d.retry) != 0 {
						t.Fatalf("unverified report extended retries %+v", d)
					}
					return
				}
				if d.disposition != tc.disposition {
					t.Fatalf("disposition %+v", d)
				}
				if tc.disposition != RetryWorker {
					if d.stopped == nil || len(d.retry) != 0 {
						t.Fatalf("unauthorized retry %+v", d)
					}
					return
				}
				if !slices.Equal(d.retry, []string{item.ID}) {
					t.Fatalf("targets %v", d.retry)
				}
				item.Retries++
				item.Output = "all work complete"
				item.Progress = ProgressAdvanced
			}
		})
	}
}

func TestIsolatedPhaseConvergencePendingPublish(t *testing.T) {
	c, s, r := acceptedPhaseFixture(t)
	interruptPhase(t, c, s, r, "phase:intent")
	var p phaseConvergence
	d := p.advance(t.Context(), c, s, nil, nil, nil)
	if d.stopped == nil || !errors.Is(d.cause, errPhasePending) || d.disposition != ReconcileOnly || len(d.retry) != 0 {
		t.Fatalf("pending intent %+v", d)
	}
}

func TestIsolatedPhaseMilestones(t *testing.T) {
	c, group, _, _ := phaseWriterFixture(t, "true")
	writer := group[0].item
	writer.MaxRetries = 10
	writer.Kind = TaskKindRepair
	writer.Advances = []string{"ready"}
	spec := AcceptanceSpec{Commands: []string{"true"}, Criteria: []AcceptanceCriterion{{ID: "ready", Required: true, Verify: VerificationSpec{Type: VerifyFileExists, Path: "ready"}}}}
	if err := c.SetAcceptanceSpec(spec); err != nil {
		t.Fatal(err)
	}
	s, err := c.freezeIsolatedPhase(t.Context(), PhaseExecute, group[:1])
	if err != nil {
		t.Fatal(err)
	}
	p := phaseConvergence{conflicts: map[string]bool{}, resolved: map[string]bool{}, passed: map[string]bool{}, targets: map[string]TaskFailureClass{}}
	for i := 0; i < 2; i++ {
		p.routeRejection(s, &phaseRejection{writer: writer.ID})
		if i == 0 && p.progress() != 0 {
			t.Fatal("conflict counted as progress")
		}
		p.routeRejection(s, &phaseRejection{checks: &AcceptanceResult{CriterionResults: []CriterionResult{{ID: "ready", State: CriterionPassed}}}})
		if p.progress() != 2 {
			t.Fatalf("conflict resolution and criterion counted %d times", p.progress())
		}
	}
	p.rounds = 3
	d := p.planRetry(c, s, []string{writer.ID}, errPhaseIncomplete)
	if d.stopped == nil || d.stopped.StopReason != StopReasonBudgetExceeded {
		t.Fatalf("integration ceiling bypassed %+v", d)
	}
}

func TestIsolatedPhaseReviewBarrier(t *testing.T) {
	for _, tc := range []struct {
		name  string
		retry bool
	}{
		{"before review", true},
		{"workflow fail fast", false},
		{"signature spent", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			c, group, _, _ := phaseWriterFixture(t, "true")
			if err := c.SetAcceptance("true"); err != nil {
				t.Fatal(err)
			}
			session := workflowTestSession(t)
			session.Config.Policies.FailFast = tc.name == "workflow fail fast"
			session.Config.Retry.Repair.MaxAttemptsPerFailureSignature = 1
			w, err := newRuntimeWorkflow(session)
			if err != nil {
				t.Fatal(err)
			}
			c.phaseWorkflow = w
			writer, reader := group[0].item, group[1].item
			reader.Status = TaskPending
			writer.MaxRetries = 2
			writer.PlanTaskID = writer.ID
			c.taskTracker.TodoList().AddReserved([]*TodoItem{reader})
			s, err := c.freezeIsolatedPhase(ctx, PhaseExecute, group)
			if err != nil {
				t.Fatal(err)
			}
			stagePublishWriter(t, c, s, writer, "file", "first")
			stagePublishWriter(t, c, s, group[2].item, "file", "second")
			_, attempt, err := c.preparePhaseDispatch(ctx, s, reader.ID, 1)
			if attempt != nil || ClassifyTaskFailureStructured(FailureClassificationInput{Err: err}) != FailureWorkspaceConflict {
				t.Fatalf("expected pre-review conflict: %v", err)
			}
			if tc.name == "signature spent" && !w.permitRepairRetry(taskDefFromTodoItem(writer), errors.New(string(FailureWorkspaceConflict))) {
				t.Fatal("first retry refused")
			}
			var p phaseConvergence
			d := p.advance(ctx, c, s, err, nil, nil)
			if tc.retry {
				if !slices.Equal(d.retry, []string{writer.ID}) || d.disposition != RetryWorker {
					t.Fatalf("expected writer alone %+v", d)
				}
			} else if d.stopped == nil || d.disposition != ReplanRequired || len(d.retry) != 0 {
				t.Fatalf("workflow gate bypassed %+v", d)
			}
		})
	}
}

// The reviewer has already accepted the candidate that combined checks reject.
func TestIsolatedPhaseCombinedRepair(t *testing.T) {
	for _, tc := range []struct {
		name         string
		classes      []TaskFailureClass
		prerequisite bool
		optional     bool
	}{
		{name: "completed review"},
		{name: "failure edge classes", classes: []TaskFailureClass{FailureSemanticRejection}},
		{name: "blocked criterion", prerequisite: true},
		{name: "optional prerequisite", prerequisite: true, optional: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, group, _, _ := phaseWriterFixture(t, "true")
			writer, reader, second := group[0].item, group[1].item, group[2].item
			writer.Kind, writer.Advances, writer.MaxRetries = TaskKindOutcome, []string{"missing"}, 1
			second.Kind, second.Advances = TaskKindOutcome, []string{"present"}
			reader.Verify, reader.OccurrenceRevision, reader.MaxRetries = "true", 2, 1
			writer.OnFailureClasses, reader.OnFailureClasses = tc.classes, tc.classes
			present := AcceptanceCriterion{ID: "present", Required: true, Verify: VerificationSpec{Type: VerifyFileExists, Path: "other"}}
			if tc.prerequisite {
				present.DependsOn = []string{"missing"}
			}
			if err := c.SetAcceptanceSpec(AcceptanceSpec{Commands: []string{"true"}, Criteria: []AcceptanceCriterion{
				{ID: "missing", Required: !tc.optional, Verify: VerificationSpec{Type: VerifyFileExists, Path: "missing"}}, present,
			}}); err != nil {
				t.Fatal(err)
			}
			s, err := c.freezeIsolatedPhase(t.Context(), PhaseExecute, group)
			if err != nil {
				t.Fatal(err)
			}
			stagePublishWriter(t, c, s, writer, "file", "first")
			stagePublishWriter(t, c, s, second, "other", "second")
			completePhaseReview(t, c, s, reader)
			// The unaffected writer has no retries left to spend.
			var p phaseConvergence
			d := p.advance(t.Context(), c, s, nil, nil, nil)
			if !slices.Equal(d.retry, []string{reader.ID, writer.ID}) || d.disposition != RetryWorker {
				t.Fatalf("decision %+v, stop %+v", d, d.stopped)
			}
		})
	}
}
