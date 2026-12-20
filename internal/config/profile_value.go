package config

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// ProfileValue holds either a single scalar flag string or a YAML sequence of
// flag values for repeatable profile flags such as input-file and var-file.
type ProfileValue struct {
	values []string
	isList bool
}

// NewProfileValue creates a scalar ProfileValue.
func NewProfileValue(value string) ProfileValue {
	return ProfileValue{values: []string{value}}
}

// NewProfileListValue creates a list ProfileValue preserving element order.
func NewProfileListValue(values ...string) ProfileValue {
	return ProfileValue{values: slices.Clone(values), isList: true}
}

// IsList reports whether the value was authored as a YAML sequence.
func (p ProfileValue) IsList() bool {
	return p.isList
}

// Values returns a copy of the configured values in order. A null scalar such
// as `dry-run:` is never handed to UnmarshalYAML and leaves the zero value, so
// it reports one empty value: the string a null decodes to.
func (p ProfileValue) Values() []string {
	if len(p.values) == 0 && !p.isList {
		return []string{""}
	}
	return slices.Clone(p.values)
}

// String returns the scalar value, or comma-joined elements for a list.
func (p ProfileValue) String() string {
	if len(p.values) == 0 {
		return ""
	}
	if !p.isList {
		return p.values[0]
	}
	return strings.Join(p.values, ",")
}

// UnmarshalYAML decodes either a YAML scalar or a YAML sequence of strings.
func (p *ProfileValue) UnmarshalYAML(value *yaml.Node) error {
	if value != nil && value.Kind == yaml.AliasNode && value.Alias != nil {
		value = value.Alias
	}
	if value == nil {
		*p = ProfileValue{}
		return nil
	}
	switch value.Kind {
	case yaml.ScalarNode:
		var s string
		if err := value.Decode(&s); err != nil {
			return err
		}
		*p = ProfileValue{values: []string{s}}
		return nil
	case yaml.SequenceNode:
		items := make([]string, 0, len(value.Content))
		for _, elem := range value.Content {
			if elem != nil && elem.Kind == yaml.AliasNode && elem.Alias != nil {
				elem = elem.Alias
			}
			if elem == nil {
				items = append(items, "")
				continue
			}
			if elem.Kind != yaml.ScalarNode {
				return fmt.Errorf("line %d: profile flag list item must be a string", elem.Line)
			}
			if elem.Tag == "!!null" {
				items = append(items, "")
				continue
			}
			var s string
			if err := elem.Decode(&s); err != nil {
				return err
			}
			items = append(items, s)
		}
		*p = ProfileValue{values: items, isList: true}
		return nil
	default:
		return fmt.Errorf("line %d: profile flag value must be a string or list of strings", value.Line)
	}
}

// MarshalYAML encodes scalar values as plain strings and list values as YAML sequences.
func (p ProfileValue) MarshalYAML() (any, error) {
	if p.isList {
		if p.values == nil {
			return []string{}, nil
		}
		return slices.Clone(p.values), nil
	}
	return p.String(), nil
}

// MarshalJSON encodes scalar values as JSON strings and list values as JSON arrays.
func (p ProfileValue) MarshalJSON() ([]byte, error) {
	if p.isList {
		if p.values == nil {
			return json.Marshal([]string{})
		}
		return json.Marshal(p.values)
	}
	return json.Marshal(p.String())
}
