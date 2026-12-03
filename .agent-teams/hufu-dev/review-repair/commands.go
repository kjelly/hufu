package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/kjelly/hufu/internal/processutil"
)

const maxCommandOutput = 2 << 20

type boundedOutput struct {
	buffer    bytes.Buffer
	limit     int
	truncated bool
}

func (b *boundedOutput) Write(p []byte) (int, error) {
	count := len(p)
	if left := b.limit - b.buffer.Len(); count > left {
		b.truncated = true
		p = p[:left]
	}
	_, err := b.buffer.Write(p)
	return count, err
}

func command(ctx context.Context, dir string, env []string, binary string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir = dir
	cmd.Env = env
	stdout := &boundedOutput{limit: maxCommandOutput}
	stderr := &boundedOutput{limit: 2500}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := processutil.RunContextCommand(cmd, 500*time.Millisecond); err != nil {
		detail := strings.TrimSpace(stderr.buffer.String())
		if detail == "" {
			detail = err.Error()
		}
		return stdout.buffer.Bytes(), fmt.Errorf("%s %s: %s", filepath.Base(binary), args[0], detail)
	}
	if stdout.truncated {
		return nil, fmt.Errorf("%s %s returned too much data", filepath.Base(binary), args[0])
	}
	return stdout.buffer.Bytes(), nil
}

func ghJSON(ctx context.Context, destination any, args ...string) error {
	body, err := command(ctx, "", append(os.Environ(), "GH_PROMPT_DISABLED=1"), "gh", args...)
	if err != nil {
		return err
	}
	return json.Unmarshal(body, destination)
}

// The operator selects the code by checking out the PR head before invoking Hufu.
func verifyCheckout(ctx context.Context, project, head string) error {
	if !filepath.IsAbs(project) {
		return fmt.Errorf("review repair requires a local checkout of the PR head")
	}
	root, err := command(ctx, project, nil, "git", "rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}
	resolved, err := filepath.EvalSymlinks(project)
	if err != nil {
		return err
	}
	if strings.TrimSuffix(string(root), "\n") != resolved {
		return fmt.Errorf("review repair requires the Git worktree root")
	}
	actual, err := command(ctx, project, nil, "git", "rev-parse", "--verify", "HEAD")
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(actual)) != head {
		return fmt.Errorf("this checkout is not at the PR head %s; use the PR branch and rerun the same command", head)
	}
	return nil
}
