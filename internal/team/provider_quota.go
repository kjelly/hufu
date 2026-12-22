package team

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/cost"
)

var (
	_ agent.ProviderRequestRecovery    = providerRequestAdmission{}
	_ agent.ProviderRequestRevalidator = providerRequestAdmission{}
)

// providerTPMReservation is one send attempt's shared TPM window entry. The
// attempt carried by agent.ProviderAdmissionAttempt records it so slot-time
// revalidation and terminal settlement address the entry directly instead of
// inferring it from a token step, which auxiliary and sidecar requests never
// install.
type providerTPMReservation struct {
	providerKey string
	entryID     uint64
	estimate    int64
}

// ProviderQuotaWaiting reports a known quota wait for this coordinator and its
// workers, sidecars, and extra models sharing the provider manager.
func (c *Coordinator) ProviderQuotaWaiting() bool {
	return c != nil && c.providerManager.ProviderQuotaWaiting()
}

func (a providerRequestAdmission) CanRecoverProviderRequest(request agent.ProviderRequest) bool {
	return a.c != nil
}

func (a providerRequestAdmission) WaitProviderRequest(ctx context.Context, request agent.ProviderRequest) (func(bool) error, error) {
	if a.c == nil {
		return nil, nil
	}
	waitCtx, cancel := a.quotaWaitContext(ctx)
	providerKey := a.c.providerQuotaKey(request)
	estimate := providerQuotaEstimate(ctx, request)
	var ollamaFinish func(bool) error
	var quotaFinish func(bool)
	var entryID uint64
	// The wait context also inherits task and model deadlines. Only the
	// invocation's own exhausted budget grants workset drain privileges.
	atRunCutoff := func(err error) bool {
		return errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil &&
			!a.c.hasProviderRecoveryBudget() && a.c.ownsWorksetQuotaDrain(ctx, request.ModelID)
	}
	err := waitCtx.Err()
	if atRunCutoff(err) {
		quotaFinish, entryID, err = a.tryDrainQuota(ctx, request, providerKey, estimate)
	} else if err == nil {
		if a.c.providerManager != nil {
			ollamaFinish, err = a.c.providerManager.WaitProviderQuota(waitCtx, ctx, request.ModelID, providerQuotaJournal(a))
		}
		if err == nil {
			quotaFinish, entryID, err = a.c.providerQuota().Wait(waitCtx, providerKey, estimate)
		}
	}
	if err != nil {
		if ollamaFinish != nil {
			_ = ollamaFinish(false)
		}
		cancel()
		if atRunCutoff(err) {
			return nil, errProviderRecoveryWallClock
		}
		return nil, err
	}
	if entryID != 0 {
		agent.ProviderAdmissionAttemptFromContext(ctx).SetReservation(providerTPMReservation{
			providerKey: providerKey,
			entryID:     entryID,
			estimate:    estimate,
		})
	}
	if ollamaFinish == nil && quotaFinish == nil {
		cancel()
		return nil, nil
	}
	return func(accepted bool) error {
		defer cancel()
		if quotaFinish != nil {
			quotaFinish(accepted)
		}
		if ollamaFinish != nil {
			return ollamaFinish(accepted)
		}
		return nil
	}, nil
}

// The run deadline forbids waiting or resending. A current workset task can
// still finish immediately, subject to both account and shared quota.
func (a providerRequestAdmission) tryDrainQuota(ctx context.Context, request agent.ProviderRequest, key string, estimate int64) (func(bool), uint64, error) {
	if request.Resending {
		return nil, 0, errProviderRecoveryWallClock
	}
	if err := a.c.readyAccountQuota(ctx, request.ModelID); err != nil {
		return nil, 0, err
	}
	finish, entryID, delay := a.c.providerQuota().tryReserve(key, estimate)
	if delay > 0 {
		return nil, 0, errProviderRecoveryWallClock
	}
	return finish, entryID, nil
}

