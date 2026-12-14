package team

import (
	"encoding/json/v2"
	"net/url"
	"strings"
)

// projectProviderResultSchema retains the portable shape of a result contract.
// Unsupported constraints are omitted only from the provider-facing guidance;
// the original compiled schema remains the runtime validation boundary. Local
// definitions are inlined so a conditional or length constraint does not erase
// the required fields of the entire payload. Unresolvable, cyclic or oversized
// shapes retain the existing open-schema fallback.
func projectProviderResultSchema(root map[string]any) map[string]any {
	return projectResultSchema(root, false)
}

// Prompt guidance is not a provider tool descriptor. Retain scalar and
// collection bounds here even when a provider's portable schema omits them.
func projectResultGuidanceSchema(root map[string]any) map[string]any {
	return projectResultSchema(root, true)
}

func projectResultSchema(root map[string]any, guidance bool) map[string]any {
	nodes := 0
	var project func(map[string]any, int, map[string]bool, bool) map[string]any
	project = func(schema map[string]any, depth int, visiting map[string]bool, mappingValue bool) map[string]any {
		nodes++
		if depth > maxDynamicSchemaDepth || nodes > maxDynamicSchemaNodes || schema["$id"] != nil {
			return nil
		}
		if ref, exists := schema["$ref"]; exists {
			path, ok := ref.(string)
			if !ok || !strings.HasPrefix(path, "#/$defs/") {
				return nil
			}
			// Schema siblings can add constraints to the reference. Do not
			// merge their properties or types and accidentally narrow the shape.
			for key := range schema {
				if key != "$ref" && key != "description" && key != "title" {
					return nil
				}
			}
			name, err := url.PathUnescape(strings.TrimPrefix(path, "#/$defs/"))
			if err != nil || strings.Contains(name, "/") {
				return nil
			}
			name = strings.ReplaceAll(strings.ReplaceAll(name, "~1", "/"), "~0", "~")
			defs, _ := root["$defs"].(map[string]any)
			definition, ok := defs[name].(map[string]any)
			if !ok || visiting[name] {
				return nil
			}
			visiting[name] = true
			result := project(definition, depth+1, visiting, mappingValue)
			delete(visiting, name)
			if result != nil {
				for _, key := range []string{"description", "title"} {
					if value, exists := schema[key]; exists {
						result[key] = value
					}
				}
			}
			return result
		}
		result := make(map[string]any)
		for key, value := range schema {
			if !projectedResultSchemaKeyword(schema, key, guidance, mappingValue) {
				continue
			}
			switch key {
			case "properties":
				properties, ok := value.(map[string]any)
				if !ok {
					return nil
				}
				projected := make(map[string]any, len(properties))
				for name, value := range properties {
					child, ok := value.(map[string]any)
					if !ok {
						return nil
					}
					shape := project(child, depth+1, visiting, mappingValue)
					if shape == nil {
						return nil
					}
					projected[name] = shape
				}
				result[key] = projected
			case "items":
				child, ok := value.(map[string]any)
				if !ok {
					return nil
				}
				shape := project(child, depth+1, visiting, mappingValue)
				if shape == nil {
					return nil
				}
				result[key] = shape
			case "additionalProperties":
				if shape := projectAdditionalResultProperties(schema, guidance, func(child map[string]any) map[string]any {
					return project(child, depth+1, visiting, true)
				}); shape != nil {
					result[key] = shape
				}
			case "type":
				if name, ok := value.(string); ok && dynamicSchemaTypes[name] {
					result[key] = name
				}
			default:
				result[key] = value
			}
		}
		if guidance {
			appendVisibleLogicalGuidance(schema, result, depth, &nodes)
			appendVisiblePropertyDependencies(schema, result)
		} else {
			appendPortableExclusiveGuidance(schema, result)
		}
		return result
	}
	projected := project(root, 1, make(map[string]bool), false)
	if guidance {
		encoded, err := json.Marshal(projected)
		if err != nil || len(encoded) > maxDynamicDescriptorBytes {
			return nil
		}
	}
	if !guidance && !dynamicSchemaEligible(projected) {
		return nil
	}
	return projected
}

func projectAdditionalResultProperties(schema map[string]any, guidance bool, project func(map[string]any) map[string]any) any {
	// Leave the projected object open when it omits patternProperties.
	if schema["patternProperties"] != nil {
		return nil
	}
	switch value := schema["additionalProperties"].(type) {
	case bool:
		return value
	case map[string]any:
		if guidance {
			if shape := project(value); shape != nil {
				return shape
			}
		}
	}
	return nil
}

