package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/kjelly/hufu/internal/fsutil"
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

func serveWeb(ctx context.Context, diagnostics io.Writer, host string, port int, acknowledge bool) (resultErr error) {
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
	listener, err := new(net.ListenConfig).Listen(ctx, network, address)
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close() }()
	commands := webCLI{executable: executable, project: project}
	handler, err := webui.New(ctx, webui.Options{
		StateDir: dir, ProjectRoot: project, Password: password, Acknowledge: acknowledge,
		Commands: webui.Commands{Teams: commands.teams, Results: commands.results, Executor: commands},
	})
	if err != nil {
		return err
	}
	defer func() {
		cancel()
		resultErr = errors.Join(resultErr, handler.Wait())
	}()
	server := &http.Server{
		Handler: handler, ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 15 * time.Second, WriteTimeout: 40 * time.Second, IdleTimeout: time.Minute,
	}
	shutdown := context.AfterFunc(ctx, func() { _ = server.Close() })
	defer func() {
		shutdown()
		_ = server.Close()
	}()
	go func() {
		<-handler.Done()
		cancel()
	}()
	_, _ = fmt.Fprintf(diagnostics, "Hufu Web is listening at http://%s\n", listener.Addr())
	err = server.Serve(listener)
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
