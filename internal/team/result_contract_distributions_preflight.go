package team

import (
	"errors"
	"fmt"
	"math/big"
	"slices"
	"sort"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// resultDistributionWalkBudget bounds the total preflight work of one
// result contract's x-hufu-distributions: every schema layer visited and
// every pattern tested costs one step, across all declarations. Traversal
// deduplicates schemas, so it terminates on recursive and convergent
// references; a contract that would need more work is rejected rather than
// checked partially.
const resultDistributionWalkBudget = 1 << 16

var errResultDistributionTraversal = fmt.Errorf("schema traversal exceeds the %d step preflight budget; simplify the $ref structure", resultDistributionWalkBudget)

// resultDistributionWalk carries the preflight work budget shared by every
// declaration of one contract.
type resultDistributionWalk struct {
	remaining int
}

func newResultDistributionWalk() *resultDistributionWalk {
	return &resultDistributionWalk{remaining: resultDistributionWalkBudget}
}

func (walk *resultDistributionWalk) spend() error {
	if walk.remaining <= 0 {
		return errResultDistributionTraversal
	}
	walk.remaining--
	return nil
}

// resultDistributionJSONTypes are the JSON Schema type names, with integer
// listed separately because "number" admits integers.
var resultDistributionJSONTypes = []string{"null", "boolean", "number", "integer", "string", "array", "object"}

func (spec *resultDistributionSpec) compile(schema *jsonschema.Schema, used []string, walk *resultDistributionWalk) error {
	total, ok := new(big.Rat).SetString(spec.Total.String())
	if spec.Total == "" || !ok || total.Sign() < 0 {
		return errors.New("total must be a non-negative number")
	}
	spec.total = total
	members, err := spec.compileValues(schema, walk)
	if err != nil {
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
	return spec.compileSelection(schema, members, walk)
}

// compileValues checks the values object and returns its named members, each
// with the schemas that constrain it.
func (spec *resultDistributionSpec) compileValues(schema *jsonschema.Schema, walk *resultDistributionWalk) (map[string][]*jsonschema.Schema, error) {
	nodes, err := walk.schemaNodes(schema, spec.ValuesPointer)
	if err != nil {
		return nil, fmt.Errorf("values_pointer: %w", err)
	}
	layers, err := walk.layers(nodes)
	if err != nil {
		return nil, fmt.Errorf("values_pointer: %w", err)
	}
	members := make(map[string][]*jsonschema.Schema)
	for _, layer := range layers {
		for name, member := range layer.Properties {
			members[name] = append(members[name], member)
		}
	}
	isObject, err := walk.typesWithin(layers, "object")
	if err != nil {
		return nil, fmt.Errorf("values_pointer: %w", err)
	}
	if len(members) < 2 || !isObject {
		return nil, fmt.Errorf("values_pointer %q must select an object schema declaring at least two properties", spec.ValuesPointer)
	}
	if err := walk.checkMembers(spec.ValuesPointer, layers, members); err != nil {
		return nil, err
	}
	return members, nil
}

func (spec *resultDistributionSpec) compileSelection(schema *jsonschema.Schema, members map[string][]*jsonschema.Schema, walk *resultDistributionWalk) error {
	nodes, err := walk.schemaNodes(schema, spec.SelectionPointer)
	if err != nil {
		return fmt.Errorf("selection_pointer: %w", err)
	}
	layers, err := walk.layers(nodes)
	if err != nil {
		return fmt.Errorf("selection_pointer: %w", err)
	}
	var enums []*jsonschema.Enum
	for _, layer := range layers {
		if layer.Enum != nil && len(layer.Enum.Values) > 0 {
			enums = append(enums, layer.Enum)
		}
	}
	admitted, err := walk.admittedTypes(layers)
	if err != nil {
		return fmt.Errorf("selection_pointer: %w", err)
	}
	if len(enums) == 0 || !slices.Contains(admitted, "string") {
		return fmt.Errorf("selection_pointer %q must select a schema with a string enum", spec.SelectionPointer)
	}
	// Every enum layer applies; requiring each option to be a member is
	// stricter than intersecting them, never weaker.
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

// checkMembers rejects member schemas that explicitly allow
// a non-number, whether declared as properties (the conjunction of every
// layer naming the member) or as additional or pattern properties of any
// layer: admission checks every member present in the object.
func (walk *resultDistributionWalk) checkMembers(pointer string, layers []*jsonschema.Schema, members map[string][]*jsonschema.Schema) error {
	names := make([]string, 0, len(members))
	for name := range members {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		numeric, err := walk.typesWithin(members[name], "number", "integer")
		if err != nil {
			return fmt.Errorf("values_pointer %q member %q: %w", pointer, name, err)
		}
		if !numeric {
			return fmt.Errorf("values_pointer %q member %q must allow only numbers", pointer, name)
		}
	}
	for _, layer := range layers {
		if extra, ok := layer.AdditionalProperties.(*jsonschema.Schema); ok {
			numeric, err := walk.typesWithin([]*jsonschema.Schema{extra}, "number", "integer")
			if err != nil {
				return fmt.Errorf("values_pointer %q additionalProperties: %w", pointer, err)
			}
			if !numeric {
				return fmt.Errorf("values_pointer %q additionalProperties must allow only numbers", pointer)
			}
		}
		for pattern, member := range layer.PatternProperties {
			numeric, err := walk.typesWithin([]*jsonschema.Schema{member}, "number", "integer")
			if err != nil {
				return fmt.Errorf("values_pointer %q patternProperties %q: %w", pointer, pattern.String(), err)
			}
			if !numeric {
				return fmt.Errorf("values_pointer %q patternProperties %q must allow only numbers", pointer, pattern.String())
			}
		}
	}
	return nil
}

// layers returns, once each, every schema that applies to the same instance
// as nodes: each node and the targets along its local $ref chain, since a
// keyword beside $ref still applies. Deduplication by schema identity makes
// recursive and convergent references terminate; exhausting the budget is
// an error, never a partial result.
func (walk *resultDistributionWalk) layers(nodes []*jsonschema.Schema) ([]*jsonschema.Schema, error) {
	seen := make(map[*jsonschema.Schema]bool)
	var layers []*jsonschema.Schema
	for _, node := range nodes {
		for ; node != nil && !seen[node]; node = node.Ref {
			if err := walk.spend(); err != nil {
				return nil, err
			}
			seen[node] = true
			layers = append(layers, node)
		}
	}
	return layers, nil
}

// schemaNodes follows directly declared properties from
// the root schema to the location a pointer selects. At each step it reads
// every layer of the parent and keeps, once each, every schema that applies
// to the child: the named property, matching patternProperties and, for a
// layer with neither, its additionalProperties schema. At least one layer
// must name the property. The schemas are not resolved: callers walk their
// $ref chains through layers.
func (walk *resultDistributionWalk) schemaNodes(root *jsonschema.Schema, pointer string) ([]*jsonschema.Schema, error) {
	if pointer == "" || validateJSONPointer(pointer) != nil {
		return nil, fmt.Errorf("%q must be a non-empty JSON Pointer", pointer)
	}
	// Pattern tests cost one budget step each; bounding the pointer bounds
	// the input every test reads.
	if len(pointer) > maxTaskResultPointerBytes {
		return nil, fmt.Errorf("pointer is longer than %d bytes", maxTaskResultPointerBytes)
	}
	nodes := []*jsonschema.Schema{root}
	for _, token := range fixedCollectionPointerTokens(pointer) {
		layers, err := walk.layers(nodes)
		if err != nil {
			return nil, err
		}
		seen := make(map[*jsonschema.Schema]bool)
		var next []*jsonschema.Schema
		add := func(child *jsonschema.Schema) {
			if !seen[child] {
				seen[child] = true
				next = append(next, child)
			}
		}
		declared := false
		for _, layer := range layers {
			matched := false
			if child := layer.Properties[token]; child != nil {
				add(child)
				declared, matched = true, true
			}
			for pattern, child := range layer.PatternProperties {
				if err := walk.spend(); err != nil {
					return nil, err
				}
				if pattern.MatchString(token) {
					add(child)
					matched = true
				}
			}
			if extra, ok := layer.AdditionalProperties.(*jsonschema.Schema); ok && !matched {
				add(extra)
			}
		}
		if !declared {
			return nil, fmt.Errorf("%q is not a declared schema property path", pointer)
		}
		nodes = next
	}
	return nodes, nil
}

// admittedTypes returns the types that every layer of
// nodes admits through its explicit "type" keyword. Without any "type" it
// admits every type.
func (walk *resultDistributionWalk) admittedTypes(nodes []*jsonschema.Schema) ([]string, error) {
	layers, err := walk.layers(nodes)
	if err != nil {
		return nil, err
	}
	admitted := slices.Clone(resultDistributionJSONTypes)
	for _, layer := range layers {
		if layer.Types == nil || layer.Types.IsEmpty() {
			continue
		}
		declared := layer.Types.ToStrings()
		if slices.Contains(declared, "number") {
			declared = append(declared, "integer")
		}
		admitted = slices.DeleteFunc(admitted, func(name string) bool { return !slices.Contains(declared, name) })
	}
	return admitted, nil
}

// typesWithin reports whether every type that all layers of
// nodes together explicitly admit is one of allowed. Nodes without "type"
// pass: the extension rejects only declarations whose schema-valid values it
// would later refuse at admission.
func (walk *resultDistributionWalk) typesWithin(nodes []*jsonschema.Schema, allowed ...string) (bool, error) {
	admitted, err := walk.admittedTypes(nodes)
	if err != nil || len(admitted) == len(resultDistributionJSONTypes) {
		return err == nil, err
	}
	for _, name := range admitted {
		if !slices.Contains(allowed, name) {
			return false, nil
		}
	}
	return true, nil
}