func visibleExclusiveRequiredChoices(schema, properties map[string]any) [][]string {
	if schema == nil || len(properties) == 0 {
		return nil
	}
	rawChoices, ok := schema["oneOf"].([]any)
	if !ok || len(rawChoices) <= 1 {
		return nil
	}
	choices := make([][]string, 0, len(rawChoices))
	for _, rawChoice := range rawChoices {
		branch, ok := rawChoice.(map[string]any)
		if !ok || len(branch) != 1 {
			return nil
		}
		rawRequired, ok := branch["required"].([]any)
		if !ok || len(rawRequired) == 0 {
			return nil
		}
		fields := make([]string, 0, len(rawRequired))
		for _, rawField := range rawRequired {
			name, ok := rawField.(string)
			if !ok || name == "" || properties[name] == nil {
				return nil
			}
			fields = append(fields, name)
		}
		choices = append(choices, fields)
	}
	return choices
}

func appendPortableExclusiveGuidance(schema, result map[string]any) {
	if result["type"] != "object" {
		return
	}
	properties, _ := result["properties"].(map[string]any)
	if choices := visibleExclusiveRequiredChoices(schema, properties); len(choices) > 0 {
		appendPortableDescription(result, exclusiveRequiredGuidance(choices))
	}
}

func exclusiveRequiredOneOf(choices [][]string) []any {
	out := make([]any, len(choices))
	for i, group := range choices {
		req := make([]any, len(group))
		for j, name := range group {
			req[j] = name
		}
		out[i] = map[string]any{"required": req}
	}
	return out
}

func exclusiveRequiredGuidance(choices [][]string) string {
	options := make([]string, len(choices))
	for i, group := range choices {
		if len(group) == 1 {
			options[i] = group[0]
		} else {
			options[i] = "(" + strings.Join(group, ", ") + ")"
		}
	}
	var joined string
	switch len(options) {
	case 0:
		return ""
	case 1:
		joined = options[0]
	case 2:
		joined = options[0] + " or " + options[1]
	default:
		joined = strings.Join(options[:len(options)-1], ", ") + ", or " + options[len(options)-1]
	}
	return "Mutually exclusive: provide exactly one of " + joined + "; do not provide more than one."
}

func appendPortableDescription(target map[string]any, note string) {
	if target == nil || note == "" {
		return
	}
	existing, _ := target["description"].(string)
	existing = strings.TrimSpace(existing)
	if existing == "" {
		target["description"] = note
		return
	}
	if !strings.Contains(existing, note) {
		target["description"] = existing + " " + note
	}
}

func copyVisibleExclusiveChoices(target, source map[string]any) {
	var copyAt func(tNode, sNode map[string]any, depth int)
	copyAt = func(tNode, sNode map[string]any, depth int) {
		if tNode == nil || sNode == nil || depth > maxDynamicSchemaDepth {
			return
		}
		if properties, ok := tNode["properties"].(map[string]any); ok {
			if choices := visibleExclusiveRequiredChoices(sNode, properties); len(choices) > 0 {
				tNode["oneOf"] = exclusiveRequiredOneOf(choices)
			}
			sourceProps, _ := sNode["properties"].(map[string]any)
			for name, rawChild := range properties {
				tChild, _ := rawChild.(map[string]any)
				sChild, _ := sourceProps[name].(map[string]any)
				copyAt(tChild, sChild, depth+1)
			}
		}
		if tItems, ok := tNode["items"].(map[string]any); ok {
			if sItems, ok := sNode["items"].(map[string]any); ok {
				copyAt(tItems, sItems, depth+1)
			}
		}
		if tAddl, ok := tNode["additionalProperties"].(map[string]any); ok {
			if sAddl, ok := sNode["additionalProperties"].(map[string]any); ok {
				copyAt(tAddl, sAddl, depth+1)
			}
		}
	}
	copyAt(target, source, 1)
}

func appendVisibleLogicalGuidance(schema, result map[string]any, depth int, nodes *int) {
	// Preserve logical rules as a unit: retaining an if without its then (or
	// an incomplete anyOf) gives misleading instructions. Rules mentioning
	// hidden runtime fields remain canonical validation only.
	logical := make(map[string]any)
	for _, key := range []string{"allOf", "anyOf", "oneOf", "if", "then", "else", "not"} {
		if value, exists := schema[key]; exists {
			logical[key] = value
		}
	}
	if resultGuidanceConstraintVisible(logical, result, depth, nodes) {
		for key, value := range logical {
			result[key] = value
		}
	}
}

