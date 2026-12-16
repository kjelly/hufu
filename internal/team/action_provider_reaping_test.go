//go:build unix

package team

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestCommandActionCancellationStopsDescendantsIncludingPTY(t *testing.T) {
	for _, pty := range []bool{false, true} {
		name := "shell"
		if pty {
			name = "pty"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			gate, marker := filepath.Join(root, "gate"), filepath.Join(root, "late-write")
			if err := unix.Mkfifo(gate, 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("HUFU_REAP_GATE", gate)
			t.Setenv("HUFU_REAP_MARKER", marker)
			// Only the descendant opens the FIFO. Start its write timer at
			// cancellation so a delayed test goroutine cannot cause a false failure.
			body := `(read -r start && sleep 0.1 && printf orphan > "$HUFU_REAP_MARKER") < "$HUFU_REAP_GATE" & wait`
			command := []string{"/bin/sh", "-c", body}
			if pty {
				if runtime.GOOS != "linux" {
					t.Skip("PTY fixture requires util-linux script")
				}
				t.Setenv("SHELL", "/bin/sh")
				script, err := exec.LookPath("script")
				if err != nil {
					t.Skip("util-linux script is unavailable")
				}
				command = []string{script, "--quiet", "--return", "--command", body, "/dev/null"}
			}
			provider := &commandActionProvider{capability: "demo", command: command}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			finished := make(chan error, 1)
			var workers sync.WaitGroup
			workers.Go(func() {
				_, err := provider.Execute(ctx, Action{Capability: "demo", Type: "apply"})
				finished <- err
			})
			defer func() { cancel(); workers.Wait() }()
			var trigger *os.File
			deadline := time.Now().Add(2 * time.Second)
			for {
				select {
				case err := <-finished:
					t.Fatalf("provider exited before its child was ready: %v", err)
				default:
				}
				// A nonblocking writer can connect only once the child is reading.
				f, err := os.OpenFile(gate, os.O_WRONLY|unix.O_NONBLOCK, 0)
				if err == nil {
					trigger = f
					defer trigger.Close()
					break
				}
				if !errors.Is(err, unix.ENXIO) {
					t.Fatal(err)
				}
				if time.Now().After(deadline) {
					t.Fatal("child never became ready")
				}
				time.Sleep(5 * time.Millisecond)
			}
			started := time.Now()
			cancel()
			// EPIPE means cancellation already closed the last reader.
			if _, err := trigger.WriteString("start\n"); err != nil && !errors.Is(err, unix.EPIPE) {
				t.Fatal(err)
			}
			select {
			case err := <-finished:
				if !errors.Is(err, context.Canceled) || time.Since(started) > 750*time.Millisecond {
					t.Fatalf("unbounded cancellation: elapsed=%s error=%v", time.Since(started), err)
				}
			case <-time.After(time.Second):
				t.Fatal("provider did not reap its command")
			}
			time.Sleep(150 * time.Millisecond)
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("descendant continued writing after cancellation: %v", err)
			}
		})
	}
}
