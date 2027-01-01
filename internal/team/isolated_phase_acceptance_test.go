package team

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kjelly/hufu/internal/tools"
)

func TestIsolatedPhaseAcceptance(t *testing.T) {
	const compatible = `test ! -f other || test "$(cat file)" != first || test "$(cat other)" = compatible`
	for _, tc := range []struct {
		name, command, other string
		reject, review       bool
	}{
		{"incompatible writers", compatible, "second", true, false},
		{"verifier failure", "exit 3", "second", true, false},
		{"verifier changed candidate", "echo changed > file", "second", true, false},
		{"compatible writers", compatible, "compatible", false, false},
		{"required reviewer", "test -f other", "second", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			c, g, _, base := phaseWriterFixture(t, compatible)
			defer func() {
				if got, err := isolatedPhaseBaseline(context.Background(), c.projectDir); err != nil || got != base {
					t.Errorf("subject changed %q %v", got, err)
				}
			}()
			c.sessionData = &SessionData{CriterionResults: []CriterionResult{{ID: "published", State: CriterionPassed}}}
			spec := AcceptanceSpec{
				Commands: []string{tc.command}, RequireNoUnresolvedTasks: true, RequiredWorkers: []string{"writer"},
				Criteria: []AcceptanceCriterion{{ID: "merged", Required: true, Verify: VerificationSpec{Type: VerifyFileExists, Path: "other"}}},
			}
			if tc.review {
				spec.RequiredWorkers = append(spec.RequiredWorkers, "reader")
				g[1].item.Verify = "test -f other"
				g[1].item.OccurrenceRevision = 2
			} else {
				g = []isolatedPhaseMember{g[0], g[2]}
			}
			if err := c.SetAcceptanceSpec(spec); err != nil {
				t.Fatal(err)
			}
			s, err := c.freezeIsolatedPhase(ctx, PhaseExecute, g)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range g {
				item := m.item
				if item.SideEffect != SideEffectWorkspaceWrite {
					continue
				}
				_, a, err := c.preparePhaseDispatch(ctx, s, item.ID, 1)
				if err != nil {
					t.Fatal(err)
				}
				if item.ID == "writer" {
					writeFixtureFile(t, a.prepared.Root, "file", "first")
				} else {
					writeFixtureFile(t, a.prepared.Root, "other", tc.other)
				}
				if _, err := ExecuteVerificationSpec(ctx, "sh", a.prepared.Root, VerificationSpec{Type: VerifyCommandExit, Command: item.Verify}); err != nil {
					t.Fatalf("local verification: %v", err)
				}
				delta, err := a.world.Delta(ctx, a.prepared)
				if err != nil {
					t.Fatal(err)
				}
				f := verifiedContributionFixture(t, c, item, delta)
				if _, err := c.stagePhaseDispatch(f.ctx, s, a); err != nil {
					t.Fatal(err)
				}
				c.closeIsolatedAttempt(ctx, a, "staged")
				if item.ID == "writer" {
					if got, err := c.verifyPhaseCandidate(ctx, s); !errors.Is(err, errPhaseIncomplete) || got != nil {
						t.Fatalf("missing writer: %v %v", got, err)
					}
				}
			}
			if tc.review {
				if got, err := c.verifyPhaseCandidate(ctx, s); !errors.Is(err, errPhaseIncomplete) || got != nil {
					t.Fatalf("missing review: %v %v", got, err)
				}
				bound, a, err := c.preparePhaseDispatch(ctx, s, "reader", 1)
				if err != nil {
					t.Fatal(err)
				}
				defer c.closeIsolatedAttempt(ctx, a, "review complete")
				if bound.Value(tools.AgentReadOnlyExecutionKey) != true {
					t.Fatal("writable review")
				}
				reader := g[1].item
				reader.Status = TaskDone
				delta, err := a.world.Delta(ctx, a.prepared)
				if err != nil {
					t.Fatal(err)
				}
				verifiedPhaseResult(t, c, reader, delta)
				c.taskTracker.TodoList().AddReserved([]*TodoItem{reader})
			}
			r, err := c.verifyPhaseCandidate(ctx, s)
			if saved := c.sessionData.CriterionResults; len(saved) != 1 || saved[0].ID != "published" {
				t.Fatalf("candidate overwrote published criteria: %+v", saved)
			}
			unresolved := UnresolvedTaskReferences(c.taskTracker.TodoList().Items())
			if len(unresolved) != 2 || EvaluateRunOutcome(RunEvaluationInput{UnresolvedTasks: unresolved, Acceptance: AcceptancePassed}).GoalSatisfied {
				t.Fatal("staged writers completed the run")
			}
			if tc.reject {
				if r != nil || err == nil {
					t.Fatalf("unexpected acceptance %v %v", r, err)
				}
				if tc.command == compatible && !strings.Contains(err.Error(), "acceptance verification failed") {
					t.Fatalf("wrong rejection: %v", err)
				}
				if tc.command == compatible {
					if class := ClassifyTaskFailureStructured(FailureClassificationInput{Err: err}); class != FailureVerify {
						t.Fatalf("combined rejection classified as %s", class)
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(r.Contributions) != 2 || !r.Checks.IsPassed() || len(r.Checks.VerificationEvidence) != 1 || r.Checks.CriterionResults[0].State != CriterionPassed || tc.review && len(r.Reviews) != 1 {
				t.Fatalf("incomplete receipt %+v", r)
			}
			provider := NewIsolatedCopyExecutionWorld()
			w, err := provider.Prepare(ctx, ExecutionWorldSpec{Root: s.subject, ControlWorkspace: s.control, RunID: s.runID, TaskID: "publish", Attempt: 1, OccurrenceAttempt: 1})
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := provider.Release(ctx, w); err != nil {
					t.Error(err)
				}
			}()
			if digest, err := c.mergePhaseCandidate(ctx, s, w); err != nil || digest != r.CandidateDigest {
				t.Fatalf("rebuild %v %v", digest, err)
			}
			if err := c.validatePhaseAcceptance(ctx, s, w, r); err != nil {
				t.Fatal(err)
			}
			forged := *r
			forged.Contributions = r.Contributions[:1]
			if err := c.validatePhaseAcceptance(ctx, s, w, &forged); !errors.Is(err, errContributionEvidence) {
				t.Fatalf("forged receipt: %v", err)
			}
			writeFixtureFile(t, w.Root, "file", "changed")
			if err := c.validatePhaseAcceptance(ctx, s, w, r); !errors.Is(err, errContributionEvidence) {
				t.Fatalf("stale candidate: %v", err)
			}
			if tc.review {
				forged := cloneExecutionReceipt(c.todoItemByID("reader").ExecutionReceipt)
				forged.ResultContractSHA256 = sha256HexBytes([]byte("wrong contract"))
				if err := c.taskTracker.TodoList().SetExecutionReceipt("reader", &forged); err != nil {
					t.Fatal(err)
				}
				if got, err := c.verifyPhaseCandidate(ctx, s); !errors.Is(err, errContributionEvidence) || got != nil {
					t.Fatalf("forged reviewer: %v %v", got, err)
				}
			}
			if err := c.taskTracker.TodoList().SetExecutionReceipt("writer", nil); err != nil {
				t.Fatal(err)
			}
			if got, err := c.verifyPhaseCandidate(ctx, s); err == nil || got != nil {
				t.Fatal("missing writer receipt accepted")
			}
			if err := c.SetAcceptance("true"); err != nil {
				t.Fatal(err)
			}
			if err := c.checkPhaseContract(s); !errors.Is(err, errContributionEvidence) {
				t.Fatalf("contract drift: %v", err)
			}
		})
	}
}
