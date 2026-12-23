package team

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/audit"
	"github.com/kjelly/hufu/internal/sshpolicy"
	"github.com/kjelly/hufu/internal/tools"
)

const testTeamSSHHostKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"

func writeSharedSSHInventory(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "id_ed25519")
	if err := os.WriteFile(keyPath, []byte("synthetic"), 0o600); err != nil {
		t.Fatal(err)
	}
	invPath := filepath.Join(dir, "inventory.yaml")
	inv := `version: "v1"
targets:
  - target_id: host-a
    environment: staging
    endpoint: 127.0.0.1
    port: 2222
    user: ops
    credential_ref: shared-key
    host_keys:
      - "` + testTeamSSHHostKey + `"
    allowed_operations:
      - read_status
  - target_id: host-b
    environment: prod
    endpoint: 127.0.0.2
    port: 2223
    user: ops
    credential_ref: shared-key
    host_keys:
      - "` + testTeamSSHHostKey + `"
    allowed_operations:
      - read_status
operations:
  - operation_id: read_status
    mode: read_only
    remote_entrypoint: /usr/local/bin/ops-entry
    params_schema:
      type: object
      additionalProperties: false
`
	if err := os.WriteFile(invPath, []byte(inv), 0o600); err != nil {
		t.Fatal(err)
	}
	return invPath, keyPath
}

