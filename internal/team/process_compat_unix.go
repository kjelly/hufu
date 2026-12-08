//go:build !windows

package team

import (
	"syscall"

	"github.com/kjelly/hufu/internal/team/process"
)

func signalProcessGroup(pgid int, signal syscall.Signal) error {
	return process.SignalProcessGroup(pgid, signal)
}
