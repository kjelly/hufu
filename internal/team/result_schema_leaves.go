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
		baseline := countAllPropertyNameErrors(validation)
		if len(baseline) > 0 {
			keys := make(map[string]struct{}, len(baseline))
			for key := range baseline {
				keys[key.property] = struct{}{}
			}
			holdersByKey := indexKeyHolders(value, keys)
			seenKey := make(map[propertyNameKey]bool, len(baseline))
			resolvePropertyNameLocations(schema, validation, value, baseline, holdersByKey, seenKey)
		}
	}
	return err
}

const maxPropertyNameProbeHolders = 32

type propertyNameKey struct {
	property  string
	schemaURL string
}

func countAllPropertyNameErrors(node *jsonschema.ValidationError) map[propertyNameKey]int {
	var counts map[propertyNameKey]int
	var walk func(*jsonschema.ValidationError)
	walk = func(n *jsonschema.ValidationError) {
		if n == nil {
			return
		}
		if names, ok := n.ErrorKind.(*kind.PropertyNames); ok {
			if counts == nil {
				counts = make(map[propertyNameKey]int)
			}
			counts[propertyNameKey{property: names.Property, schemaURL: n.SchemaURL}]++
		}
		for _, cause := range n.Causes {
			walk(cause)
		}
	}
	walk(node)
	return counts
}

func countPropertyNameError(node *jsonschema.ValidationError, target propertyNameKey) int {
	if node == nil {
		return 0
	}
	count := 0
	if names, ok := node.ErrorKind.(*kind.PropertyNames); ok && names.Property == target.property && node.SchemaURL == target.schemaURL {
		count++
	}
	for _, cause := range node.Causes {
		count += countPropertyNameError(cause, target)
	}
	return count
}

// resolvePropertyNameLocations replaces each unique (property, schemaURL)
// propertyNames error with the objects in value that caused it, bounding
// concrete expansions while keeping a fail-closed overflow marker when more
// than maxPropertyNameProbeHolders objects hold the key.
func resolvePropertyNameLocations(schema *jsonschema.Schema, node *jsonschema.ValidationError, value any, baseline map[propertyNameKey]int, holdersByKey map[string][][]string, seenKey map[propertyNameKey]bool) {
	if len(node.Causes) == 0 {
		return
	}
	causes := make([]*jsonschema.ValidationError, 0, len(node.Causes))
	for _, cause := range node.Causes {
		names, ok := cause.ErrorKind.(*kind.PropertyNames)
		if !ok {
			hadCauses := len(cause.Causes) > 0
			resolvePropertyNameLocations(schema, cause, value, baseline, holdersByKey, seenKey)
			if hadCauses && len(cause.Causes) == 0 {
				continue
			}
			causes = append(causes, cause)
			continue
		}
		key := propertyNameKey{property: names.Property, schemaURL: cause.SchemaURL}
		if seenKey[key] {
			continue
		}
		seenKey[key] = true
		holders := holdersByKey[names.Property]
		if len(holders) == 0 {
			causes = append(causes, cause)
			continue
		}
		if len(holders) > 1 && len(holders) <= maxPropertyNameProbeHolders && schema != nil {
			holders = filterPropertyNameHolders(schema, value, key, baseline[key], holders)
		}
		limit := min(len(holders), maxPropertyNameProbeHolders)
		for _, holder := range holders[:limit] {
			resolved := *cause
			resolved.InstanceLocation = holder
			causes = append(causes, &resolved)
		}
		if len(holders) > limit {
			causes = append(causes, &jsonschema.ValidationError{
				SchemaURL:        cause.SchemaURL,
				InstanceLocation: commonPathPrefix(holders[limit:]),
				ErrorKind:        &kind.Schema{Location: cause.SchemaURL},
			})
		}
	}
	node.Causes = causes
}

func filterPropertyNameHolders(schema *jsonschema.Schema, value any, target propertyNameKey, expectedBaseline int, holders [][]string) [][]string {
	if expectedBaseline <= 0 {
		return holders
	}
	violators := make([][]string, 0, len(holders))
	for _, holder := range holders {
		probed, ok := omitKeyAtPath(value, holder, target.property)
		if !ok {
			return holders
		}
		after := 0
		if err := schema.Validate(probed); err != nil {
			if validation, ok := err.(*jsonschema.ValidationError); ok {
				after = countPropertyNameError(validation, target)
			} else {
				return holders
			}
		}
		if after < expectedBaseline {
			violators = append(violators, holder)
		}
	}
	// Fail closed if filtered violators cannot account for the observed count.
	if len(violators) < expectedBaseline {
		return holders
	}
	return violators
}

func omitKeyAtPath(value any, path []string, key string) (any, bool) {
	if len(path) == 0 {
		m, ok := value.(map[string]any)
		if !ok {
			return nil, false
		}
		if _, exists := m[key]; !exists {
			return nil, false
		}
		cloned := maps.Clone(m)
		delete(cloned, key)
		return cloned, true
	}
	switch v := value.(type) {
	case map[string]any:
		child, exists := v[path[0]]
		if !exists {
			return nil, false
		}
		updated, ok := omitKeyAtPath(child, path[1:], key)
		if !ok {
			return nil, false
		}
		cloned := maps.Clone(v)
		cloned[path[0]] = updated
		return cloned, true
	case []any:
		idx, err := strconv.Atoi(path[0])
		if err != nil || idx < 0 || idx >= len(v) {
			return nil, false
		}
		updated, ok := omitKeyAtPath(v[idx], path[1:], key)
		if !ok {
			return nil, false
		}
		cloned := slices.Clone(v)
		cloned[idx] = updated
		return cloned, true
	default:
		return nil, false
	}
}

func indexKeyHolders(value any, keys map[string]struct{}) map[string][][]string {
	holders := make(map[string][][]string, len(keys))
	var walk func(v any, path []string)
	walk = func(v any, path []string) {
		switch typed := v.(type) {
		case map[string]any:
			var prefix []string
			for key := range keys {
				if _, ok := typed[key]; ok {
					if prefix == nil && len(path) > 0 {
						prefix = slices.Clone(path)
					}
					holders[key] = append(holders[key], prefix)
				}
			}
			for _, name := range slices.Sorted(maps.Keys(typed)) {
				walk(typed[name], append(path, name))
			}
		case []any:
			for i, item := range typed {
				walk(item, append(path, strconv.Itoa(i)))
			}
		}
	}
	walk(value, nil)
	return holders
}

func commonPathPrefix(paths [][]string) []string {
	if len(paths) == 0 {
		return nil
	}
	prefix := paths[0]
	for _, path := range paths[1:] {
		limit := min(len(prefix), len(path))
		i := 0
		for i < limit && prefix[i] == path[i] {
			i++
		}
		prefix = prefix[:i]
		if len(prefix) == 0 {
			return nil
		}
	}
	return slices.Clone(prefix)
}
