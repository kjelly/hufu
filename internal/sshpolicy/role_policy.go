package sshpolicy

import (
	"go.yaml.in/yaml/v3"
)

// rolePolicyFields is the authored surface of a role policy. A field outside
// it is a typo, not an extension: silently ignoring it would drop the role's
// narrowing and leave the wider team scope in force.
var rolePolicyFields = map[string]bool{
	"allowed_targets":      true,
	"allowed_environments": true,
	"allowed_operations":   true,
	"max_targets":          true,
	"allow_mutations":      true,
}

// rolePolicyYAML mirrors RolePolicy without its strict unmarshaller.
type rolePolicyYAML RolePolicy

// UnmarshalYAML strictly decodes an agent's restricted-ssh section. Unknown
// fields, duplicate fields, and non-mapping values are authoring errors, so a
// malformed declaration fails team loading instead of degrading to a policy
// without the role's narrowing.
func (r *RolePolicy) UnmarshalYAML(value *yaml.Node) error {
	var plain rolePolicyYAML
	if err := decodePolicyMapping(value, rolePolicyFields, &plain, grantListFields...); err != nil {
		return err
	}
	if err := RolePolicy(plain).validateGrants(); err != nil {
		return err
	}
	*r = RolePolicy(plain)
	return nil
}
