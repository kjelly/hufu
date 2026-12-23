package sshpolicy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testHostKeyEd25519 = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"

func validTestInventoryYAML() string {
	return `version: "2026-12-22.1"
targets:
  - target_id: host-a
    environment: staging
    endpoint: 127.0.0.1
    port: 2222
    user: ops
    credential_ref: cred-a
    host_keys:
      - "` + testHostKeyEd25519 + `"
    allowed_operations:
      - read_status
      - apply_config
  - target_id: host-b
    environment: prod
    endpoint: 127.0.0.2
    port: 2223
    user: ops
    credential_ref: cred-b
    host_keys:
      - "` + testHostKeyEd25519 + `"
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
        unit:
          type: string
  - operation_id: apply_config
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
}

func TestParseInventory_Validation(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name: "valid inventory",
			yaml: validTestInventoryYAML(),
		},
		{
			name:    "unknown field rejected",
			yaml:    validTestInventoryYAML() + "extra_field: oops\n",
			wantErr: "field extra_field not found",
		},
		{
			name:    "duplicate key rejected",
			yaml:    "version: \"1\"\nversion: \"2\"\n",
			wantErr: "duplicate YAML key",
		},
		{
			name:    "trailing document rejected",
			yaml:    validTestInventoryYAML() + "---\nversion: \"2\"\n",
			wantErr: "single document",
		},
		{
			name:    "duplicate target_id rejected",
			yaml:    strings.Replace(validTestInventoryYAML(), "target_id: host-b", "target_id: host-a", 1),
			wantErr: "duplicate target_id",
		},
		{
			name:    "option-like endpoint rejected",
			yaml:    strings.Replace(validTestInventoryYAML(), "endpoint: 127.0.0.1", "endpoint: -oProxyCommand=id", 1),
			wantErr: "must not start with '-'",
		},
		{
			name:    "user@host endpoint rejected",
			yaml:    strings.Replace(validTestInventoryYAML(), "endpoint: 127.0.0.1", "endpoint: root@127.0.0.1", 1),
			wantErr: "must not contain '@'",
		},
		{
			name:    "hostname endpoint rejected",
			yaml:    strings.Replace(validTestInventoryYAML(), "endpoint: 127.0.0.1", "endpoint: app.example.com", 1),
			wantErr: "literal IP address",
		},
		{
			name:    "IPv6 zone endpoint rejected",
			yaml:    strings.Replace(validTestInventoryYAML(), "endpoint: 127.0.0.1", "endpoint: fe80::1%eth0", 1),
			wantErr: "IPv6 zone",
		},
		{
			name:    "invalid host key rejected",
			yaml:    strings.Replace(validTestInventoryYAML(), testHostKeyEd25519, "* invalid-key", 1),
			wantErr: "host_keys",
		},
		{
			name:    "truncated host key rejected",
			yaml:    strings.Replace(validTestInventoryYAML(), testHostKeyEd25519, testHostKeyEd25519[:len(testHostKeyEd25519)-4], 1),
			wantErr: "host_keys[0]",
		},
		{
			name: "truncated host key beside a valid pin rejected",
			yaml: strings.Replace(validTestInventoryYAML(), `"`+testHostKeyEd25519+`"`,
				`"`+testHostKeyEd25519+`"`+"\n      - "+`"`+testHostKeyEd25519[:len(testHostKeyEd25519)-4]+`"`, 1),
			wantErr: "host_keys[1]",
		},
		{
			name:    "host key type not matching its blob rejected",
			yaml:    strings.Replace(validTestInventoryYAML(), testHostKeyEd25519, strings.Replace(testHostKeyEd25519, "ssh-ed25519", "ssh-rsa", 1), 1),
			wantErr: "does not match",
		},
		{
			name:    "host key with trailing bytes rejected",
			yaml:    strings.Replace(validTestInventoryYAML(), testHostKeyEd25519, testHostKeyEd25519+"AAAA", 1),
			wantErr: "host_keys[0]",
		},
		{
			name:    "shell metacharacter entrypoint rejected",
			yaml:    strings.Replace(validTestInventoryYAML(), "/usr/local/bin/ops-entry", "/bin/sh -c id", 1),
			wantErr: "remote_entrypoint",
		},
		{
			name:    "unknown operation reference rejected",
			yaml:    strings.Replace(validTestInventoryYAML(), "- read_status\n      - apply_config", "- missing_op", 1),
			wantErr: "unknown operation",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inv, digest, err := ParseInventory([]byte(tt.yaml))
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error %q does not contain %q", err.Error(), tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if inv == nil || len(digest) != 64 {
				t.Fatalf("expected valid inventory and sha256 digest, got %v %q", inv, digest)
			}
		})
	}
}

func TestResolveSnapshot_IntersectionAndCap(t *testing.T) {
	inv, digest, err := ParseInventory([]byte(validTestInventoryYAML()))
	if err != nil {
		t.Fatalf("ParseInventory: %v", err)
	}

	t.Run("default cap rejects two admitted targets without explicit max_targets", func(t *testing.T) {
		_, err := ResolveSnapshot(inv, digest, "/inv.yaml", OperatorPolicy{}, TeamPolicy{}, RolePolicy{}, ApprovedScope{TaskID: "t1"})
		if err == nil || !strings.Contains(err.Error(), "exceed max_targets") {
			t.Fatalf("expected max_targets error, got %v", err)
		}
	})

	t.Run("single target read-only intersection succeeds", func(t *testing.T) {
		snap, err := ResolveSnapshot(inv, digest, "/inv.yaml",
			OperatorPolicy{AllowedTargets: []string{"host-a", "host-b"}},
			TeamPolicy{AllowedEnvironments: []string{"staging"}, AllowMutations: false},
			RolePolicy{AllowedOperations: []string{"read_status", "apply_config"}},
			ApprovedScope{TaskID: "t1", ApprovedTargets: []string{"host-a"}},
		)
		if err != nil {
			t.Fatalf("ResolveSnapshot: %v", err)
		}
		if len(snap.Targets) != 1 || !snap.TargetOperations["host-a"]["read_status"] {
			t.Fatalf("unexpected snapshot targets/ops: %#v", snap.TargetOperations)
		}
		if snap.TargetOperations["host-a"]["apply_config"] {
			t.Fatalf("mutating operation should be filtered when AllowMutations=false")
		}
		if snap.PolicyVersion == "" {
			t.Fatalf("expected non-empty PolicyVersion")
		}
	})

	t.Run("explicit multi-target requires cap > 1 and per-target authorization", func(t *testing.T) {
		snap, err := ResolveSnapshot(inv, digest, "/inv.yaml",
			OperatorPolicy{MaxTargets: 2},
			TeamPolicy{MaxTargets: 2, AllowMutations: true},
			RolePolicy{MaxTargets: 2},
			ApprovedScope{TaskID: "t2", ApprovedTargets: []string{"host-a", "host-b"}, MaxTargets: 2},
		)
		if err != nil {
			t.Fatalf("ResolveSnapshot: %v", err)
		}
		if len(snap.Targets) != 2 || snap.MaxTargets != 2 {
			t.Fatalf("expected 2 targets with cap 2, got %d (cap %d)", len(snap.Targets), snap.MaxTargets)
		}
	})

	t.Run("multi-target admission requires explicit approved_targets", func(t *testing.T) {
		_, err := ResolveSnapshot(inv, digest, "/inv.yaml",
			OperatorPolicy{MaxTargets: 2},
			TeamPolicy{MaxTargets: 2, AllowMutations: true},
			RolePolicy{MaxTargets: 2},
			ApprovedScope{TaskID: "t4", MaxTargets: 2},
		)
		if err == nil || !strings.Contains(err.Error(), "approved_targets") {
			t.Fatalf("expected explicit approved_targets rejection, got %v", err)
		}
	})

	t.Run("role narrowing keeps the task approval valid for the remaining targets", func(t *testing.T) {
		snap, err := ResolveSnapshot(inv, digest, "/inv.yaml",
			OperatorPolicy{MaxTargets: 2},
			TeamPolicy{MaxTargets: 2, AllowMutations: true},
			RolePolicy{AllowedTargets: []string{"host-b"}},
			ApprovedScope{TaskID: "t5", ApprovedTargets: []string{"host-a", "host-b"}, MaxTargets: 2},
		)
		if err != nil {
			t.Fatalf("ResolveSnapshot: %v", err)
		}
		if len(snap.Targets) != 1 || snap.Targets["host-b"].TargetID != "host-b" {
			t.Fatalf("expected role policy to narrow the approval to host-b, got %v", snap.Targets)
		}
	})

	t.Run("role allow_mutations=false overrides team allow_mutations=true", func(t *testing.T) {
		deny := false
		snap, err := ResolveSnapshot(inv, digest, "/inv.yaml",
			OperatorPolicy{},
			TeamPolicy{AllowMutations: true},
			RolePolicy{AllowMutations: &deny},
			ApprovedScope{TaskID: "t3", ApprovedTargets: []string{"host-a"}},
		)
		if err != nil {
			t.Fatalf("ResolveSnapshot: %v", err)
		}
		if snap.TargetOperations["host-a"]["apply_config"] {
			t.Fatalf("role allow_mutations=false must block mutating op")
		}
	})
}

func TestCheckRevocationAndDrift(t *testing.T) {
	inv, digest, err := ParseInventory([]byte(validTestInventoryYAML()))
	if err != nil {
		t.Fatalf("ParseInventory: %v", err)
	}
	snap, err := ResolveSnapshot(inv, digest, "/inv.yaml",
		OperatorPolicy{},
		TeamPolicy{AllowMutations: true},
		RolePolicy{},
		ApprovedScope{TaskID: "t1", ApprovedTargets: []string{"host-a"}},
	)
	if err != nil {
		t.Fatalf("ResolveSnapshot: %v", err)
	}

	cat, err := CheckRevocationAndDrift(snap, inv, "host-a", "read_status")
	if err != nil || cat != "" {
		t.Fatalf("expected clean check, got %q %v", cat, err)
	}

	// Revoke target
	revokedInv, _, _ := ParseInventory([]byte(validTestInventoryYAML() + "revoked:\n  target_ids: [host-a]\n"))
	if cat, err := CheckRevocationAndDrift(snap, revokedInv, "host-a", "read_status"); err == nil || cat != DenialPolicyRevoked {
		t.Fatalf("expected policy_revoked, got %q %v", cat, err)
	}

	// Drift inventory version
	driftedInv, _, _ := ParseInventory([]byte(strings.Replace(validTestInventoryYAML(), "2026-12-22.1", "2026-12-22.2", 1)))
	if cat, err := CheckRevocationAndDrift(snap, driftedInv, "host-a", "read_status"); err == nil || cat != DenialPolicyDrift {
		t.Fatalf("expected policy_drift, got %q %v", cat, err)
	}

	// Drift target port without changing version
	portDriftInv, _, _ := ParseInventory([]byte(strings.Replace(validTestInventoryYAML(), "port: 2222", "port: 3333", 1)))
	if cat, err := CheckRevocationAndDrift(snap, portDriftInv, "host-a", "read_status"); err == nil || cat != DenialPolicyDrift {
		t.Fatalf("expected policy_drift on port change, got %q %v", cat, err)
	}
}

func TestApprovalStoreLifecycle(t *testing.T) {
	store := NewApprovalStore()
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	hash, err := CanonicalParamsHash(map[string]any{"revision": "r1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Grant(MutationApproval{
		ApprovalID:  "ap-1",
		TaskID:      "task-1",
		TargetID:    "host-a",
		OperationID: "apply_config",
		ParamsHash:  hash,
		ExpiresAt:   now.Add(5 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	// Cross-task replay denied
	if _, _, cat, err := store.Reserve("task-2", "host-a", "apply_config", hash, now, nil); err == nil || cat != DenialApprovalReplayed {
		t.Fatalf("expected approval_replayed on cross-task, got %q %v", cat, err)
	}
	// Wrong params hash denied
	if _, _, cat, err := store.Reserve("task-1", "host-a", "apply_config", "other", now, nil); err == nil || cat != DenialMutationUnapproved {
		t.Fatalf("expected mutation_unapproved on wrong params, got %q %v", cat, err)
	}
	// Expired denied
	if _, _, cat, err := store.Reserve("task-1", "host-a", "apply_config", hash, now.Add(10*time.Minute), nil); err == nil || cat != DenialApprovalExpired {
		t.Fatalf("expected approval_expired, got %q %v", cat, err)
	}
	// A valid approval is reserved atomically
	ap, token, cat, err := store.Reserve("task-1", "host-a", "apply_config", hash, now, nil)
	if err != nil || cat != "" || ap.ApprovalID != "ap-1" || token == "" {
		t.Fatalf("expected valid reservation, got %+v %q %q %v", ap, token, cat, err)
	}
	// The reservation cannot be spent twice.
	if _, _, cat, err := store.Reserve("task-1", "host-a", "apply_config", hash, now, nil); err == nil || cat != DenialApprovalReplayed {
		t.Fatalf("expected approval_replayed for a concurrent reservation, got %q %v", cat, err)
	}
	// A stale release must not free the live reservation.
	store.Release(ap.ApprovalID, "stale-token")
	if _, _, cat, err := store.Reserve("task-1", "host-a", "apply_config", hash, now, nil); err == nil || cat != DenialApprovalReplayed {
		t.Fatalf("expected stale release to leave the reservation intact, got %q %v", cat, err)
	}
	// The reservation owner can hand the approval back when the launch failed.
	store.Release(ap.ApprovalID, token)
	if _, _, cat, err := store.Reserve("task-1", "host-a", "apply_config", hash, now, nil); err != nil || cat != "" {
		t.Fatalf("expected released approval to be reusable, got %q %v", cat, err)
	}
}

func TestResolveCredentialPath(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "id_ed25519")
	if err := os.WriteFile(keyPath, []byte("synthetic"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ResolveCredentialPath("cred-a", map[string]string{"cred-a": keyPath})
	if err != nil || got != keyPath {
		t.Fatalf("expected %q, got %q (%v)", keyPath, got, err)
	}
	if _, err := ResolveCredentialPath("missing", map[string]string{"cred-a": keyPath}); err == nil {
		t.Fatal("expected error for missing credential ref")
	}
	if _, err := ResolveCredentialPath("cred-dir", map[string]string{"cred-dir": dir}); err == nil {
		t.Fatal("expected error for directory credential path")
	}
}
