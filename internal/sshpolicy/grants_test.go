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

// A present-but-null grant decodes to the same nil as an omitted field. Left
// unchecked it silently widens that layer, so decoding must reject it while the
// raw YAML node still distinguishes the two.
func TestPolicyYAML_RejectsNullGrants(t *testing.T) {
	forms := []struct {
		name string
		body string
	}{
		{name: "blank", body: "\n"},
		{name: "null", body: " null\n"},
		{name: "tilde", body: " ~\n"},
	}
	newPolicy := map[string]func() any{
		"operator": func() any { return &OperatorPolicy{} },
		"team":     func() any { return &TeamPolicy{} },
		"role":     func() any { return &RolePolicy{} },
	}
	for layer, policy := range newPolicy {
		for _, field := range grantListFields {
			for _, form := range forms {
				t.Run(layer+"/"+field+"/"+form.name, func(t *testing.T) {
					err := yaml.Unmarshal([]byte(field+":"+form.body), policy())
					if err == nil || !strings.Contains(err.Error(), field+" must be a list") {
						t.Fatalf("expected null %s rejection, got %v", field, err)
					}
				})
			}
		}
	}

	t.Run("omitted stays unset", func(t *testing.T) {
		var operator OperatorPolicy
		if err := yaml.Unmarshal([]byte("max_targets: 1\n"), &operator); err != nil {
			t.Fatalf("omitted operator grants must decode: %v", err)
		}
		var team TeamPolicy
		if err := yaml.Unmarshal([]byte("max_targets: 1\n"), &team); err != nil {
			t.Fatalf("omitted team grants must decode: %v", err)
		}
		var role RolePolicy
		if err := yaml.Unmarshal([]byte("max_targets: 1\n"), &role); err != nil {
			t.Fatalf("omitted role grants must decode: %v", err)
		}
		if operator.AllowedTargets != nil || team.AllowedTargets != nil || role.AllowedTargets != nil {
			t.Fatal("an omitted grant must stay nil")
		}
	})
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
