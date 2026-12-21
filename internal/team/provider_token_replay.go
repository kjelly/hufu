package team

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/kjelly/hufu/internal/agent"
)

type providerTokenReservation struct {
	InvocationID string `json:"invocation_id"`
	Amount       int64  `json:"amount"`
}

func decodeProviderTokenReservation(event RunEvent) (providerTokenReservation, error) {
	var r providerTokenReservation
	if err := json.Unmarshal(event.Payload, &r); err != nil {
		return r, err
	}
	if r.Amount <= 0 || r.InvocationID == "" || event.IdempotencyKey != "provider-token-reserved:"+r.InvocationID {
		return r, fmt.Errorf("invalid provider token reservation")
	}
	return r, nil
}

// Commit the hold last, after all no-send checks. From here until durable
// usage arrives a crash cannot prove that the transport did not run.
func (c *Coordinator) commitProviderStep(ctx context.Context, request agent.ProviderRequest, profile RunEvent) error {
	if err := commitStructuredStepInvocation(ctx, c, request, profile); err != nil {
		return err
	}
	step, _ := ctx.Value(tokenStepKey{}).(*tokenStepAdmission)
	if step == nil {
		return nil
	}
	step.mu.Lock()
	defer step.mu.Unlock()
	if step.reservation.amount == 0 {
		return nil
	}
	identity, err := c.providerCostIdentity(ctx, request.InvocationID)
	if err != nil {
		return err
	}
	body, err := json.Marshal(providerTokenReservation{InvocationID: request.InvocationID, Amount: step.reservation.amount})
	if err != nil {
		return err
	}
	id := generateEventID()
	saved, err := c.EventJournal().Append(ctx, RunEvent{
		ID: id, Type: string(EventProviderTokenReserved), RunID: identity.RunID,
		TaskID: identity.TaskID, Attempt: identity.OccurrenceAttempt, Actor: identity.Agent,
		IdempotencyKey: "provider-token-reserved:" + request.InvocationID, Payload: body,
	})
	if err != nil {
		return fmt.Errorf("commit provider token reservation: %w", err)
	}
	if saved.ID != id {
		return fmt.Errorf("provider invocation already reserved")
	}
	step.reservation.eventID = id
	return nil
}

type providerTokenChargeRecord struct {
	total, estimated, overrun int64
}

func tokenChargeRecord(total, estimate int64, estimated bool) providerTokenChargeRecord {
	r := providerTokenChargeRecord{total: total, overrun: max(0, total-estimate)}
	if estimated {
		r.estimated = total
	}
	return r
}

// Apply only the difference from a previous projection, including when
// durable usage supersedes an uncertain charge. Preserve non-provider usage.
func (l *budgetLedger) applyProviderChargeLocked(id string, r providerTokenChargeRecord) {
	var old providerTokenChargeRecord
	if id != "" {
		if l.providerCharges == nil {
			l.providerCharges = make(map[string]providerTokenChargeRecord)
		}
		old = l.providerCharges[id]
		l.providerCharges[id] = r
	}
	l.tokensUsed.Add(r.total - old.total)
	l.estimatedTokens += r.estimated - old.estimated
	l.overrunTokens += r.overrun - old.overrun
}

// Explicit resume assigns a new execution run ID. Follow the selected branch
// back through consecutive resumes, stopping at the original run start.
func (c *Coordinator) restoreProviderTokens(events []RunEvent) error {
	resume := c.sessionResume.Load()
	if resume {
		for i := len(events) - 1; i >= 0; i-- {
			if events[i].Type != string(EventRunStarted) {
				continue
			}
			var start LifecycleEventPayload
			if err := json.Unmarshal(events[i].Payload, &start); err != nil {
				return err
			}
			if !start.SessionResume {
				events = events[i:]
				break
			}
		}
	}
	type key struct {
		branch, run, task, id string
		attempt               int
	}
	type hold struct {
		id     string
		amount int64
	}
	holds := make(map[key]hold)
	charges := make(map[string]providerTokenChargeRecord)
	for _, e := range events {
		if !resume && e.RunID != c.executionRunID {
			continue
		}
		k := key{branch: e.BranchID, run: e.RunID, task: e.TaskID, attempt: e.Attempt}
		switch EventType(e.Type) {
		case EventProviderTokenReserved:
			r, err := decodeProviderTokenReservation(e)
			if err != nil {
				return err
			}
			k.id = r.InvocationID
			holds[k] = hold{e.ID, r.Amount}
			charges[e.ID] = tokenChargeRecord(r.Amount, r.Amount, true)
		case EventProviderInvocationSettled:
			if len(holds) == 0 {
				continue
			}
			s, err := decodeProviderInvocationSettlement(e)
			if err != nil {
				return err
			}
			k.id = s.InvocationID
			h, ok := holds[k]
			if !ok {
				continue
			}
			total, _, estimated := providerTokenCharge(agent.ProviderInvocationResult{Usage: s.Usage, UsageReported: s.Usage != nil}, h.amount)
			charges[h.id] = tokenChargeRecord(total, h.amount, estimated)
		}
	}
	owner := c.tokenBudgetRoot()
	owner.tokenBudgetMu.Lock()
	defer owner.tokenBudgetMu.Unlock()
	for id, r := range charges {
		owner.applyProviderChargeLocked(id, r)
	}
	return nil
}
