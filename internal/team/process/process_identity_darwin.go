//go:build darwin
// +build darwin

package process

import (
	"bytes"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

// GetIdentity captures durable process identity attributes for pid.
func GetIdentity(pid int) (*ProcessIdentity, error) {
	if pid <= 0 {
		return nil, fmt.Errorf("invalid pid: %d", pid)
	}
	pgid, _ := syscall.Getpgid(pid)

	cmd := exec.Command("ps", "-o", "lstart=", "-p", strconv.Itoa(pid))
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	startStr := strings.TrimSpace(out.String())
	if startStr == "" {
		return nil, fmt.Errorf("empty start time for pid %d", pid)
	}

	return &ProcessIdentity{
		PID:      pid,
		PGID:     pgid,
		StartStr: startStr,
	}, nil
}

// GetTerminalLaunchIdentity captures only the process-group ownership needed
// for immediate launch custody. Durable identity validation remains separate.
func GetTerminalLaunchIdentity(pid int) (*ProcessIdentity, error) {
	if pid <= 0 {
		return nil, fmt.Errorf("invalid pid: %d", pid)
	}
	pgid, err := syscall.Getpgid(pid)
	if err != nil {
		return nil, err
	}
	if pgid != pid {
		return nil, fmt.Errorf("leader PID %d does not own process group %d", pid, pgid)
	}
	return &ProcessIdentity{PID: pid, PGID: pgid}, nil
}

// VerifyIdentity checks whether expected still matches the live OS process.
func VerifyIdentity(expected *ProcessIdentity) (bool, error) {
	if expected == nil || expected.PID <= 0 || expected.PGID <= 0 || expected.StartStr == "" {
		return false, nil
	}
	current, err := GetIdentity(expected.PID)
	if err != nil {
		return false, nil
	}
	if expected.PGID > 0 && current.PGID != expected.PGID {
		return false, nil
	}
	if expected.StartStr != "" && current.StartStr != "" && expected.StartStr != current.StartStr {
		return false, nil
	}
	return true, nil
}
