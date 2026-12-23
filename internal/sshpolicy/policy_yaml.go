package sshpolicy

import (
	"fmt"

	"go.yaml.in/yaml/v3"
)

// decodePolicyMapping strictly decodes one restricted-ssh policy section.
// Unknown fields, duplicate fields, and non-mapping values are authoring
// errors: silently ignoring them would drop the section's narrowing and leave
// a wider policy in force. Fields named in grantLists are narrowing lists whose
// authored presence must survive decoding: YAML collapses a present-but-null
// value into the same nil as an omitted field, which would silently widen the
// policy, so reject it on the raw node.
func decodePolicyMapping(value *yaml.Node, fields map[string]bool, out any, grantLists ...string) error {
	if value == nil || value.Kind != yaml.MappingNode {
		return fmt.Errorf("restricted-ssh must be a mapping, got %s", yamlNodeKind(value))
	}
	grants := make(map[string]bool, len(grantLists))
	for _, name := range grantLists {
		grants[name] = true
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
		if grants[field] && isYAMLNull(value.Content[i+1]) {
			return fmt.Errorf("restricted-ssh: %s must be a list; omit the field to leave it unset", field)
		}
	}
	if err := value.Decode(out); err != nil {
		return fmt.Errorf("restricted-ssh: %w", err)
	}
	return nil
}

func isYAMLNull(value *yaml.Node) bool {
	return value == nil || (value.Kind == yaml.ScalarNode && value.Tag == "!!null")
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
