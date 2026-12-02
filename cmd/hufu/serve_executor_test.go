package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kjelly/hufu/internal/webui"
)

func TestWebExecutorCommands(t *testing.T) {
	target := webui.ResumeTarget{Team: "review", BranchID: "branch", RunID: "source"}
	for _, tc := range []struct {
		name      string
		wantArgs  []string
		wantError string
		wantExit  int
	}{
		{
			name: "initial", wantArgs: []string{"run", "--team=review", "--unattended", "--output=json",
				"--event-format=jsonl", "--max-duration=3600", "--", "inspect the change"},
		},
		{
			name: "resume", wantArgs: []string{"resume", "--team=review", "--branch=branch", "--run=source",
				"--unattended", "--output=json", "--event-format=jsonl", "--max-duration=3600"},
		},
		{
			name: "preflight", wantArgs: []string{"resume", "--team=review", "--branch=branch", "--run=source",
				"--dry-run", "--output=json"},
		},
		{
			name: "preflight exits nonzero", wantArgs: []string{"resume", "--team=review", "--branch=branch", "--run=source",
				"--dry-run", "--output=json"}, wantError: "preflight refused", wantExit: 3,
		},
		{
			name: "preflight invalid stdout", wantArgs: []string{"resume", "--team=review", "--branch=branch", "--run=source",
				"--dry-run", "--output=json"}, wantError: "invalid JSON response",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := t.TempDir()
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("HUFU_WEB_TEST_BINARY", exe)
			t.Setenv("HUFU_WEB_TEST_MODE", tc.name)
			t.Setenv("HUFU_WEB_TEST_PROJECT", project)
			t.Setenv("HUFU_WEB_TEST_ARGS", strings.Join(tc.wantArgs, "\n"))
			t.Setenv(webPasswordEnv, "test-password-not-for-child")
			launcher := filepath.Join(project, "hufu-fixture")
			if err := os.WriteFile(launcher, []byte("#!/bin/sh\nexec \"$HUFU_WEB_TEST_BINARY\" -test.run='^TestWebExecutorHelperProcess$' -- \"$@\"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			cli := webCLI{executable: launcher, project: project}
			var updates []webui.Update
			update := func(u webui.Update) { updates = append(updates, u) }
			var result webui.RunResult
			switch tc.name {
			case "initial":
				result, err = cli.RunInitial(t.Context(), webui.Job{Team: target.Team, Prompt: "inspect the change"}, update)
			case "resume":
				result, err = cli.RunResume(t.Context(), target, update)
			default:
				err = cli.PreflightResume(t.Context(), target)
			}
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) || strings.Contains(err.Error(), "fixture-secret") {
					t.Fatalf("unexpected preflight error = %v", err)
				}
				if tc.wantExit != 0 {
					exit, ok := errors.AsType[*exec.ExitError](err)
					if !ok || exit.ExitCode() != tc.wantExit {
						t.Fatalf("preflight exit = %v", err)
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "initial" || tc.name == "resume" {
				if result.InvocationID != "new-inv" || result.Outcome != "partial" || result.StopReason != "budget_exceeded" ||
					strings.Contains(result.Result, "fixture-secret") || !slices.Equal(updates, []webui.Update{
					{InvocationID: "new-inv", Progress: "invocation_identity"},
				}) {
					t.Fatalf("result = %+v, updates = %+v", result, updates)
				}
			}
		})
	}
}

func TestWebExecutorHelperProcess(t *testing.T) {
	mode := os.Getenv("HUFU_WEB_TEST_MODE")
	if mode == "" {
		return
	}
	index := slices.Index(os.Args, "--")
	args := strings.Split(os.Getenv("HUFU_WEB_TEST_ARGS"), "\n")
	dir, err := os.Getwd()
	_, leaked := os.LookupEnv(webPasswordEnv)
	if err != nil || dir != os.Getenv("HUFU_WEB_TEST_PROJECT") || leaked || index == -1 || !slices.Equal(os.Args[index+1:], args) {
		_, _ = fmt.Fprintln(os.Stderr, "unexpected child argv, directory or environment")
		os.Exit(2)
	}
	switch mode {
	case "initial", "resume":
		_, _ = fmt.Fprintln(os.Stderr, `{"type":"invocation_identity","invocation_id":"new-inv"}`)
		_, _ = fmt.Fprintln(os.Stdout, `{"invocation_id":"new-inv","outcome":"partial","stop_reason":"budget_exceeded","result":"Authorization: Bearer fixture-secret"}`)
		os.Exit(7)
	case "preflight exits nonzero":
		_, _ = fmt.Fprintln(os.Stdout, `{"valid":true}`)
		_, _ = fmt.Fprintln(os.Stderr, strings.Repeat("x", 8192))
		_, _ = io.WriteString(os.Stderr, "preflight refused: Authorization: Bearer fixture-secret")
		os.Exit(3)
	case "preflight invalid stdout":
		_, _ = fmt.Fprintln(os.Stdout, `not JSON`)
		os.Exit(0)
	default:
		_, _ = fmt.Fprintln(os.Stdout, `{"branch":"branch","resumable":1}`)
		os.Exit(0)
	}
}
