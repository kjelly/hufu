package sshpolicy

import (
	"go.yaml.in/yaml/v3"
)

// operatorPolicyFields is the authored surface of the operator policy in
// hufu.yaml. A field outside it is a typo, not an extension: silently ignoring
// it would drop the operator's narrowing and let every layer below widen the
// effective policy instead.
var operatorPolicyFields = map[string]bool{
	"enabled":              true,
	"inventory_path":       true,
	"credentials":          true,
	"allowed_targets":      true,
	"allowed_environments": true,
	"allowed_operations":   true,
	"max_targets":          true,
	"denied_tools":         true,
}

// operatorPolicyYAML mirrors OperatorPolicy without its strict unmarshaller.
type operatorPolicyYAML OperatorPolicy

// UnmarshalYAML strictly decodes the operator's restricted-ssh section so an
// unknown or duplicate nested field invalidates the configuration layer
// instead of silently decoding as an unrestricted operator scope.
func (p *OperatorPolicy) UnmarshalYAML(value *yaml.Node) error {
	var plain operatorPolicyYAML
	if err := decodePolicyMapping(value, operatorPolicyFields, &plain, grantListFields...); err != nil {
		return err
	}
	if err := OperatorPolicy(plain).validateGrants(); err != nil {
		return err
	}
	*p = OperatorPolicy(plain)
	return nil
}
