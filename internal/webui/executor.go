package webui

import (
	"context"
	"time"
)

// Executor owns the CLI subprocess and read-only runtime boundaries.
type Executor interface {
	RunInitial(context.Context, Job, func(Update)) (RunResult, error)
	PreflightResume(context.Context, ResumeTarget) error
	RunResume(context.Context, ResumeTarget, func(Update)) (RunResult, error)
	// An empty invocation ID only probes the workspace lease.
	InspectInvocation(ctx context.Context, team, invocationID string) (InvocationStatus, error)
}

type ResumeTarget struct {
	Team, BranchID, RunID string
}

type InvocationState string

const (
	InvocationLeaseBusy  InvocationState = "lease_busy"
	InvocationNotFound   InvocationState = "not_found"
	InvocationUnfinished InvocationState = "unfinished"
	InvocationFinished   InvocationState = "finished"
)

type InvocationStatus struct {
	State                       InvocationState
	RunID, BranchID             string
	Outcome, StopReason, Result string
	QuotaCooldownUntil          time.Time
}

type RunResult struct {
	InvocationID, Outcome, StopReason, Result string
}