// RevalidateProviderRequest rechecks the shared provider policy after the
// caller acquires its provider slot and before transport. It rejects an
// invocation when a sibling recorded a cooldown after this request passed
// WaitProviderRequest, and it re-anchors this request's TPM reservation at the
// slot so queue wait cannot age those tokens out of the sliding window and hand
// a sibling headroom the queued send is about to use. A refusal releases the
// slot; the caller waits and reserves again.
func (a providerRequestAdmission) RevalidateProviderRequest(ctx context.Context, request agent.ProviderRequest) (bool, error) {
	if a.c == nil {
		return true, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	// A resend that queued before the run deadline must not reach transport
	// after it. A first send already admitted and in flight may still finish,
	// subject to the shared quota checks below.
	if request.Resending && !a.c.hasProviderRecoveryBudget() {
		return false, nil
	}
	limiter := a.c.providerQuota()
	if limiter == nil {
		return true, nil
	}
	reservation, _ := agent.ProviderAdmissionAttemptFromContext(ctx).Reservation().(providerTPMReservation)
	if reservation.entryID == 0 {
		return !limiter.CooldownActive(a.c.providerQuotaKey(request)), nil
	}
	return limiter.Reanchor(reservation.providerKey, reservation.entryID, providerQuotaEstimate(ctx, request)), nil
}

func providerQuotaEstimate(ctx context.Context, request agent.ProviderRequest) int64 {
	if step, _ := ctx.Value(tokenStepKey{}).(*tokenStepAdmission); step != nil {
		if est := step.currentEstimate(); est > 0 {
			return est
		}
	}
	var estimate int64
	if reqTokens, err := defaultCounter.CountProviderRequest(ctx, request.ModelID, request); err == nil && reqTokens > 0 {
		estimate += int64(reqTokens)
	}
	if outTokens := providerRequestOutputReservation(request); outTokens > 0 {
		estimate += int64(outTokens)
	}
	if estimate <= 0 {
		return 1
	}
	return estimate
}

func (a providerRequestAdmission) RecoverProviderRequest(ctx context.Context, request agent.ProviderRequest, cause error) (bool, error) {
	if a.c == nil {
		return false, nil
	}
	waitCtx, cancel := a.quotaWaitContext(ctx)
	defer cancel()
	if agent.IsTransientProviderError(cause) {
		if request.TransientRetries < 0 || request.TransientRetries >= agent.ProviderTransientRetryLimit {
			return false, nil
		}
		delay := time.Second << request.TransientRetries
		a.c.report(a.c.newEvent("step").withMessage(fmt.Sprintf("transient provider failure; retrying model %s (%d/%d) in %s", request.ModelID, request.TransientRetries+1, agent.ProviderTransientRetryLimit, delay)))
		if err := a.c.providerQuota().currentClock().Sleep(waitCtx, delay); err != nil {
			if ctx.Err() == nil && !a.c.hasProviderRecoveryBudget() && a.c.ownsWorksetQuotaDrain(ctx, request.ModelID) {
				return false, errProviderRecoveryWallClock
			}
			return false, err
		}
		return true, nil
	}
	if a.c.providerManager != nil && a.c.providerManager.SupportsProviderQuota(request.ModelID) {
		journal := providerQuotaJournal(a)
		if a.c.hasProviderRecoveryBudget() {
			retry, err := a.c.providerManager.RecoverProviderQuota(waitCtx, request.ModelID, cause, journal)
			if ctx.Err() != nil || !errors.Is(err, context.DeadlineExceeded) || a.c.hasProviderRecoveryBudget() {
				return retry, err
			}
		}
		// A rejection is real even if its response arrives during drain. Record
		// a conservative cooldown once, without a quota query or another send.
		settleCtx, settle := context.WithTimeout(ctx, 5*time.Second)
		defer settle()
		settled, err := a.c.providerManager.SettleProviderQuota(settleCtx, request.ModelID, cause, journal)
		if settled && err == nil && a.c.ownsWorksetQuotaDrain(ctx, request.ModelID) {
			return false, errProviderRecoveryWallClock
		}
		return false, err
	}
	if retryAfter, rejected := providerRateLimitError(cause); rejected {
		if routeOwnsRateLimit(ctx) {
			return false, nil
		}
		providerKey := a.c.providerQuotaKey(request)
		retry, delay := a.c.providerQuota().RecordRateLimit(providerKey, request.RateLimitRetries, retryAfter)
		if !a.c.hasProviderRecoveryBudget() {
			if a.c.ownsWorksetQuotaDrain(ctx, request.ModelID) {
				return false, errProviderRecoveryWallClock
			}
			return false, nil
		}
		if retry {
			a.c.report(a.c.newEvent("provider_quota").withMessage(fmt.Sprintf("provider %s rate limited (429); retrying (%d/%d) after %s", providerKey, request.RateLimitRetries+1, a.c.providerQuota().maxRetries, delay)))
			return true, nil
		}
		return false, nil
	}
	return false, nil
}

var errProviderRecoveryWallClock = errors.New("provider quota wait or resend stopped at the invocation wall-clock limit")

type routeOwnedRateLimitKey struct{}

func withRouteOwnedRateLimit(ctx context.Context) context.Context {
	return context.WithValue(ctx, routeOwnedRateLimitKey{}, true)
}

func routeOwnsRateLimit(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	owned, _ := ctx.Value(routeOwnedRateLimitKey{}).(bool)
	return owned
}

type worksetBudgetTaskKey struct{}
type worksetQuotaDrainKey struct{}

type admittedWorksetBudgetTask struct {
	owner         *Coordinator
	runID, taskID string
}

func (c *Coordinator) withAdmittedWorksetBudgetTask(ctx context.Context, taskID string) context.Context {
	return context.WithValue(ctx, worksetBudgetTaskKey{}, admittedWorksetBudgetTask{owner: c, runID: c.executionRunID, taskID: taskID})
}

func (c *Coordinator) hasAdmittedWorksetBudgetTask(ctx context.Context, taskID string) bool {
	admission, ok := ctx.Value(worksetBudgetTaskKey{}).(admittedWorksetBudgetTask)
	return ok && admission.owner == c && admission.runID == c.executionRunID && admission.taskID == taskID
}

type worksetQuotaDrain struct {
	owner         *Coordinator
	invocationRun string
	identity      submitResultRuntimeIdentity
	model         string
}

func (c *Coordinator) bindWorksetQuotaDrain(ctx context.Context, identity submitResultRuntimeIdentity, model string) context.Context {
	if !c.hasAdmittedWorksetBudgetTask(ctx, identity.TaskID) || !validSubmitResultIdentity(identity) || c.executionRunID == "" {
		return ctx
	}
	return context.WithValue(ctx, worksetQuotaDrainKey{}, worksetQuotaDrain{owner: c, invocationRun: c.executionRunID, identity: identity, model: model})
}

func (c *Coordinator) ownsWorksetQuotaDrain(ctx context.Context, model string) bool {
	permit, ok := ctx.Value(worksetQuotaDrainKey{}).(worksetQuotaDrain)
	if !ok || permit.owner != c || permit.invocationRun != c.executionRunID || permit.model != model {
		return false
	}
	metadata, ok := invocationMetadataFromContext(ctx)
	if !ok || metadata.RunID != permit.invocationRun || metadata.TaskID != permit.identity.TaskID ||
		metadata.Attempt != permit.identity.Attempt || protocolRepairExecution(ctx) {
		return false
	}
	explicit, attributed := ctx.Value(providerCostContextKey{}).(providerCostContext)
	if attributed && explicit.Purpose != cost.PurposeWorker {
		return false
	}
	switch metadata.Purpose {
	case "task_execution":
		if permit.identity.RunID != permit.invocationRun || !strings.EqualFold(metadata.AgentName, permit.identity.Agent) {
			return false
		}
	case "result_collection":
		invocationID, _ := ctx.Value(resultCollectionInvocationKey{}).(string)
		if invocationID == "" || invocationID != metadata.ModelExecutionID || !attributed || !strings.EqualFold(explicit.Agent, permit.identity.Agent) {
			return false
		}
	default:
		return false
	}
	active, opened := c.activeTaskResultOccurrence(permit.identity.TaskID)
	return opened && sameTaskResultOccurrence(permit.identity, active)
}

func (c *Coordinator) hasProviderRecoveryBudget() bool {
	owner := c.tokenBudgetRoot()
	if owner == nil {
		return true
	}
	limit := owner.Budget().Limits().MaxWallClock
	return limit <= 0 || owner.runBudgetElapsed() < limit
}

func (c *Coordinator) checkCollectorQuotaDuringDrain(ctx context.Context, model string) error {
	if c.hasProviderRecoveryBudget() || !c.ownsWorksetQuotaDrain(ctx, model) {
		return nil
	}
	return c.readyAccountQuota(ctx, model)
}

func (c *Coordinator) readyAccountQuota(ctx context.Context, model string) error {
	if c.providerManager == nil || !c.providerManager.SupportsProviderQuota(model) {
		return nil
	}
	ready, err := c.providerManager.ProviderQuotaReady(ctx, model)
	if ready || err != nil {
		return err
	}
	return errProviderRecoveryWallClock
}

func (c *Coordinator) parkWorksetCollectionForQuota(identity submitResultRuntimeIdentity) {
	// A normal task transition would replace the submission lease pinned by
	// the work seal. Keep that lease intact for the next invocation's resume.
	c.wrapUpMu.Lock()
	if c.parkedWorksetCollectionsRun != c.executionRunID {
		c.parkedWorksetCollections = nil
		c.parkedWorksetCollectionsRun = c.executionRunID
	}
	c.parkedWorksetCollections = slices.DeleteFunc(c.parkedWorksetCollections, func(old submitResultRuntimeIdentity) bool { return old.TaskID == identity.TaskID })
	c.parkedWorksetCollections = append(c.parkedWorksetCollections, identity)
	c.wrapUpMu.Unlock()
	c.startWorkflowBudgetDrain(errProviderRecoveryWallClock.Error())
}

// Provider cooldowns consume run duration, while explicit runtime idle (page
// dwell and browser verification) does not. Long quota waits need a timer in
// addition to the usual step-boundary budget checks.
func (a providerRequestAdmission) quotaWaitContext(ctx context.Context) (context.Context, context.CancelFunc) {
	owner := a.c.tokenBudgetRoot()
	if owner != nil {
		if limit := owner.Budget().Limits().MaxWallClock; limit > 0 {
			return owner.runIdle.WithTimeout(ctx, limit-owner.runBudgetElapsed())
		}
	}
	return ctx, func() {}
}

type providerQuotaJournal struct{ c *Coordinator }

// This metadata event does not transition a task: the same attempt is waiting
// for its next model step, and completed tool effects remain untouched.
type providerQuotaState struct {
	Identity string    `json:"identity"`
	Until    time.Time `json:"until"`
}

// ProviderQuotaCooldownFromEvent reads the identity and deadline saved by the
// provider quota journal. A zero deadline clears the identity's cooldown.
func ProviderQuotaCooldownFromEvent(event RunEvent) (identity string, until time.Time, err error) {
	if event.Type != string(EventProviderQuotaCooldown) {
		return "", time.Time{}, fmt.Errorf("unexpected provider quota event type %q", event.Type)
	}
	var state providerQuotaState
	if err := json.Unmarshal(event.Payload, &state); err != nil {
		return "", time.Time{}, fmt.Errorf("decode provider quota cooldown: %w", err)
	}
	return state.Identity, state.Until, nil
}

func (s providerQuotaJournal) Load(ctx context.Context, identity string) (time.Time, error) {
	if !s.c.hasDurableEventJournal() {
		return time.Time{}, nil
	}
	events, err := queryJournalEvents(ctx, s.c.EventJournal(), EventQuery{Types: []string{string(EventProviderQuotaCooldown)}, BranchID: s.c.activeBranchID()})
	if err != nil {
		return time.Time{}, err
	}
	var until time.Time
	for _, event := range events {
		var state providerQuotaState
		if err := json.Unmarshal(event.Payload, &state); err != nil {
			return until, fmt.Errorf("decode provider quota cooldown: %w", err)
		}
		if state.Identity == identity {
			until = state.Until
		}
	}
	return until, nil
}

func (s providerQuotaJournal) Save(ctx context.Context, identity string, until time.Time) error {
	if s.c.hasDurableEventJournal() {
		payload, err := json.Marshal(providerQuotaState{Identity: identity, Until: until})
		if err != nil {
			return err
		}
		_, err = s.c.EventJournal().Append(ctx, RunEvent{Type: string(EventProviderQuotaCooldown), Actor: "runtime", BranchID: s.c.activeBranchID(), RunID: s.c.executionRunID, Payload: payload})
		if err != nil {
			return err
		}
	}
	message := "Ollama quota cooldown cleared; continuing model requests"
	if !until.IsZero() {
		message = "Ollama quota limited; next check at " + until.UTC().Format(time.RFC3339)
	}
	s.c.report(s.c.newEvent("provider_quota").withMessage(message))
	return nil
}
