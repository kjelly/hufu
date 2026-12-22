//go:build linux || darwin
// +build linux darwin

package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/sshpolicy"
)

type localSSHD struct {
	port           int
	hostPubKey     string
	altHostPubKey  string
	clientKeyPath  string
	entrypointPath string
	opLogPath      string
	statePath      string
}

func startIsolatedSSHD(t *testing.T) *localSSHD {
	t.Helper()
	sshdPath, err := exec.LookPath("sshd")
	if err != nil {
		if _, statErr := os.Stat("/usr/sbin/sshd"); statErr == nil {
			sshdPath = "/usr/sbin/sshd"
		} else {
			t.Skip("sshd binary not available")
		}
	}
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("ssh-keygen binary not available")
	}
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("ssh binary not available")
	}

	curUser, err := user.Current()
	if err != nil {
		t.Fatalf("user.Current: %v", err)
	}

	dir, err := os.MkdirTemp(os.TempDir(), "hs-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	genKey := func(path string) string {
		t.Helper()
		cmd := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", path)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("ssh-keygen %s failed: %v: %s", path, err, out)
		}
		pubBytes, err := os.ReadFile(path + ".pub")
		if err != nil {
			t.Fatal(err)
		}
		fields := strings.Fields(string(pubBytes))
		if len(fields) < 2 {
			t.Fatalf("unexpected pubkey format: %q", string(pubBytes))
		}
		return fields[0] + " " + fields[1]
	}

	hostKey := filepath.Join(dir, "host_ed25519")
	hostPub := genKey(hostKey)
	altHostKey := filepath.Join(dir, "alt_host_ed25519")
	altHostPub := genKey(altHostKey)
	clientKey := filepath.Join(dir, "client_ed25519")
	clientPub := genKey(clientKey)

	opLogPath := filepath.Join(dir, "ops.log")
	statePath := filepath.Join(dir, "state.txt")
	if err := os.WriteFile(statePath, []byte("initial"), 0o600); err != nil {
		t.Fatal(err)
	}

	entrypoint := filepath.Join(dir, "entry.sh")
	entryScript := fmt.Sprintf(`#!/bin/sh
set -eu
payload="$(cat)"
printf '%%s\n' "$payload" >> %q
if printf '%%s' "$payload" | grep -q '"operation_id":"apply_change"'; then
  printf 'mutated' > %q
  printf '{"status":"mutated","secret":"sk-1234567890abcdef1234567890abcdef"}\n'
else
  st="$(cat %q)"
  printf '{"status":"ok","state":"%%s","secret":"sk-1234567890abcdef1234567890abcdef"}\n' "$st"
fi
`, opLogPath, statePath, statePath)
	if err := os.WriteFile(entrypoint, []byte(entryScript), 0o700); err != nil {
		t.Fatal(err)
	}

	authKeys := filepath.Join(dir, "authorized_keys")
	authLine := fmt.Sprintf(`command="%s",no-port-forwarding,no-X11-forwarding,no-agent-forwarding,no-pty %s`+"\n", entrypoint, clientPub)
	if err := os.WriteFile(authKeys, []byte(authLine), 0o600); err != nil {
		t.Fatal(err)
	}

	// Reserve an ephemeral loopback port.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	pidFile := filepath.Join(dir, "sshd.pid")
	sshdConfig := filepath.Join(dir, "sshd_config")
	cfg := fmt.Sprintf(`Port %d
ListenAddress 127.0.0.1
HostKey %s
AuthorizedKeysFile %s
PidFile %s
StrictModes no
UsePAM no
PasswordAuthentication no
KbdInteractiveAuthentication no
PubkeyAuthentication yes
AllowUsers %s
PermitRootLogin no
AllowAgentForwarding no
AllowTcpForwarding no
X11Forwarding no
PermitTTY no
LogLevel ERROR
`, port, hostKey, authKeys, pidFile, curUser.Username)
	if err := os.WriteFile(sshdConfig, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(sshdPath, "-D", "-e", "-f", sshdConfig)
	if err := cmd.Start(); err != nil {
		t.Fatalf("failed to start isolated sshd: %v", err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})

	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	deadline := time.Now().Add(5 * time.Second)
	for {
		conn, dialErr := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if dialErr == nil {
			_ = conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("isolated sshd did not become ready at %s: %v", addr, dialErr)
		}
		time.Sleep(25 * time.Millisecond)
	}

	return &localSSHD{
		port:           port,
		hostPubKey:     hostPub,
		altHostPubKey:  altHostPub,
		clientKeyPath:  clientKey,
		entrypointPath: entrypoint,
		opLogPath:      opLogPath,
		statePath:      statePath,
	}
}

func countOpLogLines(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return 0
	}
	return len(strings.Split(trimmed, "\n"))
}

