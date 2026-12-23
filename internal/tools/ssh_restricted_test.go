//go:build linux || darwin
// +build linux darwin

package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/audit"
	"github.com/kjelly/hufu/internal/sshpolicy"
)

const testPinnedHostKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"

type restrictedSSHFixture struct {
	invPath  string
	keyPath  string
	inv      *sshpolicy.Inventory
	digest   string
	rt       *sshpolicy.Runtime
	snapA    *sshpolicy.PolicySnapshot
	calls    *[][]string
	records  *[]sshpolicy.DecisionRecord
	auditor  *audit.AuditLogger
	auditDir string
}

func newRestrictedSSHFixture(t *testing.T, script string) *restrictedSSHFixture {
	t.Helper()
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "id_ed25519")
	if err := os.WriteFile(keyPath, []byte("synthetic-private-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	invYAML := `version: "v1"
targets:
  - target_id: target-a
    environment: staging
    endpoint: 127.0.0.1
    port: 2222
    user: ops
    credential_ref: key-a
    host_keys:
      - "` + testPinnedHostKey + `"
    allowed_operations:
      - read_status
      - apply_change
  - target_id: target-b
    environment: prod
    endpoint: 127.0.0.2
    port: 2223
    user: ops
    credential_ref: key-a
    host_keys:
      - "` + testPinnedHostKey + `"
    allowed_operations:
      - read_status
operations:
  - operation_id: read_status
    mode: read_only
    remote_entrypoint: /usr/local/bin/ops-entry
    params_schema:
      type: object
      additionalProperties: false
      properties:
        service:
          type: string
  - operation_id: apply_change
    mode: mutating
    remote_entrypoint: /usr/local/bin/ops-entry
    params_schema:
      type: object
      additionalProperties: false
      required: [revision]
      properties:
        revision:
          type: string
`
	invPath := filepath.Join(dir, "inventory.yaml")
	if err := os.WriteFile(invPath, []byte(invYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	inv, digest, err := sshpolicy.LoadInventoryFile(invPath)
	if err != nil {
		t.Fatalf("LoadInventoryFile: %v", err)
	}

	op := sshpolicy.OperatorPolicy{
		Enabled:       true,
		InventoryPath: invPath,
		Credentials:   map[string]string{"key-a": keyPath},
	}
	teamPol := sshpolicy.TeamPolicy{
		Enabled:        true,
		AllowedTargets: []string{"target-a"},
		AllowMutations: true,
	}
	snapA, err := sshpolicy.ResolveSnapshot(inv, digest, invPath, op, teamPol, sshpolicy.RolePolicy{}, sshpolicy.ApprovedScope{
		TaskID:          "task-1",
		ApprovedTargets: []string{"target-a"},
	})
	if err != nil {
		t.Fatalf("ResolveSnapshot: %v", err)
	}

	var records []sshpolicy.DecisionRecord
	rt := &sshpolicy.Runtime{
		OperatorPolicy: op,
		TeamPolicy:     teamPol,
		Approvals:      sshpolicy.NewApprovalStore(),
		Observer: func(rec sshpolicy.DecisionRecord) {
			records = append(records, rec)
		},
	}

	var calls [][]string
	if script == "" {
		script = `printf '{"ok":true}'`
	}
	_ = script
	auditDir := filepath.Join(dir, "audit")
	auditor, err := audit.NewAuditLogger(auditDir, "test-team")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = auditor.Close() })

	return &restrictedSSHFixture{
		invPath:  invPath,
		keyPath:  keyPath,
		inv:      inv,
		digest:   digest,
		rt:       rt,
		snapA:    snapA,
		calls:    &calls,
		records:  &records,
		auditor:  auditor,
		auditDir: auditDir,
	}
}

func (f *restrictedSSHFixture) tool(script string) fantasy.AgentTool {
	if script == "" {
		script = `cat >/dev/null; printf '{"ok":true}'`
	}
	return newSshTool(func(ctx context.Context, name string, args ...string) *exec.Cmd {
		*f.calls = append(*f.calls, append([]string{name}, args...))
		return exec.CommandContext(ctx, "sh", "-c", script)
	}, WithRestrictedSSH(f.rt))
}

func (f *restrictedSSHFixture) ctx(taskID string, attempt int) context.Context {
	ctx := SetToolsAllowed(SetAuditLogger(context.Background(), f.auditor), []string{"ssh"})
	ctx = context.WithValue(ctx, AgentNameKey, "worker")
	return SetRestrictedSSHContext(ctx, RestrictedSSHContext{
		Runtime:  f.rt,
		Snapshot: f.snapA,
		TaskID:   taskID,
		Attempt:  attempt,
	})
}

func TestRestrictedSSH_NoDowngradeAndStrictArguments(t *testing.T) {
	f := newRestrictedSSHFixture(t, "")
	tool := f.tool("")

	// Verify model-visible schema excludes legacy override parameters.
	info := tool.Info()
	for _, forbidden := range []string{"host", "user", "port", "command", "identity_file", "connection_reuse", "control_path", "interactive", "password"} {
		if _, ok := info.Parameters[forbidden]; ok {
			t.Fatalf("restricted ssh schema must not expose legacy parameter %q", forbidden)
		}
	}

	cases := []struct {
		name     string
		input    string
		wantCode sshpolicy.DenialCategory
	}{
		{"override user", `{"target_id":"target-a","operation_id":"read_status","user":"root"}`, sshpolicy.DenialNoDowngrade},
		{"override port", `{"target_id":"target-a","operation_id":"read_status","port":22}`, sshpolicy.DenialNoDowngrade},
		{"override identity_file", `{"target_id":"target-a","operation_id":"read_status","identity_file":"/tmp/other"}`, sshpolicy.DenialNoDowngrade},
		{"override command", `{"target_id":"target-a","operation_id":"read_status","command":"id"}`, sshpolicy.DenialNoDowngrade},
		{"override proxy_jump", `{"target_id":"target-a","operation_id":"read_status","proxy_jump":"bastion"}`, sshpolicy.DenialNoDowngrade},
		{"override connection_reuse", `{"target_id":"target-a","operation_id":"read_status","connection_reuse":true}`, sshpolicy.DenialNoDowngrade},
		{"override host", `{"target_id":"target-a","operation_id":"read_status","host":"evil.example"}`, sshpolicy.DenialNoDowngrade},
		{"unknown field", `{"target_id":"target-a","operation_id":"read_status","extra":1}`, sshpolicy.DenialUnknownField},
		{"duplicate key", `{"target_id":"target-a","target_id":"target-b","operation_id":"read_status"}`, sshpolicy.DenialInvalidArguments},
		{"option-like target_id", `{"target_id":"-oProxyCommand=id","operation_id":"read_status"}`, sshpolicy.DenialOptionLikeInput},
		{"unauthorized target-b", `{"target_id":"target-b","operation_id":"read_status"}`, sshpolicy.DenialTargetNotAllowed},
		{"params schema violation", `{"target_id":"target-a","operation_id":"read_status","params":{"bad":true}}`, sshpolicy.DenialParamsSchemaViolation},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := len(*f.calls)
			resp, err := tool.Run(f.ctx("task-1", 1), fantasy.ToolCall{ID: tc.name, Input: tc.input})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !resp.IsError {
				t.Fatalf("expected error response for %s", tc.name)
			}
			if len(*f.calls) != before {
				t.Fatalf("command factory was invoked for rejected input %s: %v", tc.name, (*f.calls)[before:])
			}
			if !strings.Contains(resp.Content, string(tc.wantCode)) {
				t.Fatalf("response %q missing denial category %q", resp.Content, tc.wantCode)
			}
		})
	}

	// Schema validation rejects a call before the handler runs, but a restricted
	// task must still leave one decision in its owning workspace.
	t.Run("missing required arguments", func(t *testing.T) {
		beforeCalls := len(*f.calls)
		before := len(*f.records)
		resp, err := tool.Run(f.ctx("task-1", 1), fantasy.ToolCall{ID: "missing-target", Input: `{"host":"127.0.0.1","command":"id"}`})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !resp.IsError {
			t.Fatalf("expected an error response, got %+v", resp)
		}
		if len(*f.calls) != beforeCalls {
			t.Fatalf("command factory was invoked for rejected input: %v", (*f.calls)[beforeCalls:])
		}
		var denied []sshpolicy.DecisionRecord
		for _, rec := range (*f.records)[before:] {
			if rec.TaskID == "task-1" && rec.Attempt == 1 &&
				rec.DenialCategory == sshpolicy.DenialInvalidArguments && rec.Outcome == sshpolicy.OutcomeNotExecuted {
				denied = append(denied, rec)
			}
		}
		if len(denied) != 1 {
			t.Fatalf("expected exactly one invalid_arguments decision, got %v", (*f.records)[before:])
		}
	})
}

func TestRestrictedSSH_HardenedInvocationAndTwoTeams(t *testing.T) {
	f := newRestrictedSSHFixture(t, "")
	tool := f.tool("")

	resp, err := tool.Run(f.ctx("task-1", 1), fantasy.ToolCall{
		ID:    "call-1",
		Input: `{"target_id":"target-a","operation_id":"read_status","params":{"service":"nginx"}}`,
	})
	if err != nil || resp.IsError {
		t.Fatalf("expected success for target-a, got resp=%+v err=%v", resp, err)
	}
	if len(*f.calls) != 1 {
		t.Fatalf("expected 1 command invocation, got %d", len(*f.calls))
	}
	got := (*f.calls)[0]
	for _, want := range []string{
		"ssh",
		"-F", "/dev/null",
		"BatchMode=yes",
		"StrictHostKeyChecking=yes",
		"GlobalKnownHostsFile=/dev/null",
		"CanonicalizeHostname=no",
		"IdentitiesOnly=yes",
		"PasswordAuthentication=no",
		"ClearAllForwardings=yes",
		"ForwardAgent=no",
		"ProxyJump=none",
		"ProxyCommand=none",
		"ControlMaster=no",
		"ControlPath=none",
		"ControlPersist=no",
		"-T",
		"-p", "2222",
		"-l", "ops",
		"-i", f.keyPath,
		"--",
		"127.0.0.1",
		"/usr/local/bin/ops-entry",
	} {
		if !slices.Contains(got, want) {
			t.Fatalf("missing hardened ssh argument %q in %v", want, got)
		}
	}

	// Team B policy with no grant for target-a makes zero invocations against target-a.
	teamBPol := sshpolicy.TeamPolicy{Enabled: true, AllowedTargets: []string{"target-b"}}
	snapB, err := sshpolicy.ResolveSnapshot(f.inv, f.digest, f.invPath, f.rt.OperatorPolicy, teamBPol, sshpolicy.RolePolicy{}, sshpolicy.ApprovedScope{
		TaskID:          "task-b",
		ApprovedTargets: []string{"target-b"},
	})
	if err != nil {
		t.Fatalf("ResolveSnapshot team B: %v", err)
	}
	ctxB := SetRestrictedSSHContext(SetToolsAllowed(context.Background(), []string{"ssh"}), RestrictedSSHContext{
		Runtime:  f.rt,
		Snapshot: snapB,
		TaskID:   "task-b",
		Attempt:  1,
	})
	respB, err := tool.Run(ctxB, fantasy.ToolCall{ID: "call-b", Input: `{"target_id":"target-a","operation_id":"read_status"}`})
	if err != nil || !respB.IsError {
		t.Fatalf("expected denial for team B targeting target-a, got %+v %v", respB, err)
	}
	if len(*f.calls) != 1 {
		t.Fatalf("team B must not invoke command factory for target-a, calls=%d", len(*f.calls))
	}
}

func TestRestrictedSSH_MutationApprovalRevocationUnknownOutcomeAndRedaction(t *testing.T) {
	secret := "sk-1234567890abcdef1234567890abcdef"
	f := newRestrictedSSHFixture(t, "")
	params := map[string]any{"revision": "rev-1"}
	paramsHash, err := sshpolicy.CanonicalParamsHash(params)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Missing approval -> 0 calls
	tool := f.tool(`echo "leaked=` + secret + `"; exit 0`)
	resp, err := tool.Run(f.ctx("task-1", 1), fantasy.ToolCall{ID: "m1", Input: `{"target_id":"target-a","operation_id":"apply_change","params":{"revision":"rev-1"}}`})
	if err != nil || !resp.IsError || !strings.Contains(resp.Content, string(sshpolicy.DenialMutationUnapproved)) {
		t.Fatalf("expected mutation_unapproved, got %+v %v", resp, err)
	}
	if len(*f.calls) != 0 {
		t.Fatalf("expected 0 calls without approval, got %d", len(*f.calls))
	}

	// 2. Expired approval -> 0 calls
	if err := f.rt.Approvals.Grant(sshpolicy.MutationApproval{
		ApprovalID:  "ap-expired",
		TaskID:      "task-1",
		TargetID:    "target-a",
		OperationID: "apply_change",
		ParamsHash:  paramsHash,
		ExpiresAt:   time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	resp, err = tool.Run(f.ctx("task-1", 1), fantasy.ToolCall{ID: "m2", Input: `{"target_id":"target-a","operation_id":"apply_change","params":{"revision":"rev-1"}}`})
	if err != nil || !resp.IsError || !strings.Contains(resp.Content, string(sshpolicy.DenialApprovalExpired)) {
		t.Fatalf("expected approval_expired, got %+v %v", resp, err)
	}
	if len(*f.calls) != 0 {
		t.Fatalf("expected 0 calls with expired approval, got %d", len(*f.calls))
	}

	// 3. Cross-task approval replay -> 0 calls
	f.rt.Approvals = sshpolicy.NewApprovalStore()
	if err := f.rt.Approvals.Grant(sshpolicy.MutationApproval{
		ApprovalID:  "ap-other",
		TaskID:      "other-task",
		TargetID:    "target-a",
		OperationID: "apply_change",
		ParamsHash:  paramsHash,
		ExpiresAt:   time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	resp, err = tool.Run(f.ctx("task-1", 1), fantasy.ToolCall{ID: "m3", Input: `{"target_id":"target-a","operation_id":"apply_change","params":{"revision":"rev-1"}}`})
	if err != nil || !resp.IsError || !strings.Contains(resp.Content, string(sshpolicy.DenialApprovalReplayed)) {
		t.Fatalf("expected approval_replayed, got %+v %v", resp, err)
	}
	if len(*f.calls) != 0 {
		t.Fatalf("expected 0 calls on cross-task replay, got %d", len(*f.calls))
	}

	// 4. Valid approval + secret output redaction + disconnect -> outcome_unknown latch
	if err := f.rt.Approvals.Grant(sshpolicy.MutationApproval{
		ApprovalID:  "ap-valid",
		TaskID:      "task-1",
		TargetID:    "target-a",
		OperationID: "apply_change",
		ParamsHash:  paramsHash,
		ExpiresAt:   time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	dropTool := f.tool(`echo "secret=` + secret + `" >&2; exit 255`)
	resp, err = dropTool.Run(f.ctx("task-1", 1), fantasy.ToolCall{ID: "m4", Input: `{"target_id":"target-a","operation_id":"apply_change","params":{"revision":"rev-1"}}`})
	if err != nil || !resp.IsError {
		t.Fatalf("expected error on transport disconnect, got %+v %v", resp, err)
	}
	if strings.Contains(resp.Content, secret) {
		t.Fatalf("secret leaked in response: %q", resp.Content)
	}
	if !strings.Contains(resp.Content, "Outcome Unknown") {
		t.Fatalf("expected outcome unknown classification, got %q", resp.Content)
	}

	// Retry of the same mutation MUST be blocked with 0 additional calls.
	beforeRetry := len(*f.calls)
	resp, err = dropTool.Run(f.ctx("task-1", 2), fantasy.ToolCall{ID: "m5", Input: `{"target_id":"target-a","operation_id":"apply_change","params":{"revision":"rev-1"}}`})
	if err != nil || !resp.IsError || !strings.Contains(resp.Content, string(sshpolicy.DenialMutationOutcomeUnk)) {
		t.Fatalf("expected mutation_outcome_unknown on retry, got %+v %v", resp, err)
	}
	if len(*f.calls) != beforeRetry {
		t.Fatalf("expected 0 additional calls when mutation outcome is unknown")
	}

	// Verify audit log contains structured ssh_decision events and no leaked secret.
	entries, err := os.ReadDir(filepath.Join(f.auditDir, "logs", "audit"))
	if err != nil || len(entries) == 0 {
		t.Fatalf("expected audit log file, err=%v", err)
	}
	rawAudit, err := os.ReadFile(filepath.Join(f.auditDir, "logs", "audit", entries[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawAudit), secret) {
		t.Fatalf("secret leaked into audit log")
	}
	var foundDecision bool
	for _, line := range strings.Split(strings.TrimSpace(string(rawAudit)), "\n") {
		var entry audit.ToolAction
		if err := json.Unmarshal([]byte(line), &entry); err == nil && entry.Event == audit.EventSSHDecision {
			foundDecision = true
		}
	}
	if !foundDecision {
		t.Fatalf("expected structured %s entry in audit log", audit.EventSSHDecision)
	}
}

func TestRestrictedSSH_DecisionsNeverUseAnotherTeamsDefault(t *testing.T) {
	f := newRestrictedSSHFixture(t, "")
	tool := f.tool("")
	otherDir := t.TempDir()
	other, err := audit.NewAuditLogger(otherDir, "other")
	if err != nil {
		t.Fatal(err)
	}
	previous := audit.GetDefault()
	audit.SetDefault(other)
	t.Cleanup(func() {
		audit.SetDefault(previous)
		_ = other.Close()
	})
	ctx := f.ctx("task-1", 1)
	resp, err := tool.Run(ctx, fantasy.ToolCall{ID: "audit-1", Input: `{"target_id":"target-b","operation_id":"read_status"}`})
	if err != nil || !resp.IsError || !strings.Contains(resp.Content, string(sshpolicy.DenialTargetNotAllowed)) {
		t.Fatalf("expected target_not_allowed denial, got %+v %v", resp, err)
	}

	entries, err := os.ReadDir(filepath.Join(f.auditDir, "logs", "audit"))
	if err != nil || len(entries) == 0 {
		t.Fatalf("expected audit log file, err=%v", err)
	}
	rawAudit, err := os.ReadFile(filepath.Join(f.auditDir, "logs", "audit", entries[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	var found audit.ToolAction
	for _, line := range strings.Split(strings.TrimSpace(string(rawAudit)), "\n") {
		var entry audit.ToolAction
		if err := json.Unmarshal([]byte(line), &entry); err == nil && entry.Event == audit.EventSSHDecision {
			found = entry
		}
	}
	if found.Event != audit.EventSSHDecision {
		t.Fatalf("expected %s entry written through the bound logger", audit.EventSSHDecision)
	}
	if !strings.Contains(found.Disposition, string(sshpolicy.DenialTargetNotAllowed)) {
		t.Fatalf("expected denial category in audit entry, got %q", found.Disposition)
	}
	// A standalone call with no logger must not redirect the decision either.
	ctx = SetAuditLogger(ctx, nil)
	resp, err = tool.Run(ctx, fantasy.ToolCall{ID: "audit-2", Input: `{"target_id":"target-b","operation_id":"read_status"}`})
	if err != nil || !resp.IsError || len(*f.records) != 2 {
		t.Fatalf("expected two denied decisions, got %+v %v", resp, err)
	}
	entries, err = os.ReadDir(filepath.Join(otherDir, "logs", "audit"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("other audit log: %v, %v", entries, err)
	}
	if info, err := entries[0].Info(); err != nil || info.Size() != 0 {
		t.Fatalf("unrelated default log must stay empty: %v, %v", info, err)
	}
}

func TestRestrictedSSH_PreExecutionRefusalIsNotExecuted(t *testing.T) {
	f := newRestrictedSSHFixture(t, "")
	call := fantasy.ToolCall{ID: "refuse-1", Input: `{"target_id":"target-a","operation_id":"read_status"}`}
	lastRecord := func() sshpolicy.DecisionRecord {
		t.Helper()
		if len(*f.records) == 0 {
			t.Fatal("expected a decision record")
		}
		return (*f.records)[len(*f.records)-1]
	}

	// Each client-side refusal must be reported as not executed for a read-only
	// operation, distinct from a remote entrypoint that ran and exited non-zero.
	for _, tc := range []struct{ name, stderr string }{
		{"connection refused", "ssh: connect to host 192.0.2.10 port 22: Connection refused"},
		{"publickey denied", "worker@192.0.2.10: Permission denied (publickey)."},
		{"no route to host", "ssh: connect to host 192.0.2.10 port 22: No route to host"},
	} {
		script := fmt.Sprintf("cat >/dev/null; printf '%%s\\n' %q >&2; exit 255", tc.stderr)
		before := len(*f.records)
		resp, err := f.tool(script).Run(f.ctx("task-1", 1), call)
		if err != nil || !resp.IsError || !strings.Contains(resp.Content, "Not Executed") {
			t.Fatalf("%s: expected not-executed response, got %+v %v", tc.name, resp, err)
		}
		if len(*f.records) != before+1 {
			t.Fatalf("%s: expected one decision record, got %d new", tc.name, len(*f.records)-before)
		}
		rec := lastRecord()
		if rec.Outcome != sshpolicy.OutcomeNotExecuted {
			t.Fatalf("%s: outcome = %q, want %q", tc.name, rec.Outcome, sshpolicy.OutcomeNotExecuted)
		}
		if rec.Decision != "allow" {
			t.Fatalf("%s: decision = %q, want allow", tc.name, rec.Decision)
		}
	}

	// A remote entrypoint that actually ran and failed stays executed_failed.
	resp, err := f.tool(`cat >/dev/null; echo 'remote failed' >&2; exit 1`).Run(f.ctx("task-1", 1), call)
	if err != nil || !resp.IsError {
		t.Fatalf("expected remote failure, got %+v %v", resp, err)
	}
	if strings.Contains(resp.Content, "Not Executed") || strings.Contains(resp.Content, "Outcome Unknown") {
		t.Fatalf("remote failure misclassified: %q", resp.Content)
	}
	if rec := lastRecord(); rec.Outcome != sshpolicy.OutcomeExecutedFailed {
		t.Fatalf("outcome = %q, want %q", rec.Outcome, sshpolicy.OutcomeExecutedFailed)
	}
}

func TestRestrictedSSH_MutatingRefusalIsUnknownAndLatched(t *testing.T) {
	f := newRestrictedSSHFixture(t, "")
	paramsHash, err := sshpolicy.CanonicalParamsHash(map[string]any{"revision": "rev-1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.rt.Approvals.Grant(sshpolicy.MutationApproval{
		ApprovalID:  "ap-refused",
		TaskID:      "task-1",
		TargetID:    "target-a",
		OperationID: "apply_change",
		ParamsHash:  paramsHash,
		ExpiresAt:   time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	call := fantasy.ToolCall{ID: "m-refused", Input: `{"target_id":"target-a","operation_id":"apply_change","params":{"revision":"rev-1"}}`}
	tool := f.tool(`cat >/dev/null; echo 'worker@192.0.2.10: Permission denied (publickey).' >&2; exit 255`)
	resp, err := tool.Run(f.ctx("task-1", 1), call)
	if err != nil || !resp.IsError || !strings.Contains(resp.Content, "Outcome Unknown") {
		t.Fatalf("expected unknown outcome for a mutating refusal, got %+v %v", resp, err)
	}
	if len(*f.records) == 0 || (*f.records)[len(*f.records)-1].Outcome != sshpolicy.OutcomeUnknown {
		t.Fatalf("expected outcome_unknown record, got %+v", *f.records)
	}

	// The ambiguous refusal never rearms the mutation: the approval stays spent
	// and the latch blocks a retry with no second remote attempt.
	before := len(*f.calls)
	resp, err = tool.Run(f.ctx("task-1", 2), call)
	if err != nil || !resp.IsError || !strings.Contains(resp.Content, string(sshpolicy.DenialMutationOutcomeUnk)) {
		t.Fatalf("expected mutation_outcome_unknown on retry, got %+v %v", resp, err)
	}
	if len(*f.calls) != before {
		t.Fatalf("expected no retry execution, got %d calls", len(*f.calls)-before)
	}
}

func TestRestrictedSSH_MutatingHostKeyPatternIsNotReportedAsNotExecuted(t *testing.T) {
	f := newRestrictedSSHFixture(t, "")
	paramsHash, err := sshpolicy.CanonicalParamsHash(map[string]any{"revision": "rev-1"})
	if err != nil {
		t.Fatal(err)
	}
	grant := func(id string) {
		t.Helper()
		if err := f.rt.Approvals.Grant(sshpolicy.MutationApproval{
			ApprovalID:  id,
			TaskID:      "task-1",
			TargetID:    "target-a",
			OperationID: "apply_change",
			ParamsHash:  paramsHash,
			ExpiresAt:   time.Now().Add(time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
	}
	call := fantasy.ToolCall{ID: "hk1", Input: `{"target_id":"target-a","operation_id":"apply_change","params":{"revision":"rev-1"}}`}

	// A remote entrypoint that failed after partially mutating can print an
	// ssh-looking host-key error. It must not be classified as "not executed",
	// which would leave the approval spendable for a second execution.
	grant("ap-partial")
	partial := f.tool(`cat >/dev/null; echo 'Host key verification failed.' >&2; exit 128`)
	resp, err := partial.Run(f.ctx("task-1", 1), call)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(resp.Content, string(sshpolicy.DenialHostKeyMismatch)) || strings.Contains(resp.Content, "Outcome Unknown") {
		t.Fatalf("executed mutation misclassified: %q", resp.Content)
	}
	if !resp.IsError {
		t.Fatalf("expected the remote failure to surface as an error, got %+v", resp)
	}

	beforeRetry := len(*f.calls)
	if beforeRetry != 1 {
		t.Fatalf("expected exactly one execution, got %d", beforeRetry)
	}
	resp, err = partial.Run(f.ctx("task-1", 2), call)
	if err != nil || !resp.IsError || !strings.Contains(resp.Content, string(sshpolicy.DenialApprovalReplayed)) {
		t.Fatalf("expected the spent approval to block retry, got %+v %v", resp, err)
	}
	if len(*f.calls) != beforeRetry {
		t.Fatalf("expected no second execution, got %d calls", len(*f.calls))
	}

	// A transport-level failure with the same pattern is ambiguous, so it must
	// latch the unknown outcome instead of claiming the mutation never ran.
	grant("ap-transport")
	transport := f.tool(`cat >/dev/null; echo 'Host key verification failed.' >&2; exit 255`)
	resp, err = transport.Run(f.ctx("task-1", 1), call)
	if err != nil || !resp.IsError || !strings.Contains(resp.Content, "Outcome Unknown") {
		t.Fatalf("expected unknown outcome for transport failure, got %+v %v", resp, err)
	}
	beforeRetry = len(*f.calls)
	resp, err = transport.Run(f.ctx("task-1", 2), call)
	if err != nil || !resp.IsError || !strings.Contains(resp.Content, string(sshpolicy.DenialMutationOutcomeUnk)) {
		t.Fatalf("expected the unknown-outcome latch to block retry, got %+v %v", resp, err)
	}
	if len(*f.calls) != beforeRetry {
		t.Fatalf("expected no retry execution after unknown outcome, got %d calls", len(*f.calls))
	}
}

func TestRestrictedSSH_ConcurrentCallsShareOneMutationApproval(t *testing.T) {
	f := newRestrictedSSHFixture(t, "")
	f.rt.Observer = nil
	paramsHash, err := sshpolicy.CanonicalParamsHash(map[string]any{"revision": "rev-1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.rt.Approvals.Grant(sshpolicy.MutationApproval{
		ApprovalID:  "ap-once",
		TaskID:      "task-1",
		TargetID:    "target-a",
		OperationID: "apply_change",
		ParamsHash:  paramsHash,
		ExpiresAt:   time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	var starts atomic.Int32
	tool := newSshTool(func(ctx context.Context, name string, args ...string) *exec.Cmd {
		starts.Add(1)
		return exec.CommandContext(ctx, "sh", "-c", `cat >/dev/null; sleep 0.3; printf '{"ok":true}'`)
	}, WithRestrictedSSH(f.rt))
	ctx := SetToolsAllowed(context.Background(), []string{"ssh"})
	ctx = context.WithValue(ctx, AgentNameKey, "worker")
	ctx = SetRestrictedSSHContext(ctx, RestrictedSSHContext{
		Runtime:  f.rt,
		Snapshot: f.snapA,
		TaskID:   "task-1",
		Attempt:  1,
	})
	call := fantasy.ToolCall{ID: "shared", Input: `{"target_id":"target-a","operation_id":"apply_change","params":{"revision":"rev-1"}}`}

	var wg sync.WaitGroup
	var executed, denied atomic.Int32
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := tool.Run(ctx, call)
			if err != nil {
				t.Errorf("concurrent restricted ssh run: %v", err)
				return
			}
			switch {
			case !resp.IsError:
				executed.Add(1)
			case strings.Contains(resp.Content, string(sshpolicy.DenialApprovalReplayed)):
				denied.Add(1)
			default:
				t.Errorf("unexpected concurrent result: %s", resp.Content)
			}
		}()
	}
	wg.Wait()
	if executed.Load() != 1 || denied.Load() != 1 || starts.Load() != 1 {
		t.Fatalf("executed=%d denied=%d starts=%d, want exactly one execution", executed.Load(), denied.Load(), starts.Load())
	}
}

func TestRestrictedSSH_NetworkBlockRefusesBeforeLaunch(t *testing.T) {
	cases := []struct {
		name        string
		option      bool
		workerBlock bool
		wantLaunch  int
	}{
		{name: "tool option", option: true},
		{name: "worker context", workerBlock: true},
		{name: "network allowed", wantLaunch: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRestrictedSSHFixture(t, "")
			tool := newSshTool(func(ctx context.Context, name string, args ...string) *exec.Cmd {
				*f.calls = append(*f.calls, append([]string{name}, args...))
				return exec.CommandContext(ctx, "sh", "-c", `cat >/dev/null; printf '{"ok":true}'`)
			}, WithRestrictedSSH(f.rt), WithNetworkBlock(tc.option))
			ctx := f.ctx("task-1", 1)
			if tc.workerBlock {
				ctx = context.WithValue(ctx, AgentNetworkBlockKey, true)
			}
			resp, err := tool.Run(ctx, fantasy.ToolCall{ID: "call-net", Name: "ssh", Input: `{"target_id":"target-a","operation_id":"read_status"}`})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if len(*f.calls) != tc.wantLaunch {
				t.Fatalf("launches = %d, want %d (response %+v)", len(*f.calls), tc.wantLaunch, resp)
			}
			if len(*f.records) != 1 {
				t.Fatalf("decisions = %d, want 1", len(*f.records))
			}
			rec := (*f.records)[0]
			if tc.wantLaunch == 0 && (rec.DenialCategory != sshpolicy.DenialNetworkBlocked || rec.Outcome != sshpolicy.OutcomeNotExecuted) {
				t.Fatalf("unexpected decision: %+v", rec)
			}
		})
	}
}

func TestRestrictedSSH_NoLegacyFallbackWhenContextSet(t *testing.T) {
	f := newRestrictedSSHFixture(t, "")
	// Even a legacy-constructed tool must NOT fall back to legacy SSH when
	// RestrictedSSHContext is installed in ctx.
	legacyTool := newSshTool(func(ctx context.Context, name string, args ...string) *exec.Cmd {
		*f.calls = append(*f.calls, append([]string{name}, args...))
		return exec.CommandContext(ctx, "sh", "-c", "echo ok")
	})
	resp, err := legacyTool.Run(f.ctx("task-1", 1), fantasy.ToolCall{
		ID:    "legacy-call",
		Input: `{"host":"example.com","command":"id"}`,
	})
	if err != nil || !resp.IsError || !strings.Contains(resp.Content, string(sshpolicy.DenialNoDowngrade)) {
		t.Fatalf("expected no_downgrade denial, got %+v %v", resp, err)
	}
	if len(*f.calls) != 0 {
		t.Fatalf("legacy tool must not execute when restricted context is active")
	}
}

func TestLegacySSH_CompatibilityWithoutRestrictedMode(t *testing.T) {
	tool, calls := newSSHTestTool(t)
	ctx := SetToolsAllowed(context.Background(), []string{"ssh"})
	resp, err := tool.Run(ctx, fantasy.ToolCall{
		ID:    "legacy-ok",
		Input: `{"host":"demo-host","command":"uptime"}`,
	})
	if err != nil || resp.IsError {
		t.Fatalf("expected legacy ssh success, got %+v %v", resp, err)
	}
	if len(*calls) != 1 || !slices.Contains((*calls)[0], "StrictHostKeyChecking=accept-new") {
		t.Fatalf("expected legacy ssh invocation with accept-new, got %v", *calls)
	}
}
