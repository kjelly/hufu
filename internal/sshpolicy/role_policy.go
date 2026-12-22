package sshpolicy

import (
	"fmt"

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
	if value == nil || value.Kind != yaml.MappingNode {
		return fmt.Errorf("restricted-ssh must be a mapping, got %s", yamlNodeKind(value))
	}
	seen := make(map[string]bool, len(value.Content)/2)
	for i := 0; i+1 < len(value.Content); i += 2 {
		field := value.Content[i].Value
		if !rolePolicyFields[field] {
			return fmt.Errorf("restricted-ssh: unknown field %q", field)
		}
		if seen[field] {
			return fmt.Errorf("restricted-ssh: duplicate field %q", field)
		}
		seen[field] = true
	}
	var plain rolePolicyYAML
	if err := value.Decode(&plain); err != nil {
		return fmt.Errorf("restricted-ssh: %w", err)
	}
	*r = RolePolicy(plain)
	return nil
}

func yamlNodeKind(value *yaml.Node) string {
	if value == nil {
		return "nothing"
	}
	switch value.Kind {
	case yaml.DocumentNode:
		return "document"
	case yaml.SequenceNode:
		return "sequence"
	case yaml.MappingNode:
		return "mapping"
	case yaml.ScalarNode:
		return "scalar"
	default:
		return "value"
	}
}