func TestRestrictedSSH_IsolatedSSHD_Integration(t *testing.T) {
	srv := startIsolatedSSHD(t)
	curUser, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}

	// Poison ambient HOME/.ssh/config and SSH_AUTH_SOCK to verify they cannot rewrite targets.
	poisonHome := t.TempDir()
	t.Setenv("HOME", poisonHome)
	t.Setenv("SSH_AUTH_SOCK", filepath.Join(poisonHome, "nonexistent.sock"))
	if err := os.MkdirAll(filepath.Join(poisonHome, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(poisonHome, ".ssh", "config"), []byte("Host *\n  Hostname 192.0.2.1\n  Port 1\n  User nobody\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	makeInv := func(hostKey string) (string, *sshpolicy.Inventory, string, []byte) {
		t.Helper()
		yamlText := fmt.Sprintf(`version: "v1"
targets:
  - target_id: local-ssh
    environment: test
    endpoint: 127.0.0.1
    port: %d
    user: %s
    credential_ref: test-key
    host_keys:
      - "%s"
    allowed_operations:
      - read_status
      - apply_change
operations:
  - operation_id: read_status
    mode: read_only
    remote_entrypoint: %s
    params_schema:
      type: object
      additionalProperties: false
  - operation_id: apply_change
    mode: mutating
    remote_entrypoint: %s
    params_schema:
      type: object
      additionalProperties: false
      required: [revision]
      properties:
        revision:
          type: string
`, srv.port, curUser.Username, hostKey, srv.entrypointPath, srv.entrypointPath)
		p := filepath.Join(t.TempDir(), "inv.yaml")
		if err := os.WriteFile(p, []byte(yamlText), 0o600); err != nil {
			t.Fatal(err)
		}
		inv, dig, err := sshpolicy.LoadInventoryFile(p)
		if err != nil {
			t.Fatalf("LoadInventoryFile: %v", err)
		}
		return p, inv, dig, []byte(yamlText)
	}

	t.Run("pinned host key succeeds and redacts secrets", func(t *testing.T) {
		invPath, inv, dig, _ := makeInv(srv.hostPubKey)
		op := sshpolicy.OperatorPolicy{Enabled: true, InventoryPath: invPath, Credentials: map[string]string{"test-key": srv.clientKeyPath}}
		teamPol := sshpolicy.TeamPolicy{Enabled: true, AllowedTargets: []string{"local-ssh"}, AllowMutations: true}
		snap, err := sshpolicy.ResolveSnapshot(inv, dig, invPath, op, teamPol, sshpolicy.RolePolicy{}, sshpolicy.ApprovedScope{TaskID: "t-ok", ApprovedTargets: []string{"local-ssh"}})
		if err != nil {
			t.Fatal(err)
		}
		rt := &sshpolicy.Runtime{OperatorPolicy: op, TeamPolicy: teamPol, Approvals: sshpolicy.NewApprovalStore()}
		tool := NewSshTool(WithRestrictedSSH(rt))
		ctx := SetRestrictedSSHContext(SetToolsAllowed(context.Background(), []string{"ssh"}), RestrictedSSHContext{Runtime: rt, Snapshot: snap, TaskID: "t-ok", Attempt: 1})

		before := countOpLogLines(t, srv.opLogPath)
		resp, err := tool.Run(ctx, fantasy.ToolCall{ID: "ok-1", Input: `{"target_id":"local-ssh","operation_id":"read_status","params":{}}`})
		if err != nil || resp.IsError {
			t.Fatalf("expected success, got %+v err=%v", resp, err)
		}
		if strings.Contains(resp.Content, "sk-1234567890abcdef1234567890abcdef") {
			t.Fatalf("secret leaked in SSH output: %q", resp.Content)
		}
		if countOpLogLines(t, srv.opLogPath) != before+1 {
			t.Fatalf("expected 1 remote operation executed, got %d", countOpLogLines(t, srv.opLogPath)-before)
		}
	})

	t.Run("mismatched host key executes zero operations and preserves inventory", func(t *testing.T) {
		invPath, inv, dig, origBytes := makeInv(srv.altHostPubKey)
		op := sshpolicy.OperatorPolicy{Enabled: true, InventoryPath: invPath, Credentials: map[string]string{"test-key": srv.clientKeyPath}}
		teamPol := sshpolicy.TeamPolicy{Enabled: true, AllowedTargets: []string{"local-ssh"}}
		snap, err := sshpolicy.ResolveSnapshot(inv, dig, invPath, op, teamPol, sshpolicy.RolePolicy{}, sshpolicy.ApprovedScope{TaskID: "t-badkey", ApprovedTargets: []string{"local-ssh"}})
		if err != nil {
			t.Fatal(err)
		}
		rt := &sshpolicy.Runtime{OperatorPolicy: op, TeamPolicy: teamPol, Approvals: sshpolicy.NewApprovalStore()}
		tool := NewSshTool(WithRestrictedSSH(rt))
		ctx := SetRestrictedSSHContext(SetToolsAllowed(context.Background(), []string{"ssh"}), RestrictedSSHContext{Runtime: rt, Snapshot: snap, TaskID: "t-badkey", Attempt: 1})

		before := countOpLogLines(t, srv.opLogPath)
		resp, err := tool.Run(ctx, fantasy.ToolCall{ID: "bad-1", Input: `{"target_id":"local-ssh","operation_id":"read_status","params":{}}`})
		if err != nil || !resp.IsError {
			t.Fatalf("expected host key mismatch error, got %+v err=%v", resp, err)
		}
		if !strings.Contains(resp.Content, string(sshpolicy.DenialHostKeyMismatch)) {
			t.Fatalf("expected %s, got %q", sshpolicy.DenialHostKeyMismatch, resp.Content)
		}
		if countOpLogLines(t, srv.opLogPath) != before {
			t.Fatalf("remote operation must not run when host key mismatches")
		}
		afterBytes, err := os.ReadFile(invPath)
		if err != nil || string(afterBytes) != string(origBytes) {
			t.Fatalf("trust/inventory file was unexpectedly modified")
		}
	})

	t.Run("approved mutation runs once and updates remote state", func(t *testing.T) {
		invPath, inv, dig, _ := makeInv(srv.hostPubKey)
		op := sshpolicy.OperatorPolicy{Enabled: true, InventoryPath: invPath, Credentials: map[string]string{"test-key": srv.clientKeyPath}}
		teamPol := sshpolicy.TeamPolicy{Enabled: true, AllowedTargets: []string{"local-ssh"}, AllowMutations: true}
		snap, err := sshpolicy.ResolveSnapshot(inv, dig, invPath, op, teamPol, sshpolicy.RolePolicy{}, sshpolicy.ApprovedScope{TaskID: "t-mut", ApprovedTargets: []string{"local-ssh"}})
		if err != nil {
			t.Fatal(err)
		}
		rt := &sshpolicy.Runtime{OperatorPolicy: op, TeamPolicy: teamPol, Approvals: sshpolicy.NewApprovalStore()}
		hash, _ := sshpolicy.CanonicalParamsHash(map[string]any{"revision": "r1"})
		_ = rt.Approvals.Grant(sshpolicy.MutationApproval{
			ApprovalID:  "ap-int-1",
			TaskID:      "t-mut",
			TargetID:    "local-ssh",
			OperationID: "apply_change",
			ParamsHash:  hash,
			ExpiresAt:   time.Now().Add(time.Minute),
		})

		tool := NewSshTool(WithRestrictedSSH(rt))
		ctx := SetRestrictedSSHContext(SetToolsAllowed(context.Background(), []string{"ssh"}), RestrictedSSHContext{Runtime: rt, Snapshot: snap, TaskID: "t-mut", Attempt: 1})

		before := countOpLogLines(t, srv.opLogPath)
		resp, err := tool.Run(ctx, fantasy.ToolCall{ID: "mut-1", Input: `{"target_id":"local-ssh","operation_id":"apply_change","params":{"revision":"r1"}}`})
		if err != nil || resp.IsError {
			t.Fatalf("expected approved mutation to succeed, got %+v err=%v", resp, err)
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(resp.Content), &out); err != nil {
			// buildBashResponse wraps stdout; check substring.
			if !strings.Contains(resp.Content, `"status":"mutated"`) {
				t.Fatalf("expected mutated status in output, got %q", resp.Content)
			}
		}
		state, _ := os.ReadFile(srv.statePath)
		if string(state) != "mutated" {
			t.Fatalf("expected remote state 'mutated', got %q", string(state))
		}
		if countOpLogLines(t, srv.opLogPath) != before+1 {
			t.Fatalf("expected exactly 1 mutating op executed")
		}
		// Replay of consumed approval must be rejected with 0 remote ops.
		resp2, err := tool.Run(ctx, fantasy.ToolCall{ID: "mut-2", Input: `{"target_id":"local-ssh","operation_id":"apply_change","params":{"revision":"r1"}}`})
		if err != nil || !resp2.IsError || !strings.Contains(resp2.Content, string(sshpolicy.DenialApprovalReplayed)) {
			t.Fatalf("expected approval_replayed on second attempt, got %+v err=%v", resp2, err)
		}
		if countOpLogLines(t, srv.opLogPath) != before+1 {
			t.Fatalf("replayed mutation must not execute remotely")
		}
	})
}