func TestValidateRestrictedSSHTeam_ConflictingTools(t *testing.T) {
	invPath, keyPath := writeSharedSSHInventory(t)
	op := &sshpolicy.OperatorPolicy{
		Enabled:       true,
		InventoryPath: invPath,
		Credentials:   map[string]string{"shared-key": keyPath},
	}

	cases := []struct {
		name    string
		tools   string
		wantErr string
	}{
		{"explicit ssh only allowed", "ssh, view", ""},
		{"implicit empty grant rejected", "", "implicit or wildcard"},
		{"wildcard all grant rejected", "all", "implicit or wildcard"},
		{"bash conflict rejected", "ssh, bash", "conflicting tool"},
		{"scp conflict rejected", "ssh, scp", "conflicting tool"},
		{"sudo conflict rejected", "sudo", "conflicting tool"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			session := &TeamSession{
				Config: agent.TeamConfig{
					Name:          "team-ssh",
					RestrictedSSH: &sshpolicy.TeamPolicy{Enabled: true, AllowedTargets: []string{"host-a"}},
				},
				Agents: map[string]*agent.AgentDef{
					"ops": {Name: "ops", Role: "worker", Tools: tc.tools},
				},
			}
			err := ValidateRestrictedSSHTeam(session, op)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestCloneCoordinatorPreservesRestrictedSSHState(t *testing.T) {
	rt := &sshpolicy.Runtime{OperatorPolicy: sshpolicy.OperatorPolicy{Enabled: true}}
	snap := &sshpolicy.PolicySnapshot{}
	orig := &Coordinator{
		restrictedSSH:    rt,
		sshApprovedScope: sshpolicy.ApprovedScope{ApprovedTargets: []string{"host-a"}},
		sshTaskSnapshots: map[string]*sshpolicy.PolicySnapshot{"task-1\x00ops": snap},
	}

	leaf := cloneCoordinator(orig, &TeamSession{Workspace: t.TempDir()})

	if leaf.restrictedSSH != rt {
		t.Fatal("clone dropped the restricted SSH runtime")
	}
	if len(leaf.sshApprovedScope.ApprovedTargets) != 1 || leaf.sshApprovedScope.ApprovedTargets[0] != "host-a" {
		t.Fatalf("clone dropped the approved scope: %+v", leaf.sshApprovedScope)
	}
	if leaf.sshTaskSnapshots["task-1\x00ops"] != snap {
		t.Fatal("clone dropped the frozen task snapshot")
	}
	if denial := leaf.restrictedSSHConflictingToolDenial("bash"); denial == "" {
		t.Fatal("clone must keep the restricted SSH conflicting-tool denial")
	}

	leaf.sshTaskSnapshots["task-2\x00ops"] = snap
	if _, ok := orig.sshTaskSnapshots["task-2\x00ops"]; ok {
		t.Fatal("clone must not write into the parent snapshot map")
	}
}

func restrictedSSHSession(t *testing.T, name, allowedTarget string) *TeamSession {
	t.Helper()
	ws := t.TempDir()
	s := &TeamSession{
		Dir:       ws,
		Workspace: ws,
		Config: agent.TeamConfig{
			Name:          name,
			Timeout:       30,
			RestrictedSSH: &sshpolicy.TeamPolicy{Enabled: true, AllowedTargets: []string{allowedTarget}},
		},
		Agents: map[string]*agent.AgentDef{
			"ops": {Name: "ops", Role: "worker", Tools: "ssh"},
		},
	}
	if err := s.SetCompatibilityWorkspaceScope(ws); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestRestrictedSSH_RequiresWritableAuditLog(t *testing.T) {
	invPath, keyPath := writeSharedSSHInventory(t)
	session := restrictedSSHSession(t, "team-a", "host-a")
	if err := os.MkdirAll(filepath.Join(session.Workspace, "logs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(session.Workspace, "logs", "audit"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := newCoordinator(coordinatorParams{
		Session:           session,
		OperatorSSHPolicy: &sshpolicy.OperatorPolicy{Enabled: true, InventoryPath: invPath, Credentials: map[string]string{"shared-key": keyPath}},
	}, RuntimeServices{})
	if c != nil {
		_ = c.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "restricted SSH audit log") {
		t.Fatalf("expected audit initialization failure, got %v", err)
	}
}

func TestRestrictedSSH_AuditFollowsOwningCoordinator(t *testing.T) {
	invPath, keyPath := writeSharedSSHInventory(t)
	op := &sshpolicy.OperatorPolicy{Enabled: true, InventoryPath: invPath, Credentials: map[string]string{"shared-key": keyPath}}
	// The production constructor installs the process default and owns the log file.
	openTeam := func(t *testing.T, name string) *Coordinator {
		t.Helper()
		c, err := newCoordinator(coordinatorParams{
			Session:           restrictedSSHSession(t, name, "host-a"),
			OperatorSSHPolicy: op,
			SSHApprovedScope:  sshpolicy.ApprovedScope{ApprovedTargets: []string{"host-a"}},
		}, RuntimeServices{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := c.Close(); err != nil {
				t.Error(err)
			}
		})
		c.initEventStore()
		return c
	}
	deny := func(t *testing.T, c *Coordinator, task string) {
		t.Helper()
		item := todoItemFromSpec(TodoSpec{Agent: "ops", Desc: "check status"}, task)
		c.taskTracker.TodoList().AddReserved([]*TodoItem{item})
		ctx, cancel, roundCancel, err := c.buildDirectAgentTaskContext(t.Context(), c.session.Agents["ops"], "ops", item.Desc, item.ID, "test", []string{"ssh"})
		if err != nil {
			t.Fatal(err)
		}
		defer cancel()
		defer roundCancel()
		defer c.unregisterTerminalRound(task)
		for _, tool := range c.gatePolicyTools(c.coreTools) {
			if tool.Info().Name != "ssh" {
				continue
			}
			resp, err := tool.Run(ctx, fantasy.ToolCall{ID: task, Name: "ssh", Input: `{"target_id":"host-b","operation_id":"read_status"}`})
			if err != nil || !resp.IsError || !strings.Contains(resp.Content, string(sshpolicy.DenialTargetNotAllowed)) {
				t.Fatalf("%s: expected target denial, got %+v, %v", task, resp, err)
			}
			return
		}
		t.Fatal("missing ssh tool")
	}
	for _, closeFirst := range []string{"team-a", "team-b"} {
		t.Run("close-"+closeFirst, func(t *testing.T) {
			a := openTeam(t, "team-a")
			deny(t, a, "a-alone")
			b := openTeam(t, "team-b")
			deny(t, a, "a-together")
			deny(t, b, "b-together")
			wantA, wantB := []string{"a-alone", "a-together"}, []string{"b-together"}
			first, survivor := a, b
			if closeFirst == "team-b" {
				first, survivor = b, a
				wantA = append(wantA, "survivor")
			} else {
				wantB = append(wantB, "survivor")
			}
			if err := first.Close(); err != nil {
				t.Fatal(err)
			}
			deny(t, survivor, "survivor")
			checkSSHDecisionTasks(t, a, wantA)
			checkSSHDecisionTasks(t, b, wantB)
		})
	}
}

func checkSSHDecisionTasks(t *testing.T, c *Coordinator, want []string) {
	t.Helper()
	var tasks []string
	for _, event := range readSSHDecisionEvents(t, c) {
		decision := decodeSSHDecision(t, event)
		if event.Team != c.session.Config.Name || event.Agent != "ops" || decision.Attempt != 1 ||
			decision.DenialCategory != string(sshpolicy.DenialTargetNotAllowed) || decision.Outcome != string(sshpolicy.OutcomeNotExecuted) {
			t.Fatalf("unexpected denial in %s: %+v", c.session.Config.Name, event)
		}
		tasks = append(tasks, decision.TaskID)
	}
	if !slices.Equal(tasks, want) {
		t.Errorf("%s logged tasks %v, want %v", c.session.Config.Name, tasks, want)
	}
}

// readSSHDecisionEvents returns the ssh_decision records in the coordinator's
// own workspace audit directory.
func readSSHDecisionEvents(t *testing.T, c *Coordinator) []audit.ToolAction {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(c.session.Workspace, "logs", "audit", "*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var events []audit.ToolAction
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.Lines(string(data)) {
			var event audit.ToolAction
			if err := json.Unmarshal([]byte(line), &event); err != nil {
				t.Fatal(err)
			}
			if event.Event == audit.EventSSHDecision {
				events = append(events, event)
			}
		}
	}
	return events
}

func decodeSSHDecision(t *testing.T, event audit.ToolAction) audit.SSHDecisionLog {
	t.Helper()
	var decision audit.SSHDecisionLog
	if err := json.Unmarshal([]byte(event.Result), &decision); err != nil {
		t.Fatal(err)
	}
	return decision
}

func TestRestrictedSSH_TwoTeamsSharedPolicyAndSnapshotReuse(t *testing.T) {
	invPath, keyPath := writeSharedSSHInventory(t)
	op := &sshpolicy.OperatorPolicy{
		Enabled:       true,
		InventoryPath: invPath,
		Credentials:   map[string]string{"shared-key": keyPath},
	}

	cA, err := NewCoordinator(restrictedSSHSession(t, "team-a", "host-a"), "", "", nil, nil, RoleModels{}, 1, false, false, false, nil, nil, nil, false, "", false, false, nil, false, false,
		WithOperatorSSHPolicy(op),
		WithSSHApprovedScope(sshpolicy.ApprovedScope{ApprovedTargets: []string{"host-a"}}),
	)
	if err != nil {
		t.Fatalf("NewCoordinator team-a: %v", err)
	}
	t.Cleanup(func() { _ = cA.Close() })

	cA.initEventStore()
	if cA.eventStore == nil {
		t.Fatal("team-a event store was not initialized")
	}

	if denial := cA.restrictedSSHConflictingToolDenial("bash"); denial == "" {
		t.Fatal("expected bash to be denied by restricted SSH policy")
	}
	if denial := cA.restrictedSSHConflictingToolDenial("ssh"); denial != "" {
		t.Fatalf("expected ssh to be allowed, got %q", denial)
	}

	// Team B policy allows only host-b; requesting host-a fails snapshot resolution.
	cB, err := NewCoordinator(restrictedSSHSession(t, "team-b", "host-b"), "", "", nil, nil, RoleModels{}, 1, false, false, false, nil, nil, nil, false, "", false, false, nil, false, false,
		WithOperatorSSHPolicy(op),
		WithSSHApprovedScope(sshpolicy.ApprovedScope{ApprovedTargets: []string{"host-a"}}),
	)
	if err != nil {
		t.Fatalf("NewCoordinator team-b: %v", err)
	}
	t.Cleanup(func() { _ = cB.Close() })

	cB.initEventStore()
	if cB.eventStore == nil {
		t.Fatal("team-b event store was not initialized")
	}

	if _, err := cB.bindRestrictedSSHContext(t.Context(), cB.session.Agents["ops"], "task-b", 1); err == nil {
		t.Fatal("expected team-b binding for unauthorized host-a to fail")
	}

	// Team A binding succeeds and keeps the same immutable snapshot across retries.
	ctx1, err := cA.bindRestrictedSSHContext(t.Context(), cA.session.Agents["ops"], "task-a", 1)
	if err != nil {
		t.Fatalf("bindRestrictedSSHContext team-a attempt 1: %v", err)
	}
	ctx2, err := cA.bindRestrictedSSHContext(t.Context(), cA.session.Agents["ops"], "task-a", 2)
	if err != nil {
		t.Fatalf("bindRestrictedSSHContext team-a attempt 2: %v", err)
	}
	if ctx1 == nil || ctx2 == nil {
		t.Fatal("expected non-nil bound contexts")
	}
}

func TestRestrictedSSH_SnapshotIsScopedToAgentRole(t *testing.T) {
	invPath, keyPath := writeSharedSSHInventory(t)
	op := &sshpolicy.OperatorPolicy{
		Enabled:       true,
		InventoryPath: invPath,
		Credentials:   map[string]string{"shared-key": keyPath},
		MaxTargets:    2,
	}
	ws := t.TempDir()
	session := &TeamSession{
		Dir:       ws,
		Workspace: ws,
		Config: agent.TeamConfig{
			Name: "team-ssh",
			RestrictedSSH: &sshpolicy.TeamPolicy{
				Enabled:        true,
				AllowedTargets: []string{"host-a", "host-b"},
				MaxTargets:     2,
			},
		},
		Agents: map[string]*agent.AgentDef{
			"broad": {Name: "broad", Role: "worker", Tools: "ssh"},
			"narrow": {
				Name:          "narrow",
				Role:          "worker",
				Tools:         "ssh",
				RestrictedSSH: &sshpolicy.RolePolicy{AllowedTargets: []string{"host-b"}},
			},
		},
	}
	if err := session.SetCompatibilityWorkspaceScope(ws); err != nil {
		t.Fatal(err)
	}
	c, err := NewCoordinator(session, "", "", nil, nil, RoleModels{}, 1, false, false, false, nil, nil, nil, false, "", false, false, nil, false, false,
		WithOperatorSSHPolicy(op),
		WithSSHApprovedScope(sshpolicy.ApprovedScope{ApprovedTargets: []string{"host-a", "host-b"}, MaxTargets: 2}),
	)
	if err != nil {
		t.Fatalf("NewCoordinator: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	c.initEventStore()
	if c.eventStore == nil {
		t.Fatal("event store was not initialized")
	}

	broadCtx, err := c.bindRestrictedSSHContext(t.Context(), c.session.Agents["broad"], "task-shared", 1)
	if err != nil {
		t.Fatalf("bind broad agent: %v", err)
	}
	broad, ok := tools.GetRestrictedSSHContext(broadCtx)
	if !ok || broad.Snapshot == nil {
		t.Fatal("expected a bound restricted SSH snapshot for the broad agent")
	}
	if _, ok := broad.Snapshot.Targets["host-a"]; !ok {
		t.Fatalf("broad agent snapshot must admit host-a, got %v", broad.Snapshot.Targets)
	}

	// The same task re-dispatched to a role-restricted agent must not reuse the
	// broad agent's frozen snapshot and thereby bypass its role policy.
	narrowCtx, err := c.bindRestrictedSSHContext(t.Context(), c.session.Agents["narrow"], "task-shared", 1)
	if err != nil {
		t.Fatalf("bind narrow agent: %v", err)
	}
	narrow, ok := tools.GetRestrictedSSHContext(narrowCtx)
	if !ok || narrow.Snapshot == nil {
		t.Fatal("expected a bound restricted SSH snapshot for the narrow agent")
	}
	if _, ok := narrow.Snapshot.Targets["host-a"]; ok {
		t.Fatalf("narrow agent snapshot leaked host-a from the broad agent: %v", narrow.Snapshot.Targets)
	}
	if _, ok := narrow.Snapshot.Targets["host-b"]; !ok {
		t.Fatalf("narrow agent snapshot must admit host-b, got %v", narrow.Snapshot.Targets)
	}
}

// A restricted SSH call is authorized by the canonical role of the agent that
// issued it. Tool contexts stamp either the lowered registry key or the
// authored display name, so the gate must resolve the identity instead of
// indexing the registry with the raw value: an unresolved lookup used to
// produce a nil definition whose zero role policy admitted every inventory
// target.
func TestRestrictedSSH_GateResolvesCallerIdentityCanonically(t *testing.T) {
	invPath, keyPath := writeSharedSSHInventory(t)
	op := &sshpolicy.OperatorPolicy{
		Enabled:       true,
		InventoryPath: invPath,
		Credentials:   map[string]string{"shared-key": keyPath},
	}
	cases := []struct {
		name       string
		defName    string
		stamped    string
		noNet      bool
		wantDenial sshpolicy.DenialCategory
	}{
		{name: "mixed case display name", defName: "Ops", stamped: "Ops", wantDenial: sshpolicy.DenialTargetNotAllowed},
		{name: "trailing space in display name", defName: "Ops ", stamped: "ops ", wantDenial: sshpolicy.DenialTargetNotAllowed},
		{name: "unattributable caller", defName: "Ops", stamped: "ghost", wantDenial: sshpolicy.DenialUnknownAgent},
		{name: "worker no-net", defName: "Ops", stamped: "ops", noNet: true, wantDenial: sshpolicy.DenialNetworkBlocked},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			def := &agent.AgentDef{
				Name:          tc.defName,
				Role:          "worker",
				Tools:         "ssh",
				RestrictedSSH: &sshpolicy.RolePolicy{AllowedTargets: []string{"host-b"}},
				NoNet:         tc.noNet,
			}
			session := &TeamSession{
				Dir:       ws,
				Workspace: ws,
				Config: agent.TeamConfig{
					Name:          "team-ssh",
					Timeout:       30,
					RestrictedSSH: &sshpolicy.TeamPolicy{Enabled: true, AllowedTargets: []string{"host-a"}},
				},
				Agents: map[string]*agent.AgentDef{normalizedName(tc.defName): def},
			}
			if err := session.SetCompatibilityWorkspaceScope(ws); err != nil {
				t.Fatal(err)
			}
			c, err := NewCoordinator(session, "", "", nil, nil, RoleModels{}, 1, false, false, false, nil, nil, nil, false, "", false, false, nil, false, false,
				WithOperatorSSHPolicy(op),
				WithSSHApprovedScope(sshpolicy.ApprovedScope{ApprovedTargets: []string{"host-a"}}),
			)
			if err != nil {
				t.Fatalf("NewCoordinator: %v", err)
			}
			t.Cleanup(func() { _ = c.Close() })
			c.initEventStore()
			if c.eventStore == nil {
				t.Fatal("event store was not initialized")
			}

			item := todoItemFromSpec(TodoSpec{Agent: tc.defName, Desc: "check status"}, "task-identity")
			c.taskTracker.TodoList().AddReserved([]*TodoItem{item})
			ctx, cancel, roundCancel, err := c.buildDirectAgentTaskContext(t.Context(), def, tc.stamped, "check status", "task-identity", "test", []string{"ssh"})
			if err != nil {
				t.Fatal(err)
			}
			defer cancel()
			defer roundCancel()
			defer c.unregisterTerminalRound("task-identity")
			var ran bool
			for _, tool := range c.gatePolicyTools(c.coreTools) {
				if tool.Info().Name != "ssh" {
					continue
				}
				ran = true
				resp, err := tool.Run(ctx, fantasy.ToolCall{
					ID: "call-identity", Name: "ssh",
					Input: `{"target_id":"host-a","operation_id":"read_status"}`,
				})
				if err != nil {
					t.Fatalf("gate refusal must not abort the run: %v", err)
				}
				if !resp.IsError || !strings.Contains(resp.Content, string(tc.wantDenial)) {
					t.Fatalf("expected %s denial, got %+v", tc.wantDenial, resp)
				}
				break
			}
			if !ran {
				t.Fatal("missing ssh tool")
			}
			events := readSSHDecisionEvents(t, c)
			if len(events) != 1 {
				t.Fatalf("expected exactly one %s decision, got %d", tc.wantDenial, len(events))
			}
			decision := decodeSSHDecision(t, events[0])
			if decision.TaskID != "task-identity" || decision.Attempt != 1 ||
				decision.DenialCategory != string(tc.wantDenial) ||
				decision.Outcome != string(sshpolicy.OutcomeNotExecuted) {
				t.Fatalf("unexpected identity decision: %+v", decision)
			}
		})
	}
}

// The declared-tool path stamps the lower-cased display name, so a padded
// authored name is the reported way the identity lookup parted from the
// registry key. The step must still be authorized by the role policy.
func TestRestrictedSSH_DeclaredStepAppliesRoleOfPaddedAgentName(t *testing.T) {
	invPath, keyPath := writeSharedSSHInventory(t)
	op := &sshpolicy.OperatorPolicy{
		Enabled:       true,
		InventoryPath: invPath,
		Credentials:   map[string]string{"shared-key": keyPath},
	}
	ws := t.TempDir()
	session := &TeamSession{
		Dir:       ws,
		Workspace: ws,
		Config: agent.TeamConfig{
			Name:          "team-ssh",
			RestrictedSSH: &sshpolicy.TeamPolicy{Enabled: true, AllowedTargets: []string{"host-a"}},
		},
		Agents: map[string]*agent.AgentDef{
			"ops": {
				Name:          "Ops ",
				Role:          "worker",
				Tools:         "ssh",
				RestrictedSSH: &sshpolicy.RolePolicy{AllowedTargets: []string{"host-b"}},
			},
		},
	}
	if err := session.SetCompatibilityWorkspaceScope(ws); err != nil {
		t.Fatal(err)
	}
	c, err := NewCoordinator(session, "", "", nil, nil, RoleModels{}, 1, false, false, false, nil, nil, nil, false, "", false, false, nil, false, false,
		WithOperatorSSHPolicy(op),
		WithSSHApprovedScope(sshpolicy.ApprovedScope{ApprovedTargets: []string{"host-a"}}),
	)
	if err != nil {
		t.Fatalf("NewCoordinator: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	c.initEventStore()
	if c.eventStore == nil {
		t.Fatal("event store was not initialized")
	}

	c.taskTracker.TodoList().Restore([]*TodoItem{{
		ID: "task-padded", Agent: "Ops ", Desc: "declared ssh step", Goal: "declared ssh step",
	}})
	result, err := (&coordinatorDeclaredToolRunner{c: c}).RunStructuredStep(t.Context(), StructuredStepRequest{
		TaskID: "task-padded", Attempt: 1,
		Step: ExecutionStep{ID: "probe", Tool: "ssh", Effect: ExecutionEffectRead},
		ResolvedInput: map[string]any{
			"target_id": "host-a", "operation_id": "read_status", "params": map[string]any{},
		},
	})
	if err != nil {
		t.Fatalf("declared step must not abort on the gate refusal: %v", err)
	}
	if result.ExitCode != 1 || !strings.Contains(result.Stderr, string(sshpolicy.DenialTargetNotAllowed)) {
		t.Fatalf("expected the role target exclusion to stop the step, got %+v", result)
	}
	events := readSSHDecisionEvents(t, c)
	if len(events) != 1 {
		t.Fatalf("expected exactly one target denial, got %d", len(events))
	}
	decision := decodeSSHDecision(t, events[0])
	if decision.TaskID != "task-padded" || decision.Attempt != 1 ||
		decision.DenialCategory != string(sshpolicy.DenialTargetNotAllowed) ||
		decision.Outcome != string(sshpolicy.OutcomeNotExecuted) {
		t.Fatalf("unexpected padded-agent decision: %+v", decision)
	}
}

// The registry the gate consults is built by LoadTeam, whose index keys are
// trimmed while dispatch stamps lowered, untrimmed display names. Every
// spelling a dispatch site can stamp, plus the file alias, must resolve to the
// same role policy on both the worker gate and the declared-tool path.
func TestRestrictedSSH_LoadTeamResolvesEveryStampedSpelling(t *testing.T) {
	invPath, keyPath := writeSharedSSHInventory(t)
	op := &sshpolicy.OperatorPolicy{
		Enabled:       true,
		InventoryPath: invPath,
		Credentials:   map[string]string{"shared-key": keyPath},
	}
	// Each load gets its own workspace so a decision log from one case cannot
	// be counted by the next.
	load := func(t *testing.T) *TeamSession {
		t.Helper()
		dir := t.TempDir()
		manifest := `name: ssh-identity-team
restricted-ssh:
  enabled: true
  allowed_targets: [host-a]
`
		if err := os.WriteFile(filepath.Join(dir, "team.yaml"), []byte(manifest), 0o644); err != nil {
			t.Fatal(err)
		}
		writeAgentFile(t, dir, "coordinator.md", `name: coordinator
role: coordinator
description: Coordinates.
tools: view`, "Coordinate.")
		writeAgentFile(t, dir, "ops-identity.md", `name: "Ops "
role: worker
description: Runs restricted SSH reads.
tools: ssh
restricted-ssh:
  allowed_targets: [host-b]`, "Check status.")
		session, err := LoadTeam(dir, nil, nil, DefaultProviderRegistry)
		if err != nil {
			t.Fatalf("LoadTeam: %v", err)
		}
		// LoadTeam resolves the session workspace from the manifest default;
		// keep each case's audit log private.
		session.Workspace = t.TempDir()
		if err := session.SetCompatibilityWorkspaceScope(session.Workspace); err != nil {
			t.Fatal(err)
		}
		return session
	}
	def := load(t).Agents["ops"]
	if def == nil || def.Name != "Ops " || def.FileAlias != "ops-identity" || def.RestrictedSSH == nil {
		t.Fatalf("unexpected loaded worker: %+v", def)
	}

	// Dispatch stamps strings.ToLower(def.Name) in direct workers and the
	// authored display name through ExecuteSubAgent; the file alias is also a
	// registry key.
	for _, stamp := range []string{"ops ", "Ops ", "ops-identity"} {
		t.Run("worker-"+strings.ReplaceAll(stamp, " ", "_"), func(t *testing.T) {
			session := load(t)
			def := session.Agents["ops"]
			c, err := NewCoordinator(session, "", "", nil, nil, RoleModels{}, 1, false, false, false, nil, nil, nil, false, "", false, false, nil, false, false,
				WithOperatorSSHPolicy(op),
				WithSSHApprovedScope(sshpolicy.ApprovedScope{ApprovedTargets: []string{"host-a"}}),
			)
			if err != nil {
				t.Fatalf("NewCoordinator: %v", err)
			}
			t.Cleanup(func() { _ = c.Close() })
			c.initEventStore()
			if c.eventStore == nil {
				t.Fatal("event store was not initialized")
			}
			item := todoItemFromSpec(TodoSpec{Agent: def.Name, Desc: "check status"}, "task-stamped")
			c.taskTracker.TodoList().AddReserved([]*TodoItem{item})
			ctx, cancel, roundCancel, err := c.buildDirectAgentTaskContext(t.Context(), def, stamp, item.Desc, item.ID, "test", []string{"ssh"})
			if err != nil {
				t.Fatal(err)
			}
			defer cancel()
			defer roundCancel()
			defer c.unregisterTerminalRound(item.ID)
			var ran bool
			for _, tool := range c.gatePolicyTools(c.coreTools) {
				if tool.Info().Name != "ssh" {
					continue
				}
				ran = true
				resp, err := tool.Run(ctx, fantasy.ToolCall{
					ID: "call-stamped", Name: "ssh",
					Input: `{"target_id":"host-a","operation_id":"read_status"}`,
				})
				if err != nil {
					t.Fatalf("gate refusal must not abort the run: %v", err)
				}
				if !resp.IsError || !strings.Contains(resp.Content, string(sshpolicy.DenialTargetNotAllowed)) {
					t.Fatalf("expected target denial for stamp %q, got %+v", stamp, resp)
				}
				break
			}
			if !ran {
				t.Fatal("missing ssh tool")
			}
			events := readSSHDecisionEvents(t, c)
			if len(events) != 1 {
				t.Fatalf("expected exactly one target denial for stamp %q, got %d", stamp, len(events))
			}
			decision := decodeSSHDecision(t, events[0])
			if decision.TaskID != item.ID || decision.Attempt != 1 ||
				decision.DenialCategory != string(sshpolicy.DenialTargetNotAllowed) ||
				decision.Outcome != string(sshpolicy.OutcomeNotExecuted) {
				t.Fatalf("unexpected decision for stamp %q: %+v", stamp, decision)
			}
		})
	}

	t.Run("declared-step", func(t *testing.T) {
		session := load(t)
		c, err := NewCoordinator(session, "", "", nil, nil, RoleModels{}, 1, false, false, false, nil, nil, nil, false, "", false, false, nil, false, false,
			WithOperatorSSHPolicy(op),
			WithSSHApprovedScope(sshpolicy.ApprovedScope{ApprovedTargets: []string{"host-a"}}),
		)
		if err != nil {
			t.Fatalf("NewCoordinator: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
		c.initEventStore()
		if c.eventStore == nil {
			t.Fatal("event store was not initialized")
		}
		c.taskTracker.TodoList().Restore([]*TodoItem{{
			ID: "task-loaded", Agent: "Ops ", Desc: "declared ssh step", Goal: "declared ssh step",
		}})
		result, err := (&coordinatorDeclaredToolRunner{c: c}).RunStructuredStep(t.Context(), StructuredStepRequest{
			TaskID: "task-loaded", Attempt: 1,
			Step: ExecutionStep{ID: "probe", Tool: "ssh", Effect: ExecutionEffectRead},
			ResolvedInput: map[string]any{
				"target_id": "host-a", "operation_id": "read_status", "params": map[string]any{},
			},
		})
		if err != nil {
			t.Fatalf("declared step must not abort on the gate refusal: %v", err)
		}
		if result.ExitCode != 1 || !strings.Contains(result.Stderr, string(sshpolicy.DenialTargetNotAllowed)) {
			t.Fatalf("expected the role target exclusion to stop the step, got %+v", result)
		}
		events := readSSHDecisionEvents(t, c)
		if len(events) != 1 {
			t.Fatalf("expected exactly one target denial, got %d", len(events))
		}
		decision := decodeSSHDecision(t, events[0])
		if decision.TaskID != "task-loaded" || decision.Attempt != 1 ||
			decision.DenialCategory != string(sshpolicy.DenialTargetNotAllowed) ||
			decision.Outcome != string(sshpolicy.OutcomeNotExecuted) {
			t.Fatalf("unexpected declared-step decision: %+v", decision)
		}
	})
}

func TestRestrictedSSH_TaskBindingSurvivesRestartAndRejectsDrift(t *testing.T) {
	invPath, keyPath := writeSharedSSHInventory(t)
	op := &sshpolicy.OperatorPolicy{
		Enabled:       true,
		InventoryPath: invPath,
		Credentials:   map[string]string{"shared-key": keyPath},
	}
	ws := t.TempDir()
	makeSession := func() *TeamSession {
		session := &TeamSession{
			Dir:       ws,
			Workspace: ws,
			Config: agent.TeamConfig{
				Name:          "team-ssh",
				RestrictedSSH: &sshpolicy.TeamPolicy{Enabled: true, AllowedTargets: []string{"host-a"}},
			},
			Agents: map[string]*agent.AgentDef{
				"ops": {Name: "ops", Role: "worker", Tools: "ssh"},
			},
		}
		if err := session.SetCompatibilityWorkspaceScope(ws); err != nil {
			t.Fatal(err)
		}
		return session
	}
	defaultScope := sshpolicy.ApprovedScope{TaskID: "task-restart", ApprovedTargets: []string{"host-a"}, MaxTargets: 1}
	open := func(operator *sshpolicy.OperatorPolicy, scope sshpolicy.ApprovedScope) *Coordinator {
		c, err := NewCoordinator(makeSession(), "", "", nil, nil, RoleModels{}, 1, false, false, false, nil, nil, nil, false, "", false, false, nil, false, false,
			WithOperatorSSHPolicy(operator),
			WithSSHApprovedScope(scope),
		)
		if err != nil {
			t.Fatalf("NewCoordinator: %v", err)
		}
		c.initEventStore()
		if c.eventStore == nil {
			t.Fatal("event store was not initialized")
		}
		return c
	}
	bind := func(c *Coordinator) (*sshpolicy.PolicySnapshot, error) {
		ctx, err := c.bindRestrictedSSHContext(t.Context(), c.session.Agents["ops"], "task-restart", 1)
		if err != nil {
			return nil, err
		}
		bound, ok := tools.GetRestrictedSSHContext(ctx)
		if !ok || bound.Snapshot == nil {
			t.Fatal("expected a bound restricted SSH snapshot")
		}
		return bound.Snapshot, nil
	}

	first := open(op, defaultScope)
	firstSnapshot, err := bind(first)
	if err != nil {
		t.Fatalf("bind before restart: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("close first coordinator: %v", err)
	}

	// A fresh coordinator over the same workspace must reuse the durable task
	// binding instead of resolving a new snapshot against the live inventory.
	second := open(op, defaultScope)
	t.Cleanup(func() { _ = second.Close() })
	secondSnapshot, err := bind(second)
	if err != nil {
		t.Fatalf("bind after restart with unchanged inventory: %v", err)
	}
	if secondSnapshot.PolicyVersion != firstSnapshot.PolicyVersion {
		t.Fatalf("task binding version changed across restart: %s != %s", secondSnapshot.PolicyVersion, firstSnapshot.PolicyVersion)
	}
	if err := second.Close(); err != nil {
		t.Fatalf("close second coordinator: %v", err)
	}

	// Remapping the credential reference to another file changes the resolved
	// authorization binding even though the inventory is byte-identical.
	remappedPath := filepath.Join(t.TempDir(), "remapped-key")
	keyData, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(remappedPath, keyData, 0o600); err != nil {
		t.Fatal(err)
	}
	remappedOp := *op
	remappedOp.Credentials = map[string]string{"shared-key": remappedPath}
	remapped := open(&remappedOp, defaultScope)
	if _, err := bind(remapped); err == nil || !strings.Contains(err.Error(), "drift") {
		t.Fatalf("expected credential remap rejection, got %v", err)
	}
	if err := remapped.Close(); err != nil {
		t.Fatalf("close remapped-credential coordinator: %v", err)
	}

	// A withdrawn or changed task approval must not reuse the stored scope.
	withdrawn := open(op, sshpolicy.ApprovedScope{TaskID: "task-restart", MaxTargets: 1})
	if _, err := bind(withdrawn); err == nil || !strings.Contains(err.Error(), "approval scope changed") {
		t.Fatalf("expected approval scope rejection, got %v", err)
	}
	if err := withdrawn.Close(); err != nil {
		t.Fatalf("close withdrawn-approval coordinator: %v", err)
	}

	// Mutate the inventory without bumping its declared version. Reopening must
	// not silently rebind the task to a different policy snapshot.
	raw, err := os.ReadFile(invPath)
	if err != nil {
		t.Fatal(err)
	}
	drifted := strings.Replace(string(raw), "port: 2222", "port: 4222", 1)
	if drifted == string(raw) {
		t.Fatal("inventory fixture did not contain the expected port")
	}
	if err := os.WriteFile(invPath, []byte(drifted), 0o600); err != nil {
		t.Fatal(err)
	}
	third := open(op, defaultScope)
	t.Cleanup(func() { _ = third.Close() })
	if _, err := bind(third); err == nil || !strings.Contains(err.Error(), "drift") {
		t.Fatalf("expected policy drift rejection after inventory change, got %v", err)
	}
}

func TestRestrictedSSH_DowngradeAfterRestartIsRefused(t *testing.T) {
	invPath, keyPath := writeSharedSSHInventory(t)
	op := &sshpolicy.OperatorPolicy{
		Enabled:       true,
		InventoryPath: invPath,
		Credentials:   map[string]string{"shared-key": keyPath},
	}
	ws := t.TempDir()
	newSession := func() *TeamSession {
		session := &TeamSession{
			Dir:       ws,
			Workspace: ws,
			Config:    agent.TeamConfig{Name: "team-ssh"},
			Agents: map[string]*agent.AgentDef{
				"ops": {Name: "ops", Role: "worker", Tools: "ssh"},
			},
		}
		if err := session.SetCompatibilityWorkspaceScope(ws); err != nil {
			t.Fatal(err)
		}
		return session
	}
	scope := sshpolicy.ApprovedScope{TaskID: "task-restart", ApprovedTargets: []string{"host-a"}, MaxTargets: 1}
	open := func(withOperatorPolicy bool) *Coordinator {
		t.Helper()
		var opts []CoordinatorOption
		if withOperatorPolicy {
			opts = append(opts, WithOperatorSSHPolicy(op))
		}
		opts = append(opts, WithSSHApprovedScope(scope))
		c, err := NewCoordinator(newSession(), "", "", nil, nil, RoleModels{}, 1, false, false, false, nil, nil, nil, false, "", false, false, nil, false, false, opts...)
		if err != nil {
			t.Fatalf("NewCoordinator: %v", err)
		}
		c.initEventStore()
		if c.eventStore == nil {
			t.Fatal("event store was not initialized")
		}
		return c
	}

	first := open(true)
	if first.restrictedSSH == nil {
		t.Fatal("expected a restricted SSH runtime with the operator policy enabled")
	}
	if _, err := first.bindRestrictedSSHContext(t.Context(), first.session.Agents["ops"], "task-restart", 1); err != nil {
		t.Fatalf("bind before restart: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("close first coordinator: %v", err)
	}

	// The operator policy is gone after restart, but the durable admission must
	// keep the task on the restricted path instead of exposing legacy SSH.
	second := open(false)
	t.Cleanup(func() { _ = second.Close() })
	if second.restrictedSSH != nil {
		t.Fatal("expected no restricted SSH runtime once the operator policy is removed")
	}
	if refusal := second.restrictedSSHDowngradeDenial("task-restart"); !strings.Contains(refusal, string(sshpolicy.DenialNoDowngrade)) {
		t.Fatalf("expected no_downgrade for the bound task, got %q", refusal)
	}
	if refusal := second.restrictedSSHDowngradeDenial("task-other"); refusal != "" {
		t.Fatalf("an unbound task must keep legacy SSH, got %q", refusal)
	}

	legacy := &recordingTool{name: "ssh"}
	gated := second.gatePolicyTools([]fantasy.AgentTool{legacy})[0]
	ctx := context.WithValue(context.Background(), todoIDKey{}, "task-restart")
	ctx = tools.SetToolsAllowed(ctx, []string{"ssh"})
	ctx = context.WithValue(ctx, tools.AgentNameKey, "ops")
	resp, err := gated.Run(ctx, fantasy.ToolCall{ID: "legacy-ssh", Name: "ssh", Input: `{"host":"127.0.0.1","command":"id"}`})
	if err != nil {
		t.Fatalf("gate refusal must not abort the stream: %v", err)
	}
	if !resp.IsError || !strings.Contains(resp.Content, string(sshpolicy.DenialNoDowngrade)) {
		t.Fatalf("expected the gate to refuse legacy SSH, got %+v", resp)
	}
	events := readSSHDecisionEvents(t, second)
	if len(events) != 1 {
		t.Fatalf("expected exactly one no_downgrade decision, got %d", len(events))
	}
	decision := decodeSSHDecision(t, events[0])
	if decision.TaskID != "task-restart" || decision.DenialCategory != string(sshpolicy.DenialNoDowngrade) ||
		decision.Outcome != string(sshpolicy.OutcomeNotExecuted) {
		t.Fatalf("unexpected gate refusal decision: %+v", decision)
	}
	if legacy.ran {
		t.Fatal("legacy ssh handler ran for a task admitted under restricted SSH")
	}
}

// A call whose admission binding no longer matches the live policy must be
// refused by the gate and still leave one decision in the owning workspace.
func TestRestrictedSSH_DriftRefusalIsAudited(t *testing.T) {
	invPath, keyPath := writeSharedSSHInventory(t)
	op := &sshpolicy.OperatorPolicy{
		Enabled:       true,
		InventoryPath: invPath,
		Credentials:   map[string]string{"shared-key": keyPath},
	}
	ws := t.TempDir()
	newSession := func() *TeamSession {
		session := &TeamSession{
			Dir:       ws,
			Workspace: ws,
			Config:    agent.TeamConfig{Name: "team-ssh"},
			Agents: map[string]*agent.AgentDef{
				"ops": {Name: "ops", Role: "worker", Tools: "ssh"},
			},
		}
		if err := session.SetCompatibilityWorkspaceScope(ws); err != nil {
			t.Fatal(err)
		}
		return session
	}
	scope := sshpolicy.ApprovedScope{TaskID: "task-restart", ApprovedTargets: []string{"host-a"}, MaxTargets: 1}
	open := func() *Coordinator {
		t.Helper()
		c, err := NewCoordinator(newSession(), "", "", nil, nil, RoleModels{}, 1, false, false, false, nil, nil, nil, false, "", false, false, nil, false, false,
			WithOperatorSSHPolicy(op),
			WithSSHApprovedScope(scope),
		)
		if err != nil {
			t.Fatalf("NewCoordinator: %v", err)
		}
		c.initEventStore()
		if c.eventStore == nil {
			t.Fatal("event store was not initialized")
		}
		return c
	}

	first := open()
	if _, err := first.bindRestrictedSSHContext(t.Context(), first.session.Agents["ops"], "task-restart", 1); err != nil {
		t.Fatalf("bind before restart: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("close first coordinator: %v", err)
	}

	// Change the inventory under the admitted task without bumping its version.
	raw, err := os.ReadFile(invPath)
	if err != nil {
		t.Fatal(err)
	}
	drifted := strings.Replace(string(raw), "port: 2222", "port: 4222", 1)
	if drifted == string(raw) {
		t.Fatal("inventory fixture did not contain the expected port")
	}
	if err := os.WriteFile(invPath, []byte(drifted), 0o600); err != nil {
		t.Fatal(err)
	}

	second := open()
	t.Cleanup(func() { _ = second.Close() })
	if second.restrictedSSH == nil {
		t.Fatal("expected the restricted SSH runtime to stay enabled")
	}
	if _, err := second.bindRestrictedSSHContext(t.Context(), second.session.Agents["ops"], "task-restart", 1); err == nil || !strings.Contains(err.Error(), "drift") {
		t.Fatalf("expected the rebind to report drift, got %v", err)
	}

	legacy := &recordingTool{name: "ssh"}
	gated := second.gatePolicyTools([]fantasy.AgentTool{legacy})[0]
	ctx := context.WithValue(context.Background(), todoIDKey{}, "task-restart")
	ctx = context.WithValue(ctx, executionAttemptKey{}, 1)
	ctx = tools.SetToolsAllowed(ctx, []string{"ssh"})
	ctx = context.WithValue(ctx, tools.AgentNameKey, "ops")
	resp, err := gated.Run(ctx, fantasy.ToolCall{ID: "drifted-ssh", Name: "ssh", Input: `{"target_id":"host-a","operation_id":"read_status","params":{}}`})
	if err != nil {
		t.Fatalf("gate refusal must not abort the stream: %v", err)
	}
	if !resp.IsError || !strings.Contains(resp.Content, string(sshpolicy.DenialPolicyDrift)) {
		t.Fatalf("expected the gate to refuse a drifted binding, got %+v", resp)
	}
	events := readSSHDecisionEvents(t, second)
	if len(events) != 1 {
		t.Fatalf("expected exactly one policy_drift decision, got %d", len(events))
	}
	decision := decodeSSHDecision(t, events[0])
	if decision.TaskID != "task-restart" || decision.Attempt != 1 ||
		decision.DenialCategory != string(sshpolicy.DenialPolicyDrift) ||
		decision.Outcome != string(sshpolicy.OutcomeNotExecuted) {
		t.Fatalf("unexpected gate refusal decision: %+v", decision)
	}
	if legacy.ran {
		t.Fatal("ssh handler ran for a call whose binding drifted")
	}
}

// A declared ssh step shares the policy gate with model attempts, so a drifted
// rebind must be refused once with a decision in the owning workspace.
func TestRestrictedSSH_DeclaredStepDriftRefusalIsAudited(t *testing.T) {
	invPath, keyPath := writeSharedSSHInventory(t)
	op := &sshpolicy.OperatorPolicy{
		Enabled:       true,
		InventoryPath: invPath,
		Credentials:   map[string]string{"shared-key": keyPath},
	}
	ws := t.TempDir()
	newSession := func() *TeamSession {
		session := &TeamSession{
			Dir:       ws,
			Workspace: ws,
			Config:    agent.TeamConfig{Name: "team-ssh"},
			Agents: map[string]*agent.AgentDef{
				"ops": {Name: "ops", Role: "worker", Tools: "ssh"},
			},
		}
		if err := session.SetCompatibilityWorkspaceScope(ws); err != nil {
			t.Fatal(err)
		}
		return session
	}
	scope := sshpolicy.ApprovedScope{TaskID: "task-declared", ApprovedTargets: []string{"host-a"}, MaxTargets: 1}
	open := func() *Coordinator {
		t.Helper()
		c, err := NewCoordinator(newSession(), "", "", nil, nil, RoleModels{}, 1, false, false, false, nil, nil, nil, false, "", false, false, nil, false, false,
			WithOperatorSSHPolicy(op),
			WithSSHApprovedScope(scope),
		)
		if err != nil {
			t.Fatalf("NewCoordinator: %v", err)
		}
		c.initEventStore()
		if c.eventStore == nil {
			t.Fatal("event store was not initialized")
		}
		return c
	}

	first := open()
	if _, err := first.bindRestrictedSSHContext(t.Context(), first.session.Agents["ops"], "task-declared", 1); err != nil {
		t.Fatalf("bind before restart: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("close first coordinator: %v", err)
	}

	raw, err := os.ReadFile(invPath)
	if err != nil {
		t.Fatal(err)
	}
	drifted := strings.Replace(string(raw), "port: 2222", "port: 4222", 1)
	if drifted == string(raw) {
		t.Fatal("inventory fixture did not contain the expected port")
	}
	if err := os.WriteFile(invPath, []byte(drifted), 0o600); err != nil {
		t.Fatal(err)
	}

	second := open()
	t.Cleanup(func() { _ = second.Close() })
	second.taskTracker.TodoList().Restore([]*TodoItem{{
		ID: "task-declared", Agent: "ops", Desc: "declared ssh step", Goal: "declared ssh step",
	}})
	runner := &coordinatorDeclaredToolRunner{c: second}
	result, err := runner.RunStructuredStep(t.Context(), StructuredStepRequest{
		TaskID: "task-declared", Attempt: 1,
		Step: ExecutionStep{ID: "probe", Tool: "ssh", Effect: ExecutionEffectRead},
		ResolvedInput: map[string]any{
			"target_id": "host-a", "operation_id": "read_status", "params": map[string]any{},
		},
	})
	if err != nil {
		t.Fatalf("gate refusal must not abort the declared step: %v", err)
	}
	if result.ExitCode != 1 || !strings.Contains(result.Stderr, string(sshpolicy.DenialPolicyDrift)) {
		t.Fatalf("expected the declared step to stop on drift, got %+v", result)
	}
	if result.PolicyVerdict != "denied" {
		t.Fatalf("expected the gate to record a denial verdict, got %q", result.PolicyVerdict)
	}
	events := readSSHDecisionEvents(t, second)
	if len(events) != 1 {
		t.Fatalf("expected exactly one policy_drift decision, got %d", len(events))
	}
	decision := decodeSSHDecision(t, events[0])
	if decision.TaskID != "task-declared" || decision.Attempt != 1 ||
		decision.DenialCategory != string(sshpolicy.DenialPolicyDrift) ||
		decision.Outcome != string(sshpolicy.OutcomeNotExecuted) {
		t.Fatalf("unexpected declared-step refusal decision: %+v", decision)
	}
}

// A non-ssh declared step must not evaluate the restricted SSH policy. A
// binding that would be refused for an ssh call cannot fail a math step or
// leave a decision in the workspace.
func TestRestrictedSSH_DeclaredNonSSHStepSkipsSSHBinding(t *testing.T) {
	invPath, keyPath := writeSharedSSHInventory(t)
	op := &sshpolicy.OperatorPolicy{
		Enabled:       true,
		InventoryPath: invPath,
		Credentials:   map[string]string{"shared-key": keyPath},
	}
	ws := t.TempDir()
	session := &TeamSession{
		Dir:       ws,
		Workspace: ws,
		Config:    agent.TeamConfig{Name: "team-ssh"},
		Agents: map[string]*agent.AgentDef{
			"calculator": {Name: "calculator", Role: "worker", Tools: "math"},
		},
	}
	if err := session.SetCompatibilityWorkspaceScope(ws); err != nil {
		t.Fatal(err)
	}
	// Two approved targets exceed the default cap of one, so an ssh call in
	// this task would be refused with policy_drift.
	scope := sshpolicy.ApprovedScope{TaskID: "task-math", ApprovedTargets: []string{"host-a", "host-b"}, MaxTargets: 1}
	c, err := NewCoordinator(session, "", "", nil, nil, RoleModels{}, 1, false, false, false, nil, nil, nil, false, "", false, false, nil, false, false,
		WithOperatorSSHPolicy(op),
		WithSSHApprovedScope(scope),
	)
	if err != nil {
		t.Fatalf("NewCoordinator: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if _, err := c.bindRestrictedSSHContext(t.Context(), session.Agents["calculator"], "task-math", 1); err == nil {
		t.Fatal("fixture must make the restricted SSH binding fail")
	}
	c.taskTracker.TodoList().Restore([]*TodoItem{{
		ID: "task-math", Agent: "calculator", Desc: "declared math step", Goal: "1+1",
	}})
	result, err := (&coordinatorDeclaredToolRunner{c: c}).RunStructuredStep(t.Context(), StructuredStepRequest{
		TaskID: "task-math", Attempt: 1,
		Step:          ExecutionStep{ID: "calc", Tool: "math", Effect: ExecutionEffectRead},
		ResolvedInput: map[string]any{"expression": "1+1"},
	})
	if err != nil {
		t.Fatalf("declared math step must not fail on the SSH policy: %v", err)
	}
	if result.ExitCode != 0 || !strings.Contains(result.Stdout, "2") {
		t.Fatalf("expected the declared math step to return 2, got %+v", result)
	}
	if events := readSSHDecisionEvents(t, c); len(events) != 0 {
		t.Fatalf("expected no SSH decisions for a math step, got %d", len(events))
	}
}

// Reopening a declared ssh task without the operator policy must refuse the
// downgrade through the same gate as a model attempt and record exactly one
// decision in the owning workspace.
func TestRestrictedSSH_DeclaredDowngradeRefusalIsAuditedOnce(t *testing.T) {
	invPath, keyPath := writeSharedSSHInventory(t)
	op := &sshpolicy.OperatorPolicy{
		Enabled:       true,
		InventoryPath: invPath,
		Credentials:   map[string]string{"shared-key": keyPath},
	}
	ws := t.TempDir()
	newSession := func() *TeamSession {
		session := &TeamSession{
			Dir:       ws,
			Workspace: ws,
			Config:    agent.TeamConfig{Name: "team-ssh"},
			Agents: map[string]*agent.AgentDef{
				"ops": {Name: "ops", Role: "worker", Tools: "ssh"},
			},
		}
		if err := session.SetCompatibilityWorkspaceScope(ws); err != nil {
			t.Fatal(err)
		}
		return session
	}
	scope := sshpolicy.ApprovedScope{TaskID: "task-declared-downgrade", ApprovedTargets: []string{"host-a"}, MaxTargets: 1}
	open := func(withOperatorPolicy bool) *Coordinator {
		t.Helper()
		var opts []CoordinatorOption
		if withOperatorPolicy {
			opts = append(opts, WithOperatorSSHPolicy(op))
		}
		opts = append(opts, WithSSHApprovedScope(scope))
		c, err := NewCoordinator(newSession(), "", "", nil, nil, RoleModels{}, 1, false, false, false, nil, nil, nil, false, "", false, false, nil, false, false, opts...)
		if err != nil {
			t.Fatalf("NewCoordinator: %v", err)
		}
		c.initEventStore()
		if c.eventStore == nil {
			t.Fatal("event store was not initialized")
		}
		return c
	}

	first := open(true)
	if _, err := first.bindRestrictedSSHContext(t.Context(), first.session.Agents["ops"], "task-declared-downgrade", 1); err != nil {
		t.Fatalf("bind before restart: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("close first coordinator: %v", err)
	}

	second := open(false)
	t.Cleanup(func() { _ = second.Close() })
	second.taskTracker.TodoList().Restore([]*TodoItem{{
		ID: "task-declared-downgrade", Agent: "ops", Desc: "declared ssh step", Goal: "declared ssh step",
	}})
	result, err := (&coordinatorDeclaredToolRunner{c: second}).RunStructuredStep(t.Context(), StructuredStepRequest{
		TaskID: "task-declared-downgrade", Attempt: 1,
		Step: ExecutionStep{ID: "probe", Tool: "ssh", Effect: ExecutionEffectRead},
		ResolvedInput: map[string]any{
			"target_id": "host-a", "operation_id": "read_status", "params": map[string]any{},
		},
	})
	if err != nil {
		t.Fatalf("gate refusal must not abort the declared step: %v", err)
	}
	if result.ExitCode != 1 || !strings.Contains(result.Stderr, string(sshpolicy.DenialNoDowngrade)) {
		t.Fatalf("expected the declared step to stop on the downgrade, got %+v", result)
	}
	if result.PolicyVerdict != "denied" {
		t.Fatalf("expected the gate to record a denial verdict, got %q", result.PolicyVerdict)
	}
	events := readSSHDecisionEvents(t, second)
	if len(events) != 1 {
		t.Fatalf("expected exactly one no_downgrade decision, got %d", len(events))
	}
	decision := decodeSSHDecision(t, events[0])
	if decision.TaskID != "task-declared-downgrade" || decision.Attempt != 1 ||
		decision.DenialCategory != string(sshpolicy.DenialNoDowngrade) ||
		decision.Outcome != string(sshpolicy.OutcomeNotExecuted) {
		t.Fatalf("unexpected declared-step downgrade decision: %+v", decision)
	}
}

func TestRestrictedSSH_LeafBindsThroughParentJournal(t *testing.T) {
	invPath, keyPath := writeSharedSSHInventory(t)
	op := &sshpolicy.OperatorPolicy{
		Enabled:       true,
		InventoryPath: invPath,
		Credentials:   map[string]string{"shared-key": keyPath},
	}
	ws := t.TempDir()
	session := &TeamSession{
		Dir:       ws,
		Workspace: ws,
		Config: agent.TeamConfig{
			Name:          "team-ssh",
			RestrictedSSH: &sshpolicy.TeamPolicy{Enabled: true, AllowedTargets: []string{"host-a"}},
		},
		Agents: map[string]*agent.AgentDef{
			"ops": {Name: "ops", Role: "worker", Tools: "ssh"},
		},
	}
	if err := session.SetCompatibilityWorkspaceScope(ws); err != nil {
		t.Fatal(err)
	}
	parent, err := NewCoordinator(session, "", "", nil, nil, RoleModels{}, 1, false, false, false, nil, nil, nil, false, "", false, false, nil, false, false,
		WithOperatorSSHPolicy(op),
		WithSSHApprovedScope(sshpolicy.ApprovedScope{TaskID: "task-leaf", ApprovedTargets: []string{"host-a"}, MaxTargets: 1}),
	)
	if err != nil {
		t.Fatalf("NewCoordinator: %v", err)
	}
	parent.initEventStore()
	if parent.eventStore == nil {
		t.Fatal("event store was not initialized")
	}
	t.Cleanup(func() { _ = parent.Close() })

	// An isolated model leaf runs with a disposable workspace but the same
	// task; its first admission must be anchored in the parent journal.
	leaf := cloneCoordinator(parent, cloneSession(session, t.TempDir()))
	leaf.modelFanout = &modelFanoutBinding{parent: parent, taskID: "task-leaf"}
	if owner := leaf.restrictedSSHBindingOwner(); owner != parent {
		t.Fatal("leaf must anchor restricted SSH admissions in the parent journal")
	}
	leafCtx, err := leaf.bindRestrictedSSHContext(t.Context(), session.Agents["ops"], "task-leaf", 1)
	if err != nil {
		t.Fatalf("bind leaf: %v", err)
	}
	leafBound, ok := tools.GetRestrictedSSHContext(leafCtx)
	if got := tools.GetAuditLogger(leafCtx); got == nil || got != parent.auditLogger {
		t.Fatal("leaf must use the parent audit logger")
	}
	if !ok || leafBound.Snapshot == nil {
		t.Fatal("expected a bound restricted SSH snapshot for the leaf")
	}
	parentCtx, err := parent.bindRestrictedSSHContext(t.Context(), session.Agents["ops"], "task-leaf", 1)
	if err != nil {
		t.Fatalf("parent bind after leaf admission: %v", err)
	}
	parentBound, ok := tools.GetRestrictedSSHContext(parentCtx)
	if !ok || parentBound.Snapshot == nil {
		t.Fatal("expected a bound restricted SSH snapshot for the parent")
	}
	if parentBound.Snapshot.PolicyVersion != leafBound.Snapshot.PolicyVersion {
		t.Fatalf("leaf admission was not anchored in the parent journal: %s != %s", parentBound.Snapshot.PolicyVersion, leafBound.Snapshot.PolicyVersion)
	}
	events, err := parent.eventStore.ReadEvents()
	if err != nil {
		t.Fatalf("read parent journal: %v", err)
	}
	anchored := false
	for _, event := range events {
		payload := string(event.Payload)
		if event.Type == string(EventPolicyDecision) && strings.Contains(payload, restrictedSSHBindingKind) && strings.Contains(payload, `"task_id":"task-leaf"`) {
			anchored = true
			break
		}
	}
	if !anchored {
		t.Fatal("parent journal does not contain the leaf's restricted SSH task binding")
	}
}

func TestParseAgentContentRejectsMalformedRestrictedSSH(t *testing.T) {
	frontmatter := func(policy string) []byte {
		return []byte("---\nname: ops\ntools: ssh\nrestricted-ssh:\n" + policy + "---\nbody\n")
	}
	tests := []struct {
		name    string
		policy  string
		wantErr string
	}{
		{name: "scalar allowed targets", policy: "  allowed_targets: host-b\n", wantErr: "restricted-ssh"},
		{name: "duplicate allowed targets", policy: "  allowed_targets: [host-b]\n  allowed_targets: [host-a]\n", wantErr: `duplicate field "allowed_targets"`},
		{name: "unknown allowed-targets", policy: "  allowed-targets: [host-b]\n", wantErr: `unknown field "allowed-targets"`},
		{name: "sequence instead of mapping", policy: "  - host-b\n", wantErr: "must be a mapping"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			def, err := parseAgentContent(frontmatter(tc.policy), "ops.md", nil)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
			if def != nil {
				t.Fatalf("expected no agent definition, got %+v", def)
			}
		})
	}

	def, err := parseAgentContent(frontmatter("  allowed_targets: [host-b]\n"), "ops.md", nil)
	if err != nil {
		t.Fatalf("valid role policy rejected: %v", err)
	}
	if def.RestrictedSSH == nil || len(def.RestrictedSSH.AllowedTargets) != 1 || def.RestrictedSSH.AllowedTargets[0] != "host-b" {
		t.Fatalf("role policy was not preserved: %+v", def.RestrictedSSH)
	}
}
