package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/kjelly/hufu/internal/fsutil"
	"github.com/kjelly/hufu/internal/processutil"
	"github.com/kjelly/hufu/internal/utils"
	"github.com/kjelly/hufu/internal/webui"
	"github.com/kjelly/hufu/internal/workspace"
)

const webPasswordEnv = "HUFU_WEB_PASSWORD"

func newServeCommand() *cobra.Command {
	var host string
	var port int
	var acknowledge bool
	command := &cobra.Command{
		Use: "serve", Short: "Serve the current project's personal Web console",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return serveWeb(ctx, cmd.ErrOrStderr(), host, port, acknowledge)
		},
	}
	command.Flags().StringVar(&host, "host", "127.0.0.1", "IPv4 or IPv6 address to listen on")
	command.Flags().IntVar(&port, "port", 8484, "HTTP port for the Web console")
	command.Flags().BoolVar(&acknowledge, "acknowledge-interrupted", false, "Enable new Web tasks after confirming a previous interrupted run has stopped")
	return command
}

func serveWeb(ctx context.Context, diagnostics io.Writer, host string, port int, acknowledge bool) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	password := os.Getenv(webPasswordEnv)
	if len(password) < 16 {
		return fmt.Errorf("%s must contain at least 16 characters", webPasswordEnv)
	}
	network, address, err := webListenAddress(host, port)
	if err != nil {
		return err
	}
	project, err := workspace.DiscoverSubjectRoot(".")
	if err != nil {
		return err
	}
	root, err := workspace.DefaultStateRoot()
	if err != nil {
		return err
	}
	dir := filepath.Join(root, "web")
	if err = os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	lock, err := fsutil.TryLockExclusive(filepath.Join(dir, "serve.lock"))
	if err != nil {
		return fmt.Errorf("acquire personal Web server lock: %w", err)
	}
	defer func() { _ = lock.Close() }()
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	commands := webCLI{executable: executable, project: project}
	path := filepath.Join(dir, fmt.Sprintf("%x.json", sha256.Sum256([]byte(project))))
	handler, err := webui.New(ctx, path, password, webui.Commands{Teams: commands.teams, Results: commands.results, Run: commands.run}, acknowledge)
	if err != nil {
		return err
	}
	listener, err := new(net.ListenConfig).Listen(ctx, network, address)
	if err != nil {
		return err
	}
	server := &http.Server{
		Handler: handler, ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 15 * time.Second, WriteTimeout: 40 * time.Second, IdleTimeout: time.Minute,
	}
	shutdown := context.AfterFunc(ctx, func() { _ = server.Close() })
	defer shutdown()
	_, _ = fmt.Fprintf(diagnostics, "Hufu Web is listening at http://%s\n", listener.Addr())
	err = server.Serve(listener)
	cancel()
	handler.Wait()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func webListenAddress(host string, port int) (network, address string, err error) {
	if port < 1 || port > 65535 {
		return "", "", errors.New("port must be between 1 and 65535")
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return "", "", fmt.Errorf("--host must be an IPv4 or IPv6 address: %w", err)
	}
	ip = ip.Unmap()
	network = "tcp6"
	if ip.Is4() {
		network = "tcp4"
	}
	return network, net.JoinHostPort(ip.String(), strconv.Itoa(port)), nil
}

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
	if stdout.buffer.Len() == 0 && args[0] == "list" {
		return json.RawMessage("[]"), nil
	}
	if stdout.truncated || !json.Valid(stdout.buffer.Bytes()) {
		return nil, errors.New("received an oversized or invalid JSON response from hufu")
	}
	return stdout.buffer.Bytes(), nil
}

func (c webCLI) run(ctx context.Context, job webui.Job, update func(webui.Update)) (webui.RunResult, error) {
	cmd := c.command(ctx, []string{"run", "--team=" + job.Team, "--unattended", "--output=json",
		"--event-format=jsonl", "--max-duration=3600", "--", job.Prompt})
	stdout := webOutput{limit: 16 << 20}
	stderr := webProgress{update: update}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := processutil.RunContextCommand(cmd, 2*time.Second)
	var output jsonRunOutput
	if !stdout.truncated && json.Unmarshal(stdout.buffer.Bytes(), &output) == nil && output.Outcome != "" {
		result := utils.RedactSecrets(output.Result)
		if len(result) > 64<<10 {
			result = "The saved response is available in History."
		}
		return webui.RunResult{InvocationID: output.InvocationID, Outcome: output.Outcome, Result: result}, nil
	}
	if err == nil {
		err = errors.New("hufu exited without a valid run outcome")
	}
	return webui.RunResult{}, webCommandError(err, stderr.last)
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
		return
	}
	if event.Message != "" && len(event.Message) <= 4096 {
		p.last = utils.RedactSecrets(event.Message)
	}
	progress := strings.TrimSpace(strings.Join([]string{event.Type, event.Agent, event.TodoID}, " "))
	p.update(webui.Update{InvocationID: event.InvocationID, Progress: progress})
}
