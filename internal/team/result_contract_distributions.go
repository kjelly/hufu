package team

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"sort"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// resultDistributionsMax bounds the number of x-hufu-distributions
// declarations in one result contract.
const resultDistributionsMax = 8

// resultDistributionSpec declares a numeric distribution in a structured
// payload. When the object at ValuesPointer is present, its member values
// must sum to Total exactly. When SelectionPointer is also declared and
// present, it must name a member whose value equals the largest value; tied
// largest members are all acceptable. The keys, their meaning and when the
// distribution is required stay in the contract's JSON Schema.
type resultDistributionSpec struct {
	ValuesPointer    string      `json:"values_pointer"`
	Total            json.Number `json:"total"`
	SelectionPointer string      `json:"selection_pointer,omitempty"`
	total            *big.Rat
}

// resultFieldError is one actionable payload error at a JSON Pointer.
// involves lists every payload location the violated constraint reads, so
// repair classification can refuse constraints over runtime-owned data.
type resultFieldError struct {
	Pointer  string
	Message  string
	involves []string
}

// resultFieldErrors carries semantic contract violations that the JSON Schema
// cannot express, in the same "location: message" form as schema errors.
type resultFieldErrors []resultFieldError

func (errs resultFieldErrors) Error() string {
	lines := make([]string, 0, len(errs))
	for _, problem := range errs {
		lines = append(lines, problem.Pointer+": "+problem.Message)
	}
	return strings.Join(lines, "; ")
}

func compileResultDistributions(root map[string]any, schema *jsonschema.Schema) ([]resultDistributionSpec, error) {
	raw, present := root["x-hufu-distributions"]
	if !present {
		return nil, nil
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("x-hufu-distributions: %w", err)
	}
	var specs []resultDistributionSpec
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	decoder.UseNumber()
	if err := decoder.Decode(&specs); err != nil {
		return nil, fmt.Errorf("x-hufu-distributions: %w", err)
	}
	if len(specs) == 0 || len(specs) > resultDistributionsMax {
		return nil, fmt.Errorf("x-hufu-distributions requires 1–%d declarations", resultDistributionsMax)
	}
	var pointers []string
	for i := range specs {
		if err := specs[i].compile(schema, pointers); err != nil {
			return nil, fmt.Errorf("x-hufu-distributions[%d]: %w", i, err)
		}
		pointers = append(pointers, specs[i].ValuesPointer)
		if specs[i].SelectionPointer != "" {
			pointers = append(pointers, specs[i].SelectionPointer)
		}
	}
	return specs, nil
}

func (spec *resultDistributionSpec) compile(schema *jsonschema.Schema, used []string) error {
	total, ok := new(big.Rat).SetString(spec.Total.String())
	if spec.Total == "" || !ok || total.Sign() < 0 {
		return errors.New("total must be a non-negative number")
	}
	spec.total = total
	valuesNodes, err := resultDistributionSchemaNodes(schema, spec.ValuesPointer)
	if err != nil {
		return fmt.Errorf("values_pointer: %w", err)
	}
	members := resultDistributionMembers(valuesNodes)
	if len(members) < 2 || !resultDistributionTypesWithin(valuesNodes, "object") {
		return fmt.Errorf("values_pointer %q must select an object schema declaring at least two properties", spec.ValuesPointer)
	}
	if err := resultDistributionCheckMembers(spec.ValuesPointer, valuesNodes, members); err != nil {
		return err
	}
	for _, pointer := range used {
		if resultPointersOverlap(pointer, spec.ValuesPointer) || (spec.SelectionPointer != "" && resultPointersOverlap(pointer, spec.SelectionPointer)) {
			return fmt.Errorf("pointer overlaps another declaration at %q", pointer)
		}
	}
	if spec.SelectionPointer == "" {
		return nil
	}
	if resultPointersOverlap(spec.ValuesPointer, spec.SelectionPointer) {
		return errors.New("selection_pointer must not overlap values_pointer")
	}
	selectionNodes, err := resultDistributionSchemaNodes(schema, spec.SelectionPointer)
	if err != nil {
		return fmt.Errorf("selection_pointer: %w", err)
	}
	enums := resultDistributionEnums(selectionNodes)
	if len(enums) == 0 || !resultDistributionTypesAllow(selectionNodes, "string") {
		return fmt.Errorf("selection_pointer %q must select a schema with a string enum", spec.SelectionPointer)
	}
	for _, enum := range enums {
		for _, option := range enum.Values {
			name, ok := option.(string)
			if !ok || members[name] == nil {
				return fmt.Errorf("selection option %v is not a property of %q", option, spec.ValuesPointer)
			}
		}
	}
	return nil
}

