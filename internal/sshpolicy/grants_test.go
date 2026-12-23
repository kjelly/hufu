package sshpolicy

import (
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// TestResolveSnapshot_RejectsExplicitEmptyGrants keeps an authored empty list
// from widening the effective policy: an omitted field leaves that layer
// unset, while an explicit empty list is a mistake that must fail loudly.
func TestResolveSnapshot_RejectsExplicitEmptyGrants(t *testing.T) {
	inv, digest, err := ParseInventory([]byte(validTestInventoryYAML()))
	if err != nil {
		t.Fatalf("ParseInventory: %v", err)
	}
	scope := ApprovedScope{TaskID: "task", ApprovedTargets: []string{"host-a"}, MaxTargets: 1}
	cases := []struct {
		name string
		op   OperatorPolicy
		team TeamPolicy
		role RolePolicy
		sc   ApprovedScope
	}{
		{name: "operator allowed_targets", op: OperatorPolicy{AllowedTargets: []string{}}, sc: scope},
		{name: "operator allowed_environments", op: OperatorPolicy{AllowedEnvironments: []string{}}, sc: scope},
		{name: "operator allowed_operations", op: OperatorPolicy{AllowedOperations: []string{}}, sc: scope},
		{name: "team allowed_targets", team: TeamPolicy{AllowedTargets: []string{}}, sc: scope},
		{name: "team allowed_environments", team: TeamPolicy{AllowedEnvironments: []string{}}, sc: scope},
		{name: "team allowed_operations", team: TeamPolicy{AllowedOperations: []string{}}, sc: scope},
		{name: "role allowed_targets", role: RolePolicy{AllowedTargets: []string{}}, sc: scope},
		{name: "role allowed_environments", role: RolePolicy{AllowedEnvironments: []string{}}, sc: scope},
		{name: "role allowed_operations", role: RolePolicy{AllowedOperations: []string{}}, sc: scope},
		{
			name: "scope approved_targets",
			sc:   ApprovedScope{TaskID: "task", ApprovedTargets: []string{}},
		},
		{
			name: "scope allowed_operations",
			sc:   ApprovedScope{TaskID: "task", ApprovedTargets: []string{"host-a"}, AllowedOperations: []string{}},
		},
		{
			name: "blank-only list is empty",
			role: RolePolicy{AllowedTargets: []string{"  "}},
			sc:   scope,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ResolveSnapshot(inv, digest, "/inv.yaml", tc.op, tc.team, tc.role, tc.sc)
			if err == nil || !strings.Contains(err.Error(), "explicit empty") {
				t.Fatalf("expected explicit-empty rejection, got %v", err)
			}
		})
	}

	t.Run("omitted lists stay valid", func(t *testing.T) {
		_, err := ResolveSnapshot(inv, digest, "/inv.yaml", OperatorPolicy{}, TeamPolicy{}, RolePolicy{}, scope)
		if err != nil {
			t.Fatalf("omitted grants must not be rejected: %v", err)
		}
	})
}

func TestPolicyYAML_RejectsExplicitEmptyGrants(t *testing.T) {
	operator, team, scope := &OperatorPolicy{}, &TeamPolicy{}, &RolePolicy{}
	cases := []struct {
		name string
		body string
		into any
	}{
		{name: "operator", body: "allowed_targets: []\n", into: operator},
		{name: "team", body: "allowed_targets: []\n", into: team},
		{name: "role", body: "allowed_targets: []\n", into: scope},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := yaml.Unmarshal([]byte(tc.body), tc.into)
			if err == nil || !strings.Contains(err.Error(), "explicit empty") {
				t.Fatalf("expected explicit-empty rejection, got %v", err)
			}
		})
	}

	var role RolePolicy
	if err := yaml.Unmarshal([]byte("max_targets: 1\n"), &role); err != nil {
		t.Fatalf("omitted allowed_targets must decode: %v", err)
	}
	if role.AllowedTargets != nil {
		t.Fatalf("omitted allowed_targets decoded as %#v, want nil", role.AllowedTargets)
	}
}

func TestPolicyVersion_TracksCredentialBinding(t *testing.T) {
	inv, digest, err := ParseInventory([]byte(validTestInventoryYAML()))
	if err != nil {
		t.Fatalf("ParseInventory: %v", err)
	}
	resolve := func(credentials map[string]string) *PolicySnapshot {
		t.Helper()
		snap, err := ResolveSnapshot(inv, digest, "/inv.yaml",
			OperatorPolicy{Credentials: credentials},
			TeamPolicy{}, RolePolicy{},
			ApprovedScope{TaskID: "task", ApprovedTargets: []string{"host-a"}, MaxTargets: 1},
		)
		if err != nil {
			t.Fatalf("ResolveSnapshot: %v", err)
		}
		return snap
	}

	a := resolve(map[string]string{"cred-a": "/keys/a"})
	again := resolve(map[string]string{"cred-a": "/keys/a"})
	if a.PolicyVersion != again.PolicyVersion {
		t.Fatalf("same credential binding must keep the policy version: %s != %s", a.PolicyVersion, again.PolicyVersion)
	}
	if got := a.CredentialPaths["host-a"]; got != "/keys/a" {
		t.Fatalf("CredentialPaths[host-a] = %q, want /keys/a", got)
	}
	remapped := resolve(map[string]string{"cred-a": "/keys/b"})
	if remapped.PolicyVersion == a.PolicyVersion {
		t.Fatal("remapping a credential must change the policy version")
	}
	if unmapped := resolve(nil); unmapped.PolicyVersion == a.PolicyVersion {
		t.Fatal("removing a credential mapping must change the policy version")
	}

	if err := VerifyCredentialBinding(a, "host-a", "/keys/a"); err != nil {
		t.Fatalf("unchanged binding must verify: %v", err)
	}
	if err := VerifyCredentialBinding(a, "host-a", "/keys/b"); err == nil {
		t.Fatal("remapped credential path must be rejected")
	}
	if err := VerifyCredentialBinding(a, "host-b", "/keys/a"); err == nil {
		t.Fatal("a target outside the snapshot must be rejected")
	}
}
