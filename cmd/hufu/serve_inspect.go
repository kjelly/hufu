package main

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/kjelly/hufu/internal/team"
	"github.com/kjelly/hufu/internal/webui"
	"github.com/kjelly/hufu/internal/workspace"
)

func (c webCLI) InspectInvocation(ctx context.Context, teamName, invocationID string) (webui.InvocationStatus, error) {
	missing := webui.InvocationStatus{State: webui.InvocationNotFound}
	stateRoot, err := workspace.DefaultStateRoot()
	if err != nil {
		return webui.InvocationStatus{}, fmt.Errorf("resolve Web workspace state root: %w", err)
	}
	manager, err := workspace.NewManager(stateRoot)
	if err != nil {
		return webui.InvocationStatus{}, fmt.Errorf("open Web workspace manager: %w", err)
	}
	res, err := manager.Resolve(ctx, workspace.ResolveRequest{
		StartDir: c.project, TeamName: teamName, Mode: workspace.ResolveExisting,
	})
	if errors.Is(err, workspace.ErrNotFound) {
		return missing, nil
	}
	if err != nil {
		return webui.InvocationStatus{}, fmt.Errorf("resolve Web workspace: %w", err)
	}
	if !res.Managed || res.WouldCreate {
		return missing, nil
	}
	lease, err := workspace.AcquireWorkspaceLocks(stateRoot, []string{res.WorkspaceID})
	if errors.Is(err, workspace.ErrBusy) {
		return webui.InvocationStatus{State: webui.InvocationLeaseBusy}, nil
	}
	if err != nil {
		return webui.InvocationStatus{}, fmt.Errorf("probe Web workspace lease: %w", err)
	}
	if err := lease.Close(); err != nil {
		return webui.InvocationStatus{}, fmt.Errorf("release Web workspace lease probe: %w", err)
	}
	if invocationID == "" {
		return missing, nil
	}
	store, err := team.OpenEventStoreReadOnly(res.ControlRoot)
	if errors.Is(err, os.ErrNotExist) {
		return missing, nil
	}
	if err != nil {
		return webui.InvocationStatus{}, fmt.Errorf("open Web invocation journal: %w", err)
	}
	defer func() { _ = store.Close() }()
	return inspectWebInvocation(store, invocationID)
}

func inspectWebInvocation(store *team.EventStore, invocationID string) (webui.InvocationStatus, error) {
	events, err := store.QueryEvents(team.EventQuery{
		Types: []string{string(team.EventRunStarted), string(team.EventRunFinished)},
	})
	if err != nil {
		return webui.InvocationStatus{}, fmt.Errorf("query Web invocation: %w", err)
	}

	status := webui.InvocationStatus{State: webui.InvocationNotFound}
	for _, event := range slices.Backward(events) {
		if event.InvocationID != invocationID {
			continue
		}
		if event.Type == string(team.EventRunFinished) {
			var payload team.RunFinishedEventPayload
			if err := json.Unmarshal(event.Payload, &payload); err != nil {
				return webui.InvocationStatus{}, fmt.Errorf("decode Web invocation outcome: %w", err)
			}
			until, err := webInvocationCooldown(store, event.RunID)
			if err != nil {
				return webui.InvocationStatus{}, err
			}
			return webui.InvocationStatus{
				State: webui.InvocationFinished, RunID: event.RunID, BranchID: event.BranchID,
				Outcome: string(payload.Outcome), StopReason: string(payload.StopReason),
				Result: webRunResult(payload.Response), QuotaCooldownUntil: until,
			}, nil
		}
		if status.State == webui.InvocationNotFound {
			status = webui.InvocationStatus{
				State: webui.InvocationUnfinished, RunID: event.RunID, BranchID: event.BranchID,
			}
		}
	}
	return status, nil
}

func webInvocationCooldown(store *team.EventStore, runID string) (time.Time, error) {
	events, err := store.QueryEvents(team.EventQuery{
		RunID: runID, Types: []string{string(team.EventProviderQuotaCooldown)},
	})
	if err != nil {
		return time.Time{}, fmt.Errorf("query Web invocation cooldown: %w", err)
	}
	deadlines := make(map[string]time.Time)
	for _, event := range events {
		identity, until, err := team.ProviderQuotaCooldownFromEvent(event)
		if err != nil {
			return time.Time{}, fmt.Errorf("read Web invocation cooldown: %w", err)
		}
		deadlines[identity] = until
	}
	var latest time.Time
	for _, until := range deadlines {
		if until.After(latest) {
			latest = until
		}
	}
	return latest, nil
}
