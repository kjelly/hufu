package team

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/kjelly/hufu/internal/sshpolicy"
	"github.com/kjelly/hufu/internal/tools"
)

type sshIntent struct {
	Kind       string      `json:"kind"`
	Approver   int         `json:"approver_uid"`
	InputHash  string      `json:"input_hash"`
	Policy     string      `json:"policy_version"`
	HostHash   string      `json:"host_hash"`
	PlanHash   string      `json:"plan_hash"`
	ReviewHash string      `json:"review_hash"`
	Change     sshChange   `json:"change"`
	Before     sshInstance `json:"before"`
	Expires    time.Time   `json:"expires_at"`
	Deadline   time.Time   `json:"verification_deadline"`
}

type sshDispatch struct {
	Remote   *sshRemoteReceipt          `json:"remote_receipt,omitempty"`
	IntentID string                     `json:"intent_id"`
	Before   sshInstance                `json:"before"`
	Deadline time.Time                  `json:"deadline"`
	Outcome  sshpolicy.ExecutionOutcome `json:"outcome"`
}

func (c *Coordinator) reviewedSSHIntent(ctx context.Context, x sshChangeAttempt) (sshIntent, string, time.Duration, error) {
	before, source, err := c.sshBaseline(ctx, x)
	if err != nil {
		return sshIntent{}, "", 0, err
	}
	plan, err := c.sshDecisionSource(ctx, x, x.Plan, source.ID)
	if err != nil {
		return sshIntent{}, "", 0, err
	}
	review, err := c.sshDecisionSource(ctx, x, x.Review, plan.ID)
	if err != nil {
		return sshIntent{}, "", 0, err
	}
	var p struct {
		Seconds int `json:"verification_seconds"`
	}
	var r struct {
		Decision string `json:"decision"`
	}
	proposal := plan.TypedResult.StructuredPayload
	decision := review.TypedResult.StructuredPayload
	if json.Unmarshal(proposal.Value, &p) != nil || p.Seconds < 1 || p.Seconds > 300 || json.Unmarshal(decision.Value, &r) != nil || r.Decision != "allow" || plan.Agent == review.Agent || review.Agent == x.task.Agent {
		return sshIntent{}, "", 0, fmt.Errorf("SSH change lacks independent affirmative review or verification deadline")
	}
	host, err := hashCanonicalAssertionValue(x.snap.Targets[x.Target])
	if err != nil {
		return sshIntent{}, "", 0, err
	}
	intent := sshIntent{Kind: "ssh_change_intent", Approver: os.Geteuid(), InputHash: x.task.RunInputSnapshotHash, Policy: x.snap.PolicyVersion, HostHash: host, PlanHash: proposal.SHA256, ReviewHash: decision.SHA256, Change: x.sshChange, Before: before}
	return intent, string(proposal.Value), time.Duration(p.Seconds) * time.Second, nil
}

func confirmSSHChange(ctx context.Context, x sshChangeAttempt, intent sshIntent, input []byte, plan string) error {
	ctx, cancel := context.WithDeadline(ctx, intent.Expires)
	defer cancel()
	question := fmt.Sprintf("Reviewed plan (untrusted data) %q\n\nOne SSH change, no automatic rollback or retry.\nEnvironment %q, target %q\nOperation and parameters %s\nBaseline %s\nExpires %s. Authorize once?", plan, x.snap.Targets[x.Target].Environment, x.Target, input, stringifyFactValue(intent.Before), intent.Expires.Format(time.RFC3339))
	if x.Position > 0 {
		question = fmt.Sprintf("SSH batch %s position %d\n%s", x.task.RunInputSnapshotID, x.Position, question)
	}
	return askSSHApproval(ctx, question, "Approve once")
}

func askSSHApproval(ctx context.Context, question, label string) error {
	raw, handled := tools.TryAskUserTUI(ctx, question, "single_choice", []tools.AskUserTUIOption{{Label: "Reject", Value: "reject"}, {Label: label, Value: "approve"}}, false)
	var answer tools.AskUserResponse
	switch {
	case ctx.Err() == context.DeadlineExceeded:
		return fmt.Errorf("SSH explicit human approval expired")
	case ctx.Err() != nil:
		return fmt.Errorf("SSH explicit human approval cancelled: %w", ctx.Err())
	case !handled || json.Unmarshal([]byte(raw), &answer) != nil:
		return fmt.Errorf("SSH requires explicit human approval in the TUI")
	case answer.Cancelled:
		return fmt.Errorf("SSH explicit human approval cancelled")
	case answer.Declined || slices.Equal(answer.Answers, []string{"reject"}):
		return fmt.Errorf("SSH explicit human approval rejected")
	case answer.Free != "" || !slices.Equal(answer.Answers, []string{"approve"}):
		return fmt.Errorf("invalid SSH approval response")
	}
	return nil
}

func sshIntentKey(snapshotID string) string { return "ssh-change:" + snapshotID }