// A dependency on an omitted field is only enforced by canonical validation.
func appendVisiblePropertyDependencies(schema, result map[string]any) {
	dependencies, _ := schema["dependentRequired"].(map[string]any)
	if len(dependencies) == 0 {
		return
	}
	properties, _ := result["properties"].(map[string]any)
	visible := make(map[string]any)
	for trigger, required := range dependencies {
		if properties[trigger] != nil && resultGuidanceRequiredVisible(required, properties) {
			visible[trigger] = required
		}
	}
	if len(visible) > 0 {
		result["dependentRequired"] = visible
	}
}

// Check complete scalar logical branches against the projected visible shape.
// Never partially project a branch: unsupported keywords, unresolved references
// and composite/hidden properties make the whole group unsuitable for prompt
// guidance. Composite collections can be replaced by keyed model decisions or
// contain runtime-owned values. Provider descriptors stay portable separately.
func resultGuidanceConstraintVisible(value any, shape map[string]any, depth int, nodes *int) bool {
	*nodes++
	if depth > maxDynamicSchemaDepth || *nodes > maxDynamicSchemaNodes {
		return false
	}
	if _, ok := value.(bool); ok {
		return true
	}
	schema, ok := value.(map[string]any)
	if !ok {
		return false
	}
	properties, _ := shape["properties"].(map[string]any)
	for key, value := range schema {
		switch key {
		case "allOf", "anyOf", "oneOf":
			branches, ok := value.([]any)
			if !ok {
				return false
			}
			for _, branch := range branches {
				if !resultGuidanceConstraintVisible(branch, shape, depth+1, nodes) {
					return false
				}
			}
		case "if", "then", "else", "not":
			if !resultGuidanceConstraintVisible(value, shape, depth+1, nodes) {
				return false
			}
		case "properties":
			children, ok := value.(map[string]any)
			if !ok {
				return false
			}
			for name, child := range children {
				visible, ok := properties[name].(map[string]any)
				typeName, _ := visible["type"].(string)
				if !ok || typeName == "" || typeName == "object" {
					return false
				}
				if typeName == "array" {
					// Primitive arrays retain their membership in the model
					// projection. Object rows may instead be runtime-owned or
					// replaced by keyed decisions; their bounds are not portable.
					items, _ := visible["items"].(map[string]any)
					itemType, _ := items["type"].(string)
					if itemType != "string" && itemType != "number" && itemType != "integer" && itemType != "boolean" && itemType != "null" {
						return false
					}
				}
				if !resultGuidanceConstraintVisible(child, visible, depth+1, nodes) {
					return false
				}
			}
		case "required":
			if !resultGuidanceRequiredVisible(value, properties) {
				return false
			}
		case "items", "additionalProperties":
			return false
		case "const":
			switch value.(type) {
			case map[string]any, []any:
				return false
			}
		case "enum":
			values, ok := value.([]any)
			if !ok {
				return false
			}
			for _, value := range values {
				switch value.(type) {
				case map[string]any, []any:
					return false
				}
			}
		default:
			if !resultSchemaKeyword(key, true) {
				return false
			}
		}
	}
	return true
}

func resultGuidanceRequiredVisible(required any, properties map[string]any) bool {
	names, ok := required.([]any)
	if !ok {
		return false
	}
	for _, name := range names {
		name, ok := name.(string)
		if !ok || properties[name] == nil {
			return false
		}
	}
	return true
}

func projectedResultSchemaKeyword(schema map[string]any, keyword string, guidance, mappingValue bool) bool {
	// Do not restore tuple tails as homogeneous mapping-value constraints:
	// guidance omits prefixItems. Leave declared fields on the existing path.
	if mappingValue && keyword == "items" && schema["prefixItems"] != nil {
		return false
	}
	return resultSchemaKeyword(keyword, guidance)
}

func resultSchemaKeyword(keyword string, guidance bool) bool {
	if dynamicSchemaKeywords[keyword] {
		return true
	}
	if !guidance {
		return false
	}
	switch keyword {
	case "minLength", "maxLength", "pattern", "minItems", "maxItems", "uniqueItems",
		"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf":
		return true
	default:
		// Object property counts can include omitted runtime-owned fields.
		// Their canonical constraints cannot validate the model's projection.
		return false
	}
}
