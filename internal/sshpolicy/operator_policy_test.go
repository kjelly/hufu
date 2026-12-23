package sshpolicy

import (
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

func TestOperatorPolicyUnmarshalYAMLIsStrict(t *testing.T) {
	type configLayer struct {
		RestrictedSSH *OperatorPolicy `yaml:"restricted-ssh"`
	}
	tests := []struct {
		name    string
		input   string
		wantErr string
		check   func(*testing.T, *OperatorPolicy)
	}{
		{
			name: "valid mapping decodes every field",
			input: "restricted-ssh:\n" +
				"  enabled: true\n" +
				"  inventory_path: /etc/hufu/inventory.yaml\n" +
				"  credentials:\n" +
				"    cred-a: token-a\n" +
				"  allowed_targets: [host-b]\n" +
				"  allowed_environments: [prod]\n" +
				"  allowed_operations: [read_status]\n" +
				"  max_targets: 2\n" +
				"  denied_tools: [git]\n",
			check: func(t *testing.T, policy *OperatorPolicy) {
				if !policy.Enabled || policy.InventoryPath != "/etc/hufu/inventory.yaml" {
					t.Fatalf("policy = %+v", policy)
				}
				if policy.Credentials["cred-a"] != "token-a" {
					t.Fatalf("Credentials = %v", policy.Credentials)
				}
				if len(policy.AllowedTargets) != 1 || policy.AllowedTargets[0] != "host-b" {
					t.Fatalf("AllowedTargets = %v", policy.AllowedTargets)
				}
				if len(policy.AllowedEnvironments) != 1 || policy.AllowedEnvironments[0] != "prod" {
					t.Fatalf("AllowedEnvironments = %v", policy.AllowedEnvironments)
				}
				if len(policy.AllowedOperations) != 1 || policy.AllowedOperations[0] != "read_status" {
					t.Fatalf("AllowedOperations = %v", policy.AllowedOperations)
				}
				if policy.MaxTargets != 2 || len(policy.DeniedTools) != 1 || policy.DeniedTools[0] != "git" {
					t.Fatalf("policy = %+v", policy)
				}
			},
		},
		{
			name:    "unknown nested field rejected",
			input:   "restricted-ssh:\n  enabled: true\n  allowed-targets: [host-b]\n",
			wantErr: `restricted-ssh: unknown field "allowed-targets"`,
		},
		{
			name:    "duplicate nested field rejected",
			input:   "restricted-ssh:\n  allowed_targets: [host-a]\n  allowed_targets: [host-b]\n",
			wantErr: `restricted-ssh: duplicate field "allowed_targets"`,
		},
		{
			name:    "non-mapping section rejected",
			input:   "restricted-ssh: [enabled]\n",
			wantErr: "restricted-ssh must be a mapping",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var layer configLayer
			err := yaml.Unmarshal([]byte(tt.input), &layer)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if layer.RestrictedSSH == nil {
				t.Fatal("expected restricted-ssh policy")
			}
			tt.check(t, layer.RestrictedSSH)
		})
	}
}

// TestOperatorPolicyYAMLNarrowsTeamScope is the valid control for the strict
// decoder: a decoded operator scope still intersects the team scope, so a
// target outside the operator's allowed_targets stays denied.
func TestOperatorPolicyYAMLNarrowsTeamScope(t *testing.T) {
	type configLayer struct {
		RestrictedSSH *OperatorPolicy `yaml:"restricted-ssh"`
	}
	var layer configLayer
	if err := yaml.Unmarshal([]byte("restricted-ssh:\n  enabled: true\n  allowed_targets: [host-b]\n"), &layer); err != nil {
		t.Fatalf("decode operator policy: %v", err)
	}
	inv, digest, err := ParseInventory([]byte(validTestInventoryYAML()))
	if err != nil {
		t.Fatalf("ParseInventory: %v", err)
	}
	_, err = ResolveSnapshot(inv, digest, "/inv.yaml", *layer.RestrictedSSH,
		TeamPolicy{AllowedTargets: []string{"host-a"}}, RolePolicy{},
		ApprovedScope{TaskID: "t1", ApprovedTargets: []string{"host-a"}})
	if err == nil || !strings.Contains(err.Error(), `approved target "host-a" is not permitted`) {
		t.Fatalf("expected host-a to be denied, got %v", err)
	}
}
