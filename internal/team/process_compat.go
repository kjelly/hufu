package team

import "github.com/kjelly/hufu/internal/team/process"

// ProcessSpec describes one external-provider process to start.
type ProcessSpec = process.ProcessSpec

// ProcessHandle identifies one started process for tree lifecycle calls.
type ProcessHandle = process.ProcessHandle

// ProcessSupervisor manages reliable process-tree startup and termination.
type ProcessSupervisor = process.ProcessSupervisor

// ProcessIdentity captures verifiable OS process attributes across restarts.
type ProcessIdentity = process.ProcessIdentity

// ErrProcessSupervisorUnsupported reports missing process-tree cleanup support.
var ErrProcessSupervisorUnsupported = process.ErrProcessSupervisorUnsupported

// NewProcessSupervisor returns this platform's ProcessSupervisor implementation.
func NewProcessSupervisor() ProcessSupervisor {
	return process.NewProcessSupervisor()
}

func getProcessIdentity(pid int) (*ProcessIdentity, error) {
	return process.GetIdentity(pid)
}

func getTerminalLaunchIdentity(pid int) (*ProcessIdentity, error) {
	return process.GetTerminalLaunchIdentity(pid)
}

func verifyProcessIdentity(expected *ProcessIdentity) (bool, error) {
	return process.VerifyIdentity(expected)
}