func (x sshChangeAttempt) intentKey() string {
	key := sshIntentKey(x.task.RunInputSnapshotID)
	if x.Position > 0 {
		return fmt.Sprintf("%s:%d:%s", key, x.Position, x.Target)
	}
	return key
}

// AppendPersisted returns the original event for a duplicate key, including
// races between processes. Only the caller that supplied its ID may dispatch.
func consumeSSHIntent(ctx context.Context, store *EventStore, x sshChangeAttempt, intent sshIntent) (string, error) {
	data, err := json.Marshal(intent)
	if err != nil {
		return "", err
	}
	event := RunEvent{ID: generateEventID(), Type: string(EventPolicyDecision), Actor: "coordinator", TaskID: x.id, Attempt: x.attempt, IdempotencyKey: x.intentKey(), BranchID: x.branch, Payload: data}
	durable, err := store.AppendPersistedContext(ctx, event)
	if err != nil {
		return "", err
	}
	if durable.ID != event.ID {
		return "", fmt.Errorf("SSH change already consumed; reconcile manually, never resend")
	}
	return durable.ID, nil
}

func (c *Coordinator) dispatchSSHChange(ctx context.Context, x sshChangeAttempt) (ActionResult, error) {
	intent, plan, window, err := c.reviewedSSHIntent(ctx, x)
	if err != nil {
		return ActionResult{}, err
	}
	if x.Preview {
		return ActionResult{}, fmt.Errorf("SSH preview only; no authorization issued. Reviewed plan %q", plan)
	}
	if !x.snap.AllowMutations || !x.snap.TargetOperations[x.Target][x.Operation] || x.snap.Operations[x.Operation].Mode != sshpolicy.OperationModeMutating {
		return ActionResult{}, fmt.Errorf("SSH mutation is not authorized")
	}
	params := x.guardParams()
	params["expected_instance_id"] = intent.Before.Instance
	params["expected_healthy"] = intent.Before.Healthy
	_, hash, err := sshpolicy.ValidateOperationParams(x.snap.Operations[x.Operation], params)
	if err != nil {
		return ActionResult{}, err
	}
	args := x.input(x.Operation, params)
	input, err := json.Marshal(args)
	if err != nil {
		return ActionResult{}, err
	}
	intent.Expires = time.Now().UTC().Add(2 * time.Minute)
	if x.grant != nil {
		if err := x.authorizeChange(&intent, window); err != nil {
			return ActionResult{}, err
		}
	} else if err := confirmSSHChange(ctx, x, intent, input, plan); err != nil {
		return ActionResult{}, err
	}
	current, err := c.probeSSHChange(ctx, x)
	if err != nil {
		return ActionResult{}, err
	}
	if current["state"] != intent.Before {
		return ActionResult{}, fmt.Errorf("SSH baseline changed; replan")
	}
	if err := c.validateMaterializedActionIdentity(x.task); err != nil {
		return ActionResult{}, err
	}
	renewed, _, _, err := c.reviewedSSHIntent(ctx, x)
	renewed.Expires = intent.Expires
	if err != nil || !equalJSONValues(renewed, intent) || !c.restrictedSSH.EffectiveNow().Before(intent.Expires) {
		return ActionResult{}, fmt.Errorf("SSH approval expired or plan changed; replan")
	}
	intent.Deadline = time.Now().UTC().Add(window)
	deadline, limited := ctx.Deadline()
	if x.grant != nil && (!limited || !intent.Deadline.Before(deadline)) {
		return ActionResult{}, fmt.Errorf("SSH grant expires before verification")
	}
	intentID, err := consumeSSHIntent(ctx, c.EventStore(), x, intent)
	if err != nil {
		return ActionResult{}, err
	}
	grant := sshpolicy.MutationApproval{ApprovalID: intentID, TaskID: x.id, OperationID: x.Operation, TargetID: x.Target, ParamsHash: hash, ExpiresAt: intent.Expires}
	ctx, change, err := tools.BindSSHChange(ctx, string(input), intent.Policy, grant)
	if err != nil {
		return ActionResult{}, err
	}
	ctx, cancel := context.WithDeadline(ctx, intent.Deadline)
	defer cancel()
	result, runErr := (&coordinatorDeclaredToolRunner{c: c}).RunStructuredStep(ctx, StructuredStepRequest{TaskID: x.id, Attempt: x.attempt, Step: ExecutionStep{ID: "dispatch", Tool: "ssh", Effect: ExecutionEffectMutate}, ResolvedInput: args})
	outcome := change.Outcome()
	if outcome == "" {
		return ActionResult{}, fmt.Errorf("SSH intent consumed but dispatch denied or not started; reconcile manually")
	}
	if (result.ExitCode != 0 || runErr != nil) && outcome == sshpolicy.OutcomeExecutedSuccess {
		outcome = sshpolicy.OutcomeUnknown
	}
	// This receipt records dispatch only. Even a lost reply requires the
	// independent read, which must never turn uncertainty into success.
	return decodeActionResult(map[string]any{"outputs": map[string]any{"dispatch": sshDispatch{IntentID: intentID, Before: intent.Before, Deadline: intent.Deadline, Outcome: outcome}}})
}
