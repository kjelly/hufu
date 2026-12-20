package config

import (
	"encoding/json"
	"fmt"
	"slices"

	"go.yaml.in/yaml/v3"
)

// ProfileValue represents a configured flag value inside `profiles.<name>`.
// It preserves whether the YAML entry was authored as a scalar or a sequence
// while keeping null or blank elements at their exact positions.
type ProfileValue struct {
	scalar string
	list   []string
	isList bool
}

// ProfileScalar constructs a scalar ProfileValue.
func ProfileScalar(value string) ProfileValue {
	return ProfileValue{scalar: value}
}

// ProfileList constructs a list ProfileValue with a cloned slice.
func ProfileList(values ...string) ProfileValue {
	return ProfileValue{
		list:   slices.Clone(values),
		isList: true,
	}
}

// IsList reports whether the profile entry was authored as a YAML sequence.
func (v ProfileValue) IsList() bool {
	return v.isList
}

// Scalar returns the scalar string value, or "" when the value is a list.
func (v ProfileValue) Scalar() string {
	if v.isList {
		return ""
	}
	return v.scalar
}

// Values returns a copy of the configured values: a single-element slice for
// scalar entries (including the empty zero value) or the ordered items for a
// list entry.
func (v ProfileValue) Values() []string {
	if !v.isList {
		return []string{v.scalar}
	}
	if len(v.list) == 0 {
		return []string{}
	}
	return slices.Clone(v.list)
}

// UnmarshalYAML decodes either a scalar string (including null as "") or a
// sequence of scalar strings while preserving null/blank element positions.
func (v *ProfileValue) UnmarshalYAML(value *yaml.Node) error {
	switch value.Kind {
	case yaml.ScalarNode:
		if value.Tag == "!!null" {
			*v = ProfileValue{}
			return nil
		}
		var s string
		if err := value.Decode(&s); err != nil {
			return err
		}
		*v = ProfileValue{scalar: s}
		return nil
	case yaml.SequenceNode:
		items := make([]string, len(value.Content))
		for i, elem := range value.Content {
			if elem.Kind != yaml.ScalarNode {
				return fmt.Errorf("yaml: line %d: profile flag list item %d must be a scalar string", elem.Line, i+1)
			}
			if elem.Tag == "!!null" {
				items[i] = ""
				continue
			}
			var s string
			if err := elem.Decode(&s); err != nil {
				return err
			}
			items[i] = s
		}
		*v = ProfileValue{list: items, isList: true}
		return nil
	default:
		return fmt.Errorf("yaml: line %d: profile flag value must be a scalar string or list of strings", value.Line)
	}
}

// MarshalYAML encodes scalar entries as strings and list entries as sequences
// (never null for an empty list).
func (v ProfileValue) MarshalYAML() (any, error) {
	if !v.isList {
		return v.scalar, nil
	}
	if len(v.list) == 0 {
		return []string{}, nil
	}
	return slices.Clone(v.list), nil
}

// MarshalJSON encodes scalar entries as JSON strings and list entries as JSON
// arrays (never null for an empty list).
func (v ProfileValue) MarshalJSON() ([]byte, error) {
	if !v.isList {
		return json.Marshal(v.scalar)
	}
	if len(v.list) == 0 {
		return []byte("[]"), nil
	}
	return json.Marshal(v.list)
}
