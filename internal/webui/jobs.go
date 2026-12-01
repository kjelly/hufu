package webui

import "time"

type jobState string

const (
	queued      jobState = "queued"
	running     jobState = "running"
	waiting     jobState = "waiting"
	cancelling  jobState = "cancelling"
	finished    jobState = "finished"
	failed      jobState = "failed"
	cancelled   jobState = "cancelled"
	interrupted jobState = "interrupted"
)

func (s jobState) terminal() bool {
	switch s {
	case finished, failed, cancelled, interrupted:
		return true
	default:
		return false
	}
}

type Job struct {
	ID                  string    `json:"id"`
	Team                string    `json:"team"`
	Prompt              string    `json:"prompt"`
	State               jobState  `json:"state"`
	Acknowledged        bool      `json:"acknowledged"`
	CreatedAt           time.Time `json:"created_at"`
	StartedAt           time.Time `json:"started_at,omitzero"`
	NotBefore           time.Time `json:"not_before,omitzero"`
	WaitCount           int       `json:"wait_count"`
	InitialInvocationID string    `json:"initial_invocation_id,omitempty"`
	InvocationID        string    `json:"invocation_id,omitempty"`
	RunID               string    `json:"run_id,omitempty"`
	BranchID            string    `json:"branch_id,omitempty"`
	Progress            string    `json:"progress,omitempty"`
	Outcome             string    `json:"outcome,omitempty"`
	Result              string    `json:"result,omitempty"`
}

type Update struct {
	InvocationID string
	Progress     string
}
