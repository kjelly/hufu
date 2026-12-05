package team

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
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
	walk := newResultDistributionWalk()
	for i := range specs {
		if err := specs[i].compile(schema, pointers, walk); err != nil {
			return nil, fmt.Errorf("x-hufu-distributions[%d]: %w", i, err)
		}
		pointers = append(pointers, specs[i].ValuesPointer)
		if specs[i].SelectionPointer != "" {
			pointers = append(pointers, specs[i].SelectionPointer)
		}
	}
	return specs, nil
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
