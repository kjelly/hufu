package sshpolicy

import (
	"go.yaml.in/yaml/v3"
)

// teamPolicyFields is the authored surface of the team-level restricted-ssh
// section. As with the operator and role layers, an unknown field is a typo
// that must fail team loading rather than silently leave a wider scope.
var teamPolicyFields = map[string]bool{
	"enabled":              true,
	"inventory_path":       true,
	"allowed_targets":      true,
	"allowed_environments": true,
	"allowed_operations":   true,
	"max_targets":          true,
	"allow_mutations":      true,
}

// teamPolicyYAML mirrors TeamPolicy without its strict unmarshaller.
type teamPolicyYAML TeamPolicy

// UnmarshalYAML strictly decodes a team's restricted-ssh section, including
// rejecting explicitly empty narrowing lists before the policy can be merged.
func (p *TeamPolicy) UnmarshalYAML(value *yaml.Node) error {
	var plain teamPolicyYAML
	if err := decodePolicyMapping(value, teamPolicyFields, &plain, grantListFields...); err != nil {
		return err
	}
	if err := TeamPolicy(plain).validateGrants(); err != nil {
		return err
	}
	*p = TeamPolicy(plain)
	return nil
}