// resultDistributionLayers returns every schema that applies to the same
// instance as nodes: each node and the targets along its $ref chain, since a
// keyword beside $ref still applies.
func resultDistributionLayers(nodes []*jsonschema.Schema) []*jsonschema.Schema {
	var layers []*jsonschema.Schema
	for _, node := range nodes {
		for depth := 0; node != nil && depth < 32; depth, node = depth+1, node.Ref {
			layers = append(layers, node)
		}
	}
	return layers
}

// resultDistributionEnums returns the non-empty enum keywords that apply to
// the selection. Each must name only distribution members.
func resultDistributionEnums(nodes []*jsonschema.Schema) []*jsonschema.Enum {
	var enums []*jsonschema.Enum
	for _, layer := range resultDistributionLayers(nodes) {
		if layer.Enum != nil && len(layer.Enum.Values) > 0 {
			enums = append(enums, layer.Enum)
		}
	}
	return enums
}

// resultDistributionMembers collects the named member schemas declared at
// every layer that applies to the values object. Every layer constrains the
// same object, so a member's constraints are the conjunction of its schemas.
func resultDistributionMembers(nodes []*jsonschema.Schema) map[string][]*jsonschema.Schema {
	members := make(map[string][]*jsonschema.Schema)
	for _, layer := range resultDistributionLayers(nodes) {
		for name, member := range layer.Properties {
			members[name] = append(members[name], member)
		}
	}
	return members
}

// resultDistributionCheckMembers rejects member schemas that explicitly allow
// a non-number, whether declared as properties or as additional or pattern
// properties at any layer that applies to the values object: admission checks
// every member present in the object.
func resultDistributionCheckMembers(pointer string, nodes []*jsonschema.Schema, members map[string][]*jsonschema.Schema) error {
	names := make([]string, 0, len(members))
	for name := range members {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !resultDistributionTypesWithin(members[name], "number", "integer") {
			return fmt.Errorf("values_pointer %q member %q must allow only numbers", pointer, name)
		}
	}
	for _, layer := range resultDistributionLayers(nodes) {
		if extra, ok := layer.AdditionalProperties.(*jsonschema.Schema); ok && !resultDistributionTypesWithin([]*jsonschema.Schema{extra}, "number", "integer") {
			return fmt.Errorf("values_pointer %q additionalProperties must allow only numbers", pointer)
		}
		for pattern, member := range layer.PatternProperties {
			if !resultDistributionTypesWithin([]*jsonschema.Schema{member}, "number", "integer") {
				return fmt.Errorf("values_pointer %q patternProperties %q must allow only numbers", pointer, pattern.String())
			}
		}
	}
	return nil
}

// resultDistributionSchemaNodes follows directly declared properties from
// the root schema to the location a pointer selects. At each step it reads
// every layer of the parent (each schema and its local $ref chain, since
// keywords beside $ref still apply) and keeps every schema that applies to
// the child: the named property, matching patternProperties and, for a layer
// with neither, its additionalProperties schema. At least one layer must
// name the property. The schemas are not resolved: callers walk their $ref
// chains through resultDistributionLayers.
func resultDistributionSchemaNodes(root *jsonschema.Schema, pointer string) ([]*jsonschema.Schema, error) {
	if pointer == "" || validateJSONPointer(pointer) != nil {
		return nil, fmt.Errorf("%q must be a non-empty JSON Pointer", pointer)
	}
	nodes := []*jsonschema.Schema{root}
	for _, token := range fixedCollectionPointerTokens(pointer) {
		var next []*jsonschema.Schema
		declared := false
		for _, layer := range resultDistributionLayers(nodes) {
			matched := false
			if child := layer.Properties[token]; child != nil {
				next, declared, matched = append(next, child), true, true
			}
			for pattern, child := range layer.PatternProperties {
				if pattern.MatchString(token) {
					next, matched = append(next, child), true
				}
			}
			if extra, ok := layer.AdditionalProperties.(*jsonschema.Schema); ok && !matched {
				next = append(next, extra)
			}
		}
		if !declared {
			return nil, fmt.Errorf("%q is not a declared schema property path", pointer)
		}
		nodes = next
	}
	return nodes, nil
}

// resultDistributionJSONTypes are the JSON Schema type names, with integer
// listed separately because "number" admits integers.
var resultDistributionJSONTypes = []string{"null", "boolean", "number", "integer", "string", "array", "object"}

// resultDistributionEffectiveTypes returns the types a schema node admits by
// its explicit "type" keywords, intersected along its $ref chain (a "type"
// beside $ref still applies). A chain without "type" admits every type.
func resultDistributionEffectiveTypes(node *jsonschema.Schema) []string {
	admitted := slices.Clone(resultDistributionJSONTypes)
	for depth := 0; node != nil && depth < 32; depth, node = depth+1, node.Ref {
		if node.Types == nil || node.Types.IsEmpty() {
			continue
		}
		declared := node.Types.ToStrings()
		if slices.Contains(declared, "number") {
			declared = append(declared, "integer")
		}
		admitted = slices.DeleteFunc(admitted, func(name string) bool { return !slices.Contains(declared, name) })
	}
	return admitted
}

