// Package process provides cross-platform process-tree supervision and durable process identity checks.
package process

// ProcessIdentity captures verifiable OS process attributes across restarts.
type ProcessIdentity struct {
	PID       int    `json:"pid,omitempty"`
	PGID      int    `json:"pgid,omitempty"`
	StartTime int64  `json:"start_time,omitempty"`
	StartStr  string `json:"start_str,omitempty"`
	ExecPath  string `json:"exec_path,omitempty"`
}
