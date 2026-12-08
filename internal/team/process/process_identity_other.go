//go:build !linux && !darwin
// +build !linux,!darwin

package process

import "fmt"

// GetIdentity captures durable process identity attributes for pid.
func GetIdentity(pid int) (*ProcessIdentity, error) {
	if pid <= 0 {
		return nil, fmt.Errorf("invalid pid: %d", pid)
	}
	return &ProcessIdentity{PID: pid}, nil
}

// GetTerminalLaunchIdentity captures only the process-group ownership needed
// for immediate launch custody. Durable identity validation remains separate.
func GetTerminalLaunchIdentity(pid int) (*ProcessIdentity, error) {
	if pid <= 0 {
		return nil, fmt.Errorf("invalid pid: %d", pid)
	}
	return nil, fmt.Errorf("terminal process-group custody is unsupported on this platform")
}

// VerifyIdentity checks whether expected still matches the live OS process.
func VerifyIdentity(expected *ProcessIdentity) (bool, error) {
	// This build has no reliable process-start identity primitive. Treat every
	// restored live PID as unverifiable rather than risking PID-reuse damage.
	return false, nil
}