// resultDistributionAdmittedTypes intersects the effective types of nodes.
func resultDistributionAdmittedTypes(nodes []*jsonschema.Schema) []string {
	admitted := slices.Clone(resultDistributionJSONTypes)
	for _, node := range nodes {
		effective := resultDistributionEffectiveTypes(node)
		admitted = slices.DeleteFunc(admitted, func(name string) bool { return !slices.Contains(effective, name) })
	}
	return admitted
}

// resultDistributionTypesWithin reports whether every type that all of nodes
// together explicitly admit (the intersection of their "type" keywords) is
// one of allowed. Nodes without "type" pass: the extension rejects only
// declarations whose schema-valid values it would later refuse at admission.
func resultDistributionTypesWithin(nodes []*jsonschema.Schema, allowed ...string) bool {
	admitted := resultDistributionAdmittedTypes(nodes)
	if len(admitted) == len(resultDistributionJSONTypes) {
		return true
	}
	for _, name := range admitted {
		if !slices.Contains(allowed, name) {
			return false
		}
	}
	return true
}

// resultDistributionTypesAllow reports whether the explicit "type" keywords
// of all of nodes, if any, together admit want.
func resultDistributionTypesAllow(nodes []*jsonschema.Schema, want string) bool {
	return slices.Contains(resultDistributionAdmittedTypes(nodes), want)
}

// validateResultDistributions checks every present distribution. Absent
// values are left to the JSON Schema, which decides when they are required.
func validateResultDistributions(value any, specs []resultDistributionSpec) error {
	var problems resultFieldErrors
	for _, spec := range specs {
		involves := []string{spec.ValuesPointer}
		if spec.SelectionPointer != "" {
			involves = append(involves, spec.SelectionPointer)
		}
		for _, problem := range spec.validate(value) {
			problem.involves = involves
			problems = append(problems, problem)
		}
	}
	if len(problems) == 0 {
		return nil
	}
	return problems
}

func (spec resultDistributionSpec) validate(document any) []resultFieldError {
	resolved, valuesErr := resolveJSONPointer(document, spec.ValuesPointer)
	var selected any
	selectionErr := errors.New("not declared")
	if spec.SelectionPointer != "" {
		selected, selectionErr = resolveJSONPointer(document, spec.SelectionPointer)
	}
	if valuesErr != nil {
		if selectionErr == nil {
			return []resultFieldError{{Pointer: spec.SelectionPointer, Message: fmt.Sprintf("a selection requires the distribution at %s", spec.ValuesPointer)}}
		}
		return nil
	}
	members, ok := resolved.(map[string]any)
	if !ok || len(members) == 0 {
		return []resultFieldError{{Pointer: spec.ValuesPointer, Message: "must be a non-empty object of numbers"}}
	}
	keys := make([]string, 0, len(members))
	for key := range members {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	sum := new(big.Rat)
	var largest *big.Rat
	var leaders []string
	numbers := make(map[string]*big.Rat, len(members))
	for _, key := range keys {
		number, ok := toExactJSONNumber(members[key])
		if !ok {
			return []resultFieldError{{Pointer: spec.ValuesPointer + "/" + escapeJSONPointerToken(key), Message: "must be a number"}}
		}
		numbers[key] = number
		sum.Add(sum, number)
		switch {
		case largest == nil || number.Cmp(largest) > 0:
			largest, leaders = number, []string{key}
		case number.Cmp(largest) == 0:
			leaders = append(leaders, key)
		}
	}
	var problems []resultFieldError
	if sum.Cmp(spec.total) != 0 {
		problems = append(problems, resultFieldError{Pointer: spec.ValuesPointer, Message: fmt.Sprintf(
			"values sum to %s, want exactly %s; adjust the values so they add up to %s",
			resultDistributionNumber(sum), resultDistributionNumber(spec.total), resultDistributionNumber(spec.total))})
	}
	if selectionErr != nil {
		return problems
	}
	name, ok := selected.(string)
	number := numbers[name]
	if !ok || number == nil {
		return append(problems, resultFieldError{Pointer: spec.SelectionPointer, Message: fmt.Sprintf("must name a member of %s", spec.ValuesPointer)})
	}
	if number.Cmp(largest) != 0 {
		problems = append(problems, resultFieldError{Pointer: spec.SelectionPointer, Message: fmt.Sprintf(
			"selects %q with %s, below the largest value %s (%s); select a largest member or revise the values",
			name, resultDistributionNumber(number), resultDistributionNumber(largest), strings.Join(leaders, ", "))})
	}
	return problems
}

func resultDistributionNumber(value *big.Rat) string {
	if value.IsInt() {
		return value.Num().String()
	}
	return value.FloatString(6)
}
