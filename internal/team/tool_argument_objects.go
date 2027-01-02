package team

import (
	"encoding/json"

	"charm.land/fantasy"
)

// canonicalToolArgumentObjects losslessly unwraps a serialized JSON object
// only where the tool schema explicitly requires an object. Free text, union
// types, duplicate keys and trailing JSON remain unchanged for validation.
// No authorization or result-contract validation is bypassed.
func canonicalToolArgumentObjects(input string, info fantasy.ToolInfo) string {
	value, err := decodeUniqueJSON([]byte(input))
	if err != nil {
		return input
	}
	root := map[string]any{"type": "object", "properties": info.Parameters}
	next, changed := canonicalSchemaObjects(value, root)
	if !changed {
		return input
	}
	encoded, err := json.Marshal(next)
	if err != nil {
		return input
	}
	return string(encoded)
}

func canonicalSchemaObjects(value any, schema map[string]any) (any, bool) {
	changed := false
	if text, ok := value.(string); ok && schema["type"] == "object" {
		decoded, err := decodeUniqueJSON([]byte(text))
		if err != nil {
			return value, false
		}
		object, ok := decoded.(map[string]any)
		if !ok {
			return value, false
		}
		value, changed = object, true
	}
	switch node := value.(type) {
	case map[string]any:
		properties, _ := schema["properties"].(map[string]any)
		for name, child := range node {
			childSchema, _ := properties[name].(map[string]any)
			if next, ok := canonicalSchemaObjects(child, childSchema); ok {
				node[name], changed = next, true
			}
		}
	case []any:
		for index, child := range node {
			selected := arrayElementSchema(schema, index)
			if next, ok := canonicalSchemaObjects(child, selected); ok {
				node[index], changed = next, true
			}
		}
	}
	return value, changed
}

// The items schema starts after prefixItems. A boolean placeholder in a
// projected prefix provides no field declarations for that position.
func arrayElementSchema(schema map[string]any, index int) map[string]any {
	prefix, _ := schema["prefixItems"].([]any)
	selected := schema["items"]
	if index < len(prefix) {
		selected = prefix[index]
	}
	node, _ := selected.(map[string]any)
	return node
}
