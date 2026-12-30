//go:build linux || darwin

package tools

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/sshpolicy"
	"github.com/kjelly/hufu/internal/utils"
)

// SSHRead binds a single declared read across the policy gate, hooks and
// handler. Only a successful restricted handler can supply its observation.
type SSHRead struct {
	input     string
	lines     int
	output    string
	completed bool
	truncated bool
	exitCode  int
	cause     error
}

type sshReadKey struct{}

func BindSSHRead(ctx context.Context, input string, lines int) (context.Context, *SSHRead) {
	r := &SSHRead{input: input, lines: lines}
	return context.WithValue(ctx, sshReadKey{}, r), r
}

func boundSSHRead(ctx context.Context) *SSHRead {
	r, _ := ctx.Value(sshReadKey{}).(*SSHRead)
	return r
}

func IsBoundSSHRead(ctx context.Context, tool fantasy.AgentTool, input string) bool {
	r := boundSSHRead(ctx)
	return r != nil && r.input == input && tool != nil && IsBuiltInTool(tool) && tool.Info().Name == "ssh"
}

func (r *SSHRead) Observation() (string, bool, error) {
	if !r.completed {
		return "", false, fmt.Errorf("restricted SSH read lacks a successful handler result")
	}
	return r.output, r.truncated, nil
}

func (r *SSHRead) validate(input string, op sshpolicy.OperationSpec) error {
	if r != nil && (op.Mode != sshpolicy.OperationModeReadOnly || r.input != input || r.lines <= 0) {
		return fmt.Errorf("restricted SSH read differs from the admitted operation")
	}
	return nil
}

const sshReadBytes = 64 << 10

// Drain both pipes even after exceeding the result budget. Keep a second
// window for masking before trimming. Never expose a leading fragment whose
// credential name may have fallen outside the capture window.
func captureSSHStream(src io.Reader, bounded bool) (string, bool) {
	var buf bytes.Buffer
	if !bounded {
		_, _ = io.Copy(&buf, src)
		return buf.String(), false
	}
	dropped := false
	for {
		_, err := io.CopyN(&buf, src, sshReadBytes)
		if buf.Len() > 2*sshReadBytes {
			buf.Next(sshReadBytes)
			dropped = true
		}
		if err != nil {
			break
		}
	}
	if dropped {
		if i := bytes.IndexByte(buf.Bytes(), '\n'); i >= 0 {
			buf.Next(i + 1)
		} else {
			buf.Reset()
		}
	}
	return buf.String(), dropped
}

func (r *SSHRead) Failure() (int, error) { return r.exitCode, r.cause }

func (r *SSHRead) finish(stdout, stderr string) fantasy.ToolResponse {
	r.output = r.limit(stdout, stderr, false)
	r.completed = true
	return fantasy.NewTextResponse(r.output)
}

func (r *SSHRead) failure(stdout, stderr string, code int, cause error) fantasy.ToolResponse {
	r.exitCode, r.cause = code, cause
	text := r.limit(stdout, stderr, true)
	if r.truncated {
		const marker = "[truncated] "
		text = marker + sshReadSuffix(text, sshReadBytes-len(marker))
	}
	return fantasy.NewTextErrorResponse(text)
}

func sshReadSuffix(text string, n int) string {
	if len(text) <= n {
		return text
	}
	text = text[len(text)-n:]
	for len(text) > 0 && !utf8.RuneStart(text[0]) {
		text = text[1:]
	}
	return text
}

// limit bounds each stream after masking, before the display formatter shortens
// individual lines. Both streams share the byte budget. The one that answers
// the read goes first, so a banner or client warning cannot displace it.
func (r *SSHRead) limit(stdout, stderr string, failed bool) string {
	const label = "STDERR:\n"
	if failed {
		stderr = r.trim(stderr, sshReadBytes)
		stdout = r.trim(stdout, sshReadBytes-len(stderr)-len(label)-1)
	} else {
		stdout = r.trim(stdout, sshReadBytes)
		stderr = r.trim(stderr, sshReadBytes-len(stdout)-len(label)-1)
	}
	if stdout == "" || stderr == "" {
		return stdout + stderr
	}
	return stdout + "\n" + label + stderr
}

func (r *SSHRead) trim(text string, size int) string {
	// Removing control sequences can join a credential name to its value.
	text = utils.RedactSecrets(strings.TrimSuffix(utils.SanitizeTerminalText(text), "\n"))
	if size = max(size, 0); len(text) > size {
		text = sshReadSuffix(text, size)
		r.truncated = true
	}
	lines := strings.Split(text, "\n")
	if len(lines) > r.lines {
		text = strings.Join(lines[len(lines)-r.lines:], "\n")
		r.truncated = true
	}
	return text
}
