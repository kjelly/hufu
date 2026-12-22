package sshpolicy

import (
	"fmt"

	"go.yaml.in/yaml/v3"
)

// decodePolicyMapping strictly decodes one restricted-ssh policy section.
// Unknown fields, duplicate fields, and non-mapping values are authoring
// errors: silently ignoring them would drop the section's narrowing and leave
// a wider policy in force.
func decodePolicyMapping(value *yaml.Node, fields map[string]bool, out any) error {
	if value == nil || value.Kind != yaml.MappingNode {
		return fmt.Errorf("restricted-ssh must be a mapping, got %s", yamlNodeKind(value))
	}
	seen := make(map[string]bool, len(value.Content)/2)
	for i := 0; i+1 < len(value.Content); i += 2 {
		field := value.Content[i].Value
		if !fields[field] {
			return fmt.Errorf("restricted-ssh: unknown field %q", field)
		}
		if seen[field] {
			return fmt.Errorf("restricted-ssh: duplicate field %q", field)
		}
		seen[field] = true
	}
	if err := value.Decode(out); err != nil {
		return fmt.Errorf("restricted-ssh: %w", err)
	}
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
