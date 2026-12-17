package team

import (
	"maps"
	"slices"
	"strconv"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
)

// resultSchemaLeaf is an actionable leaf of a JSON Schema validation error.
// Pointer is the payload location the model must change. A propertyNames
// violation is evaluated against the key string, so its causes carry an empty
// instance location; Pointer then names the rejected property and
// PropertyName holds its unescaped key.
type resultSchemaLeaf struct {
	Error          *jsonschema.ValidationError
	Pointer        string
	PropertyName   string
	IsPropertyName bool
}

func instanceLocationPointer(tokens []string) string {
	pointer := ""
	for _, token := range tokens {
		pointer += "/" + escapeJSONPointerToken(token)
	}
	return pointer
}

// walkResultSchemaLeaves visits every leaf cause below root and stops early
// when visit returns false. It reports whether every leaf was visited.
func walkResultSchemaLeaves(root *jsonschema.ValidationError, visit func(resultSchemaLeaf) bool) bool {
	var walk func(node *jsonschema.ValidationError, keyPointer, key string, inKey bool) bool
	walk = func(node *jsonschema.ValidationError, keyPointer, key string, inKey bool) bool {
		pointer := instanceLocationPointer(node.InstanceLocation)
		if inKey {
			pointer = keyPointer + pointer
		} else if names, ok := node.ErrorKind.(*kind.PropertyNames); ok {
			keyPointer, key, inKey = pointer+"/"+escapeJSONPointerToken(names.Property), names.Property, true
			pointer = keyPointer
		}
		if len(node.Causes) == 0 {
			return visit(resultSchemaLeaf{Error: node, Pointer: pointer, PropertyName: key, IsPropertyName: inKey})
		}
		for _, cause := range node.Causes {
			if !walk(cause, keyPointer, key, inKey) {
				return false
			}
		}
		return true
	}
	return walk(root, "", "", false)
}

// validateResultSchema validates value and repairs the location of
// propertyNames failures. jsonschema v6.0.3 stores the validator's shared
// location slice in those errors, so a sibling evaluated later overwrites it
// and the error can point at an unrelated object, including a runtime-owned
// one. Every error from the canonical validator goes through here.
func validateResultSchema(schema *jsonschema.Schema, value any) error {
	err := schema.Validate(value)
	if validation, ok := err.(*jsonschema.ValidationError); ok {
		resolvePropertyNameLocations(validation, value)
	}
	return err
}

// resolvePropertyNameLocations replaces each propertyNames error with one per
// object in value that holds the rejected key, so a key shared with a
// runtime-owned object stays attributed to that object and is never reported
// as repairable.
func resolvePropertyNameLocations(node *jsonschema.ValidationError, value any) {
	if len(node.Causes) == 0 {
		return
	}
	causes := make([]*jsonschema.ValidationError, 0, len(node.Causes))
	for _, cause := range node.Causes {
		names, ok := cause.ErrorKind.(*kind.PropertyNames)
		if !ok {
			resolvePropertyNameLocations(cause, value)
			causes = append(causes, cause)
			continue
		}
		var holders [][]string
		collectKeyHolders(value, names.Property, nil, &holders)
		if len(holders) == 0 {
			causes = append(causes, cause)
			continue
		}
		for _, holder := range holders {
			// The same key rejected in several objects reports once per object.
			if slices.ContainsFunc(causes, func(c *jsonschema.ValidationError) bool {
				other, ok := c.ErrorKind.(*kind.PropertyNames)
				return ok && other.Property == names.Property && slices.Equal(c.InstanceLocation, holder)
			}) {
				continue
			}
			resolved := *cause
			resolved.InstanceLocation = holder
			causes = append(causes, &resolved)
		}
	}
	node.Causes = causes
}

func collectKeyHolders(value any, key string, path []string, holders *[][]string) {
	switch v := value.(type) {
	case map[string]any:
		if _, ok := v[key]; ok {
			*holders = append(*holders, slices.Clone(path))
		}
		for _, name := range slices.Sorted(maps.Keys(v)) {
			collectKeyHolders(v[name], key, append(slices.Clone(path), name), holders)
		}
	case []any:
		for i, item := range v {
			collectKeyHolders(item, key, append(slices.Clone(path), strconv.Itoa(i)), holders)
		}
	}
}
