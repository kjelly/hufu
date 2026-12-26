package team

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/kjelly/hufu/internal/utils"
)

// Attribution classes for a payload that durable event redaction would rewrite.
// They name where the rewritten value came from, never what it contained.
const (
	// redactionModelField: the rewritten value is in a field the model authored.
	redactionModelField = "model_field"
	// redactionRuntimeSource: the rewritten value is in a field the runtime bound
	// from a protected source, so editing the submission cannot change it.
	redactionRuntimeSource = "runtime_bound_source"
	// redactionUnattributed: redaction changed the payload but no declared field
	// can be named as the cause.
	redactionUnattributed = "unattributed"

	redactionDiagnosticMaxLocations = 3
	redactionDiagnosticMaxDepth     = 64
)

// redactionInstability describes where event redaction changes a payload.
// Locations are JSON Pointers whose object keys are limited to names declared
// by the result schema; any other key is shown as "*" so that a model-chosen
// key (which may itself carry a credential) is never echoed.
type redactionInstability struct {
	Attribution string
	Locations   []string
	Total       int
}

// diagnoseRedactionInstability compares canonical with its redacted form and
// reports the changed locations. It only reads the bytes and never returns a
// value from the payload.
func diagnoseRedactionInstability(compiled *CompiledResultContract, canonical []byte) redactionInstability {
	result := redactionInstability{Attribution: redactionUnattributed}
	redacted, err := utils.RedactJSON(canonical)
	if err != nil {
		return result
	}
	before, err := decodeResultContractJSON(canonical)
	if err != nil {
		return result
	}
	after, err := decodeResultContractJSON(redacted)
	if err != nil {
		return result
	}
	var schema *jsonschema.Schema
	if compiled != nil {
		schema = compiled.schema
	}
	var found []redactionChange
	collectRedactionChanges(before, after, schema, nil, &found)
	result.Total = len(found)
	if len(found) == 0 {
		return result
	}
	for _, change := range found[:min(len(found), redactionDiagnosticMaxLocations)] {
		result.Locations = append(result.Locations, change.pointer)
	}
	result.Attribution = attributeRedactionChange(compiled, found[0])
	for _, change := range found[1:] {
		if attributeRedactionChange(compiled, change) != result.Attribution {
			// Mixed causes cannot be summarized by one class.
			result.Attribution = redactionUnattributed
			break
		}
	}
	return result
}

type redactionChange struct {
	pointer string
	// topLevel is the declared top-level property that contains the change, or
	// empty when the key is not declared by the schema.
	topLevel string
}

func attributeRedactionChange(compiled *CompiledResultContract, change redactionChange) string {
	if change.topLevel == "" {
		return redactionUnattributed
	}
	if isRuntimeBoundPointer(compiled, change.pointer) {
		return redactionRuntimeSource
	}
	return redactionModelField
}

func isRuntimeBoundPointer(compiled *CompiledResultContract, pointer string) bool {
	if compiled == nil || pointer == "" {
		return false
	}
	within := func(target string) bool {
		return target != "" && (pointer == target || strings.HasPrefix(pointer, target+"/"))
	}
	for _, spec := range compiled.runtimeInputs {
		if within(spec.Target) {
			return true
		}
	}
	if spec := compiled.evidenceInputs; spec != nil && spec.runtimeOwned() {
		if within(spec.ItemsPointer) || (spec.RuntimeComplete && within(spec.CompletePointer)) {
			return true
		}
	}
	for _, spec := range compiled.fixedCollections {
		if !strings.HasPrefix(pointer, spec.ItemsPointer+"/") {
			continue
		}
		rest := strings.TrimPrefix(pointer, spec.ItemsPointer+"/")
		_, afterIndex, ok := strings.Cut(rest, "/")
		if !ok {
			continue
		}
		fieldToken, _, _ := strings.Cut(afterIndex, "/")
		if spec.fixedFields()[unescapeRedactionToken(fieldToken)] {
			return true
		}
	}
	return false
}

func collectRedactionChanges(before, after any, schema *jsonschema.Schema, path []string, found *[]redactionChange) {
	if len(path) > redactionDiagnosticMaxDepth {
		return
	}
	record := func() {
		change := redactionChange{pointer: "/" + strings.Join(path, "/")}
		if len(path) == 0 {
			change.pointer = ""
		}
		if len(path) > 0 && path[0] != "*" {
			change.topLevel = unescapeRedactionToken(path[0])
		}
		*found = append(*found, change)
	}
	switch left := before.(type) {
	case map[string]any:
		right, ok := after.(map[string]any)
		if !ok || len(left) != len(right) {
			record()
			return
		}
		for _, key := range slices.Sorted(maps.Keys(left)) {
			next, present := right[key]
			if !present {
				record()
				return
			}
			child := declaredProperty(schema, key)
			segment := "*"
			if child != nil {
				segment = escapeJSONPointerToken(key)
			}
			collectRedactionChanges(left[key], next, child, append(slices.Clone(path), segment), found)
		}
	case []any:
		right, ok := after.([]any)
		if !ok || len(left) != len(right) {
			record()
			return
		}
		for index := range left {
			collectRedactionChanges(left[index], right[index], schemaItem(schema, index), append(slices.Clone(path), strconv.Itoa(index)), found)
		}
	default:
		if before != after {
			record()
		}
	}
}

// unescapeRedactionToken reverses escapeJSONPointerToken for a declared key.
func unescapeRedactionToken(token string) string {
	return strings.ReplaceAll(strings.ReplaceAll(token, "~1", "/"), "~0", "~")
}

func resolveSchemaRef(schema *jsonschema.Schema) *jsonschema.Schema {
	for range redactionDiagnosticMaxDepth {
		if schema == nil || schema.Ref == nil || len(schema.Properties) != 0 || schema.Items2020 != nil {
			return schema
		}
		schema = schema.Ref
	}
	return schema
}

func declaredProperty(schema *jsonschema.Schema, key string) *jsonschema.Schema {
	if schema = resolveSchemaRef(schema); schema == nil {
		return nil
	}
	if prop := schema.Properties[key]; prop != nil {
		return prop
	}
	for range redactionDiagnosticMaxDepth {
		if schema.Ref == nil {
			return nil
		}
		schema = schema.Ref
		if prop := schema.Properties[key]; prop != nil {
			return prop
		}
	}
	return nil
}

func schemaItem(schema *jsonschema.Schema, index int) *jsonschema.Schema {
	if schema = resolveSchemaRef(schema); schema == nil {
		return nil
	}
	if index < len(schema.PrefixItems) {
		return schema.PrefixItems[index]
	}
	return schema.Items2020
}

// describe renders the diagnostic for the worker and the operator.
func (r redactionInstability) describe() string {
	var out strings.Builder
	fmt.Fprintf(&out, "attribution=%s", r.Attribution)
	if len(r.Locations) > 0 {
		locations := slices.Clone(r.Locations)
		for i, pointer := range locations {
			if pointer == "" {
				locations[i] = "<root>"
			}
		}
		fmt.Fprintf(&out, ", locations=%s", strings.Join(locations, ","))
		if r.Total > len(r.Locations) {
			fmt.Fprintf(&out, " (+%d more)", r.Total-len(r.Locations))
		}
	}
	return out.String()
}
