package team

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"
)

func TestProtocolFailurePreservesStoppingSubmissionEvidence(t *testing.T) {
	for _, reason := range []RepairFailureReason{RepairFailureContract, RepairFailureSource} {
		t.Run(string(reason), func(t *testing.T) {
			c, id, task := toolEvidenceRepairFixture(t)
			const diagnostic = "second submission failed its bound contract"
			worker := scriptWorker(scriptedTurn{stream: func(_ context.Context, call fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
				var steps []fantasy.StepResult
				for _, rejection := range []struct {
					id       string
					response fantasy.ToolResponse
				}{
					{"submit-1", submissionFailureResponse(RepairFailureInvalidSchema, "first submission had an invalid status")},
					{"submit-2", submissionFailureResponse(reason, diagnostic)},
				} {
					input := submitResultCall(rejection.id, `{"status":"success","summary":"reviewed"}`)
					if err := call.OnToolCall(input); err != nil {
						return nil, err
					}
					result := submitResultOutcome(rejection.id, rejection.response.Content)
					result.ClientMetadata = rejection.response.Metadata
					if err := call.OnToolResult(result); err != nil {
						return nil, err
					}
					steps = append(steps, fantasy.StepResult{Response: fantasy.Response{Content: fantasy.ResponseContent{input, result}}})
				}
				return &fantasy.AgentResult{Steps: steps}, nil
			}})
			c.workerAgentOverride = worker
			if _, err := c.executeTask(withTestProtocolRepairInvocationContext(t.Context()), task, id); err == nil {
				t.Fatal("terminal rejection was accepted")
			}
			item := todoByID(t, c, id)
			if worker.Calls() != 1 || item.Status != TaskBlocked || item.ExecutionReceipt == nil {
				t.Fatalf("wanted a blocked task after two submissions in one stream; streams=%d, status=%s", worker.Calls(), item.Status)
			}
			proof := item.ExecutionReceipt.RepairProvenance
			if proof == nil || proof.Attempted || proof.FailureReason != reason || proof.Error != diagnostic {
				t.Errorf("repair provenance did not retain the stopping rejection: %+v", proof)
			}
			event := item.FailureEvent
			if event == nil || event.FailureClass != FailureProtocol || event.Command != submitResultToolName ||
				event.FailedStepID != "submit-2" || event.ReceiptID != "submit-2" || event.Stderr != diagnostic {
				t.Errorf("failure event did not bind the stopping submission receipt: %+v", event)
			}
			first, ok := c.executionStepReceiptRegistry().FirstFailure(id, 1)
			if !ok || first.ID != "submit-1" {
				t.Errorf("original receipt was lost: %+v", first)
			}
		})
	}
}

func TestProtocolRepairFailureProjectsCurrentValidationEvidence(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name           string
		class          TaskFailureClass
		repairSuccess  bool
		reason         RepairFailureReason
		wantSubmission bool
	}{
		{name: "failed schema repair", class: FailureProtocol, reason: RepairFailureInvalidSchema, wantSubmission: true},
		{name: "later execution failure", class: FailureExecution, reason: RepairFailureInvalidSchema},
		{name: "successful repair is historical", class: FailureProtocol, repairSuccess: true, reason: RepairFailureInvalidSchema},
		{name: "other repair failure", class: FailureProtocol, reason: RepairFailureNoToolCall},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := &Coordinator{taskTracker: NewTaskTracker(), projectDir: "/workspace"}
			item := c.taskTracker.TodoList().AddBatch([]TodoSpec{{Agent: "worker", Desc: "inspect and report"}})[0]
			c.setCurrentTaskAttempt(item.ID, 1)
			registry := c.executionStepReceiptRegistry()
			if err := registry.Record(ExecutionStepReceipt{
				ID: "read-rejection", TaskID: item.ID, Attempt: 1, StepID: "read", Tool: "view",
				InputSHA256: "read-input", StartedAt: time.Now(), ExitCode: 1, Stderr: "old UTF-8 read error",
			}); err != nil {
				t.Fatal(err)
			}
			item.ExecutionReceipt = &ExecutionReceipt{
				TaskID: item.ID, Attempt: 1,
				RepairProvenance: &RepairProvenance{
					Attempted: true, Success: test.repairSuccess, FailureReason: test.reason,
					History: []RepairAttemptProvenance{
						{Attempt: 1, FailureReason: RepairFailureInvalidSchema, Error: "older schema rejection"},
						{Attempt: 2, FailureReason: test.reason, Error: "/record/index: got string, want null; api_token=repair-secret"},
					},
				},
			}
			if test.wantSubmission {
				item.VerifyResult = &VerificationResult{Command: "old verifier", ExitCode: 1, Stderr: "old verifier failure"}
			}
			event := c.failureEventForItem(item, test.class, ReconcileOnly, "result finalization failed", FailureFingerprint{Digest: "stable-fingerprint"}, item.ID)
			if test.wantSubmission {
				if event.Command != submitResultToolName || event.Phase != "protocol" || event.FailureType != "validation" || event.ExitCode != nil || event.ReceiptID != "" || event.FailedStepID != "" {
					t.Fatalf("submission rejection attributed to a historical command: %#v", event)
				}
				if !strings.Contains(event.Stderr, "/record/index: got string, want null") || !strings.Contains(event.Hint, "/record/index") {
					t.Fatalf("latest rejection missing from recovery evidence: %#v", event)
				}
				text := RenderFailureText(event)
				for _, forbidden := range []string{"old UTF-8", "older schema", "old verifier", "repair-secret"} {
					if strings.Contains(text, forbidden) {
						t.Fatalf("failure projection contains %q: %s", forbidden, text)
					}
				}
			} else if event.Command != "view" || event.ReceiptID != "read-rejection" {
				t.Fatalf("unrelated failure lost its original causal evidence: %#v", event)
			}
			if event.Fingerprint != "stable-fingerprint" {
				t.Fatalf("diagnostic changed the stable failure fingerprint: %#v", event)
			}
			if original, ok := registry.FirstFailure(item.ID, 1); !ok || original.ID != "read-rejection" {
				t.Fatal("projection removed the historical execution receipt")
			}
		})
	}
}

func TestProtocolRetryContextRetainsRejectionWithoutToolInput(t *testing.T) {
	t.Parallel()
	prompt := buildRetryContext(FailureProtocol, errors.New("result finalization failed"), "", "", -1, nil,
		submitResultToolName, "", "/record/index: got string, want null; api_token=repair-secret", true, "", TaskDef{})
	if !strings.Contains(prompt, "last tool call: submit_result (exit: error") || !strings.Contains(prompt, "/record/index: got string, want null") {
		t.Fatalf("retry omitted the available schema rejection: %s", prompt)
	}
	if strings.Contains(prompt, "repair-secret") {
		t.Fatalf("retry exposed an unredacted diagnostic: %s", prompt)
	}
}
