package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/kjelly/hufu/internal/processutil"
	"github.com/kjelly/hufu/internal/utils"
	"github.com/kjelly/hufu/internal/webui"
)

var _ webui.Executor = webCLI{}

type webCLI struct {
	executable string
	project    string
}

func (c webCLI) command(ctx context.Context, args []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, c.executable, args...)
	cmd.Dir = c.project
	cmd.Env = slices.DeleteFunc(os.Environ(), func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		return strings.EqualFold(key, webPasswordEnv)
	})
	return cmd
}

func (c webCLI) teams(ctx context.Context) ([]string, error) {
	data, err := c.results(ctx, []string{"list", "--output", "json"})
	if err != nil {
		return nil, err
	}
	var teams []struct{ Name string }
	if err = json.Unmarshal(data, &teams); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(teams))
	for _, team := range teams {
		names = append(names, team.Name)
	}
	return names, nil
}

func (c webCLI) results(ctx context.Context, args []string) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := c.command(ctx, args)
	stdout := webOutput{limit: 32 << 20}
	stderr := webOutput{limit: 4 << 10}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := processutil.RunContextCommand(cmd, 2*time.Second); err != nil {
		return nil, webCommandError(err, stderr.buffer.String())
	}
	// The list command emits no stdout if discovery finds zero teams.
	if stdout.buffer.Len() == 0 && len(args) > 0 && args[0] == "list" {
		return json.RawMessage("[]"), nil
	}
	if stdout.truncated || !json.Valid(stdout.buffer.Bytes()) {
		return nil, errors.New("received an oversized or invalid JSON response from hufu")
	}
	return stdout.buffer.Bytes(), nil
}

func (c webCLI) RunInitial(ctx context.Context, job webui.Job, update func(webui.Update)) (webui.RunResult, error) {
	return c.run(ctx, []string{"run", "--team=" + job.Team, "--unattended", "--output=json",
		"--event-format=jsonl", "--max-duration=3600", "--", job.Prompt}, update)
}

func (c webCLI) PreflightResume(ctx context.Context, target webui.ResumeTarget) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := c.command(ctx, append(webResumeArgs(target), "--dry-run", "--output=json"))
	stdout := webOutput{limit: 16 << 20}
	var stderr webProgress
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := processutil.RunContextCommand(cmd, 2*time.Second)
	stderr.consume()
	if err == nil && (stdout.truncated || !json.Valid(stdout.buffer.Bytes())) {
		err = errors.New("received an oversized or invalid JSON response from hufu")
	}
	if err != nil {
		return fmt.Errorf("preflight Web resume: %w", webCommandError(err, stderr.last))
	}
	return nil
}

func (c webCLI) RunResume(ctx context.Context, target webui.ResumeTarget, update func(webui.Update)) (webui.RunResult, error) {
	return c.run(ctx, append(webResumeArgs(target), "--unattended", "--output=json",
		"--event-format=jsonl", "--max-duration=3600"), update)
}

func webResumeArgs(target webui.ResumeTarget) []string {
	return []string{"resume", "--team=" + target.Team, "--branch=" + target.BranchID, "--run=" + target.RunID}
}

func (c webCLI) run(ctx context.Context, args []string, update func(webui.Update)) (webui.RunResult, error) {
	cmd := c.command(ctx, args)
	stdout := webOutput{limit: 16 << 20}
	stderr := webProgress{update: update}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := processutil.RunContextCommand(cmd, 2*time.Second)
	stderr.consume()
	var output jsonRunOutput
	if !stdout.truncated && json.Unmarshal(stdout.buffer.Bytes(), &output) == nil && output.Outcome != "" {
		return webui.RunResult{
			InvocationID: output.InvocationID, Outcome: output.Outcome,
			StopReason: output.StopReason, Result: webRunResult(output.Result),
		}, nil
	}
	if err == nil {
		err = errors.New("hufu exited without a valid run outcome")
	}
	return webui.RunResult{}, fmt.Errorf("execute Web run: %w", webCommandError(err, stderr.last))
}

func webRunResult(result string) string {
	result = utils.RedactSecrets(result)
	if len(result) > 64<<10 {
		return "The saved response is available in History."
	}
	return result
}

func webCommandError(err error, detail string) error {
	detail = strings.TrimSpace(utils.RedactSecrets(detail))
	if detail == "" {
		return err
	}
	return fmt.Errorf("%w: %s", err, detail)
}

type webOutput struct {
	buffer    bytes.Buffer
	limit     int
	truncated bool
}

func (b *webOutput) Write(p []byte) (int, error) {
	length := min(len(p), b.limit-b.buffer.Len())
	_, _ = b.buffer.Write(p[:length])
	b.truncated = b.truncated || length < len(p)
	return len(p), nil
}

type webProgress struct {
	line   []byte
	skip   bool
	last   string
	update func(webui.Update)
}

func (p *webProgress) Write(data []byte) (int, error) {
	size := len(data)
	for len(data) > 0 {
		line, rest, newline := bytes.Cut(data, []byte{'\n'})
		if !p.skip && len(p.line)+len(line) <= 64<<10 {
			p.line = append(p.line, line...)
		} else {
			p.skip = true
		}
		if newline {
			p.consume()
		}
		data = rest
	}
	return size, nil
}

func (p *webProgress) consume() {
	defer func() { p.line, p.skip = p.line[:0], false }()
	if p.skip {
		return
	}
	var event jsonStatusEvent
	if json.Unmarshal(p.line, &event) != nil || event.Type == "" {
		if line := strings.TrimSpace(string(p.line)); line != "" && len(line) <= 4096 {
			p.last = utils.RedactSecrets(line)
		}
		return
	}
	if event.Message != "" && len(event.Message) <= 4096 {
		p.last = utils.RedactSecrets(event.Message)
	}
	progress := strings.TrimSpace(strings.Join([]string{event.Type, event.Agent, event.TodoID}, " "))
	if p.update != nil {
		p.update(webui.Update{InvocationID: event.InvocationID, Progress: utils.RedactSecrets(progress)})
	}
}
