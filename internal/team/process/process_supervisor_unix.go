//go:build !windows

package process

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"syscall"
	"time"
)

// unixProcessSupervisor uses a dedicated process group per §16.2's Unix
// recommendation: Setpgid on start makes the child its own group leader, so
// signaling -pgid reaches every descendant, not only the direct child.
type unixProcessSupervisor struct{}

func newPlatformProcessSupervisor() ProcessSupervisor { return unixProcessSupervisor{} }

type unixProcessHandle struct {
	cmd  *exec.Cmd
	pgid int
}

func (h *unixProcessHandle) Pid() int { return h.cmd.Process.Pid }

func (h *unixProcessHandle) Wait() error { return h.cmd.Wait() }

// GroupExists reports whether any process remains in the child's process group.
func (h *unixProcessHandle) GroupExists() (bool, error) {
	err := SignalProcessGroup(h.pgid, 0)
	if errors.Is(err, syscall.ESRCH) {
		return false, nil
	}
	return err == nil, err
}

// WaitAfterGroupKill polls until the process group exits or ctx expires.
func (h *unixProcessHandle) WaitAfterGroupKill(ctx context.Context) error {
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		exists, err := h.GroupExists()
		if !exists || err != nil {
			return err
		}
		live, err := unixProcessGroupHasLiveMember(h.pgid)
		if !live || err != nil {
			return err
		}
		select {
		case <-poll.C:
		case <-ctx.Done():
			return fmt.Errorf("process supervisor: process group %d did not exit: %w", h.pgid, ctx.Err())
		}
	}
}

func (unixProcessSupervisor) Start(_ context.Context, spec ProcessSpec) (ProcessHandle, error) {
	if len(spec.Argv) == 0 {
		return nil, fmt.Errorf("process supervisor: argv is required")
	}
	cmd := exec.Command(spec.Argv[0], spec.Argv[1:]...)
	cmd.Dir = spec.Dir
	cmd.Env = spec.Env
	cmd.Stdin = spec.Stdin
	cmd.Stdout = spec.Stdout
	cmd.Stderr = spec.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("process supervisor: start: %w", err)
	}
	return &unixProcessHandle{cmd: cmd, pgid: cmd.Process.Pid}, nil
}

func (unixProcessSupervisor) Interrupt(_ context.Context, handle ProcessHandle) error {
	return signalProcessTree(handle, syscall.SIGINT)
}

func (unixProcessSupervisor) TerminateTree(_ context.Context, handle ProcessHandle) error {
	return signalProcessTree(handle, syscall.SIGTERM)
}

func (unixProcessSupervisor) KillTree(_ context.Context, handle ProcessHandle) error {
	return signalProcessTree(handle, syscall.SIGKILL)
}

// SignalProcessGroup sends signal to every member of the given process group.
func SignalProcessGroup(pgid int, signal syscall.Signal) error {
	if pgid <= 0 {
		return errors.New("invalid process-group ID")
	}
	return syscall.Kill(-pgid, signal)
}

// signalProcessTree delegates to SignalProcessGroup, which signals -pgid so
// every descendant in the process group receives the signal.
func signalProcessTree(handle ProcessHandle, sig syscall.Signal) error {
	h, ok := handle.(*unixProcessHandle)
	if !ok || h == nil {
		return fmt.Errorf("process supervisor: invalid process handle")
	}
	if err := SignalProcessGroup(h.pgid, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("process supervisor: signal %v to process group %d: %w", sig, h.pgid, err)
	}
	return nil
}
