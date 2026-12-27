package team

import (
	"encoding/json/v2"
	"fmt"
	"strings"
)

// The contract owns both labels. Missing, null or non-array references never
// count as empty, and the comparison never rewrites either submitted field.
type taskResultItemsProjection struct {
	Pointer  string  `json:"pointer"`
	Empty    *string `json:"empty"`
	NonEmpty *string `json:"non_empty"`
}

func decodeTaskResultItemsProjection(value any) (taskResultItemsProjection, error) {
	var projection taskResultItemsProjection
	encoded, err := json.Marshal(value)
	if err != nil || len(encoded) > maxTaskResultValueBytes {
		return projection, fmt.Errorf("equals_by_items value must fit within %d bytes", maxTaskResultValueBytes)
	}
	if err := json.Unmarshal(encoded, &projection, json.RejectUnknownMembers(true)); err != nil {
		return projection, fmt.Errorf("equals_by_items requires {pointer, empty, non_empty}: %w", err)
	}
	if projection.Pointer == "" || len(projection.Pointer) > maxTaskResultPointerBytes {
		return projection, fmt.Errorf("equals_by_items requires a nonempty pointer of at most %d bytes", maxTaskResultPointerBytes)
	}
	if err := validateJSONPointer(projection.Pointer); err != nil {
		return projection, fmt.Errorf("equals_by_items has invalid pointer: %w", err)
	}
	if projection.Empty == nil || projection.NonEmpty == nil {
		return projection, fmt.Errorf("equals_by_items requires explicit empty and non_empty string values")
	}
	return projection, nil
}

// statusItemsGuidance states each declared status rule in terms of the fields a
// worker submits. The canonical document nests the payload under "value", which
// the submission schema does not have.
func (contract taskResultSubmissionContract) statusItemsGuidance() []string {
	var rules []string
	for _, assertion := range contract.SubmissionTaskResultAssertions {
		if assertion.Pointer != "/status" || assertion.Op != "equals_by_items" {
			continue
		}
		projection, err := decodeTaskResultItemsProjection(assertion.Value)
		if err != nil {
			continue
		}
		source := projection.Pointer
		if field, ok := strings.CutPrefix(source, "/structured_payload/value/"); ok {
			source = "/structured_payload/" + field
		}
		rules = append(rules, fmt.Sprintf("For completed work, use status %q when the array at %q has any item and %q when it is empty. Decide the array first and preserve every item in it.", *projection.NonEmpty, source, *projection.Empty))
	}
	return rules
}

func evaluateTaskResultItemsProjection(document, value any, resolveErr error, policy any) error {
	projection, err := decodeTaskResultItemsProjection(policy)
	if err != nil {
		return err
	}
	source, err := resolveJSONPointer(document, projection.Pointer)
	if err != nil {
		return fmt.Errorf("equals_by_items reference %q could not be resolved: %w", projection.Pointer, err)
	}
	items, ok := source.([]any)
	if !ok || len(items) > maxTaskResultAssertionItems {
		return fmt.Errorf("equals_by_items reference %q must be a bounded array", projection.Pointer)
	}
	if resolveErr != nil {
		return fmt.Errorf("equals_by_items target could not be resolved: %w", resolveErr)
	}
	expected, branch := *projection.Empty, "empty"
	if len(items) > 0 {
		expected, branch = *projection.NonEmpty, "non_empty"
	}
	if !equalJSONValues(value, expected) {
		return fmt.Errorf("equals_by_items requires the configured %s label %q for %q (%d items); preserve the referenced array", branch, expected, projection.Pointer, len(items))
	}
	return nil
}

func taskResultAssertionReferencePointer(assertion TaskResultAssertion) string {
	switch assertion.Op {
	case "equals_projection":
		if projection, err := decodeTaskResultProjection(assertion.Value); err == nil {
			return projection.Pointer
		}
	case "equals_by_items":
		if projection, err := decodeTaskResultItemsProjection(assertion.Value); err == nil {
			return projection.Pointer
		}
	}
	return ""
}
