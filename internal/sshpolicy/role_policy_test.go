package sshpolicy

import (
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

func TestRolePolicyUnmarshalYAMLIsStrict(t *testing.T) {
	type agentFrontmatter struct {
		RestrictedSSH *RolePolicy `yaml:"restricted-ssh"`
	}
	tests := []struct {
		name    string
		input   string
		parent  bool
		wantErr string
		check   func(*testing.T, *RolePolicy)
	}{
		{
			name:  "valid mapping decodes every field",
			input: "allowed_targets: [host-a]\nallowed_environments: [staging]\nallowed_operations: [read_status]\nmax_targets: 1\nallow_mutations: true\n",
			check: func(t *testing.T, policy *RolePolicy) {
				if len(policy.AllowedTargets) != 1 || policy.AllowedTargets[0] != "host-a" {
					t.Fatalf("AllowedTargets = %v", policy.AllowedTargets)
				}
				if len(policy.AllowedEnvironments) != 1 || policy.AllowedEnvironments[0] != "staging" {
					t.Fatalf("AllowedEnvironments = %v", policy.AllowedEnvironments)
				}
				if len(policy.AllowedOperations) != 1 || policy.AllowedOperations[0] != "read_status" {
					t.Fatalf("AllowedOperations = %v", policy.AllowedOperations)
				}
				if policy.MaxTargets != 1 || policy.AllowMutations == nil || !*policy.AllowMutations {
					t.Fatalf("policy = %+v", policy)
				}
			},
		},
		{
			name:    "scalar target list rejected",
			input:   "allowed_targets: host-a\n",
			wantErr: "restricted-ssh",
		},
		{
			name:    "unknown field rejected",
			input:   "allowed-targets: [host-a]\n",
			wantErr: "unknown field",
		},
		{
			name:    "unknown field rejected through agent frontmatter",
			input:   "restricted-ssh:\n  allowed-targets: [host-a]\n",
			parent:  true,
			wantErr: `restricted-ssh: unknown field "allowed-targets"`,
		},
		{
			name:    "duplicate field rejected",
			input:   "allowed_targets: [host-a]\nallowed_targets: [host-b]\n",
			wantErr: `restricted-ssh: duplicate field "allowed_targets"`,
		},
		{
			name:    "sequence rejected",
			input:   "- host-a\n",
			wantErr: "must be a mapping",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var policy RolePolicy
			var err error
			if tc.parent {
				var fm agentFrontmatter
				err = yaml.Unmarshal([]byte(tc.input), &fm)
				if fm.RestrictedSSH != nil {
					policy = *fm.RestrictedSSH
				}
			} else {
				err = yaml.Unmarshal([]byte(tc.input), &policy)
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.check != nil {
				tc.check(t, &policy)
			}
		})
	}
}
