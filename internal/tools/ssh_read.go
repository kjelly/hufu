//go:build linux || darwin

package tools

import (
	"context"
	"fmt"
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

// Bound after masking and before the model display formatter can shorten
// individual lines. Keep the most recent complete UTF-8 suffix.
func (r *SSHRead) finish(stdout, stderr string) fantasy.ToolResponse {
	text := utils.SanitizeTerminalText(stdout)
	if stderr != "" {
		text += "\nSTDERR:\n" + utils.SanitizeTerminalText(stderr)
	}
	text = strings.TrimSuffix(text, "\n")
	const maxBytes = 64 << 10
	if len(text) > maxBytes {
		text = text[len(text)-maxBytes:]
		for len(text) > 0 && !utf8.RuneStart(text[0]) {
			text = text[1:]
		}
		r.truncated = true
	}
	lines := strings.Split(text, "\n")
	if len(lines) > r.lines {
		text = strings.Join(lines[len(lines)-r.lines:], "\n")
		r.truncated = true
	}
	r.output = text
	r.completed = true
	return fantasy.NewTextResponse(text)
}
