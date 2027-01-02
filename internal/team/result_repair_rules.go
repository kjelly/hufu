package team

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// A pinned candidate is the only source of result content, so each edit needs
// a reason why it cannot replace a submitted judgment. A rule names that
// reason as its class. An issue without a rule is offered no edit, and any
// edit aimed at it is refused.
type repairClass string

const (
	// The runtime can compute the value, so the edit carries no judgment.
	repairMechanical repairClass = "mechanical"
	// The target is absent or empty, so the edit overwrites no claim.
	repairFill repairClass = "fill"
	// The value comes from a set the runtime authenticates. It never chooses.
	repairSelect repairClass = "select"
	// The text changes, so a separate decision compares both versions.
	repairReword repairClass = "reword"
	// Schemas that did not opt in keep their type and enum correction.
	repairUnpinned repairClass = "unpinned"
)

// repairState is one rejected candidate as the prompt and the edit tool see it.
type repairState struct {
	ctx         context.Context
	coordinator *Coordinator
	item        *TodoItem
	compiled    *CompiledResultContract
	schema      map[string]any
	document    map[string]any
	issues      []ResultSubmissionIssue
	pinned      bool
	note        *candidateNote
}

// repairRule holds everything the runtime knows about one kind of rejected
// field: what the tool may promise, what the worker is told and which edit is
// admitted. Rules sharing a code are tried in table order.
type repairRule struct {
	name      string
	class     repairClass
	code      string
	operation string
	// handles narrows a code that several rules share.
	handles func(*repairState, ResultSubmissionIssue) bool
	// claims replaces the default match of operation and exact pointer.
	claims func(*repairState, ResultSubmissionIssue, resultCandidateEdit) bool
	// permission is this rule's clause in the edit tool description.
	permission string
	// admit checks whether the rule is usable on this document.
	admit func(*repairState, ResultSubmissionIssue) error
	// guide runs with the rejected value. done suppresses the generic preview.
	guide func(s *repairState, issue ResultSubmissionIssue, node map[string]any, value any) (text string, done bool, err error)
	// frame is added once to the instructions when guide offered an edit.
	// Frames appear in table order.
	frame string
	apply func(*repairState, ResultSubmissionIssue, resultCandidateEdit) (*resultCondensation, error)
	// derive returns the only edit this rule admits, when one exists.
	derive func(*repairState, ResultSubmissionIssue) (resultCandidateEdit, bool)
	// single requires the edit to be the only one in its call.
	single bool
	// atomic forbids storing the edit while diagnosis still reports an issue.
	atomic bool
}

var repairRules []repairRule

func init() {
	repairRules = []repairRule{
		{name: "observed key", class: repairSelect, code: unknownEvidenceIssue, operation: "replace",
			permission: "replace corrects an explicitly rejected unknown key using an observed key",
			claims:     func(s *repairState, _ ResultSubmissionIssue, _ resultCandidateEdit) bool { return len(s.issues) == 1 },
			guide:      guideCitation, apply: applyObservedKey},
		{name: "note", class: repairReword, code: "additional_property", single: true,
			permission: "only for explicitly offered undeclared text, move appends verbatim or remove proposes withdrawal of formatting noise, subject to independent review",
			handles:    func(s *repairState, _ ResultSubmissionIssue) bool { return s.note != nil },
			claims:     func(*repairState, ResultSubmissionIssue, resultCandidateEdit) bool { return true },
			apply: func(s *repairState, _ ResultSubmissionIssue, edit resultCandidateEdit) (*resultCondensation, error) {
				return s.note.apply(s.document, edit)
			}},
		{name: "undeclared null", class: repairMechanical, code: "additional_property", operation: "remove",
			permission: "remove withdraws only an undeclared additional_property whose value is null",
			handles: func(s *repairState, issue ResultSubmissionIssue) bool {
				return candidateRemovableNullProperty(s.schema, s.document, issue.Pointer)
			},
			claims: claimsRemoval,
			// The key itself can carry a statement, so only its author withdraws it.
			apply: applyRemoveNull},
		// A value under an undeclared key is a statement. No edit may drop it,
		// so the worker is told before it spends its correction on a removal.
		{name: "undeclared value", class: repairMechanical, code: "additional_property", operation: "move",
			permission: "an undeclared additional_property that has a value cannot be removed; move it unchanged to a declared field of the same name",
			guide: func(_ *repairState, issue ResultSubmissionIssue, _ map[string]any, _ any) (string, bool, error) {
				_, name, _ := strings.CutLast(issue.Pointer, "/")
				return fmt.Sprintf("\n%s is not declared and has a value. remove is refused for it. The only admitted edit moves it unchanged, with from %q, to a declared field named %q that its content belongs to. If no destination clearly fits, do not guess.\n", issue.Pointer, issue.Pointer, name), false, nil
			}},
		{name: "shorter wording", class: repairReword, code: "max_length", operation: "replace",
			permission: "replace supplies shorter wording only for a field explicitly offered for rewording",
			frame:      " Only a field explicitly offered for rewording below may receive shorter wording.",
			handles: func(s *repairState, issue ResultSubmissionIssue) bool {
				_, _, ok := s.condensable(issue)
				return ok
			},
			guide: func(s *repairState, issue ResultSubmissionIssue, _ map[string]any, _ any) (string, bool, error) {
				text, limit, _ := s.condensable(issue)
				data, err := json.Marshal(text)
				if err != nil {
					return "", false, err
				}
				return condensationPrompt(issue.Pointer, limit, string(data)), true, nil
			},
			apply: applyCondensation},
		{name: "whitespace trim", class: repairMechanical, code: "max_length", operation: "replace",
			permission: "replace removes surrounding whitespace to satisfy a length limit",
			admit: func(s *repairState, issue ResultSubmissionIssue) error {
				if _, ok := deriveTrim(s, issue); !ok {
					return fmt.Errorf("candidate_requires_review: %s cannot satisfy its length limits by trimming surrounding whitespace; the original claim cannot be shortened without review", issue.Pointer)
				}
				return nil
			},
			guide: guideTrim, derive: deriveTrim,
			apply: func(s *repairState, issue ResultSubmissionIssue, edit resultCandidateEdit) (*resultCondensation, error) {
				return nil, trimResultCandidateString(s.document, edit, issue, candidateSchemaAtPath(s.schema, edit.Path, true))
			}},
		{name: "masked text", class: repairReword, code: maskedTextIssue, operation: "replace",
			permission: "replace restates explicitly offered masked text",
			frame:      " Only a field explicitly offered for restating below may receive new wording.",
			claims: func(_ *repairState, issue ResultSubmissionIssue, edit resultCandidateEdit) bool {
				return issue.Pointer == edit.Path
			},
			guide: func(_ *repairState, issue ResultSubmissionIssue, _ map[string]any, value any) (string, bool, error) {
				data, err := json.Marshal(value)
				if err != nil {
					return "", false, err
				}
				return maskedTextPrompt(issue.Pointer, string(data)), true, nil
			},
			apply: func(s *repairState, _ ResultSubmissionIssue, edit resultCandidateEdit) (*resultCondensation, error) {
				return restateMaskedField(s.document, edit)
			}},
		{name: "single citation", class: repairSelect, code: "max_items", operation: "replace",
			permission: "replace selects one original reference for an explicitly offered citation correction",
			handles:    func(s *repairState, issue ResultSubmissionIssue) bool { return singleEvidenceIssue(s.compiled, issue) },
			claims: func(_ *repairState, issue ResultSubmissionIssue, edit resultCandidateEdit) bool {
				return issue.Pointer == edit.Path
			},
			guide: guideCitation,
			apply: func(s *repairState, _ ResultSubmissionIssue, edit resultCandidateEdit) (*resultCondensation, error) {
				return nil, replaceCandidateEvidence(s.document, edit)
			}},
		{name: "tagged item", class: repairFill, code: "missing_item", operation: "add", atomic: true,
			permission: "add appends one missing_item at the offered array path followed by /-",
			claims: func(s *repairState, issue ResultSubmissionIssue, edit resultCandidateEdit) bool {
				return s.pinned && edit.Operation == "add" && edit.From == "" && edit.Path == issue.Pointer+"/-" && len(issue.Expected) == 2
			},
			guide: func(_ *repairState, issue ResultSubmissionIssue, _ map[string]any, _ any) (string, bool, error) {
				if len(issue.Expected) != 2 {
					return "", false, nil
				}
				return fmt.Sprintf("\nUse add at %s/- with one evidence-supported object with %q set to %q. Keep existing items intact. Include any projected_status correction in the same edits.\n", issue.Pointer, issue.Expected[0], issue.Expected[1]), false, nil
			},
			apply: applyTaggedItem},
		{name: "array selector", class: repairSelect, code: "array_choice", operation: "replace", handles: pinnedOnly,
			permission: "replace corrects a conflicting array_choice with an offered alternative",
			apply:      applyArrayConflict},
		{name: "empty array", class: repairFill, code: "empty_array", operation: "replace", handles: pinnedOnly,
			permission: "replace fills an explicitly rejected empty_array",
			guide: func(_ *repairState, issue ResultSubmissionIssue, _ map[string]any, _ any) (string, bool, error) {
				return fmt.Sprintf("\nResolve the conflict with ONE replace edit. Fill %s with entries supported by the original evidence OR replace the array_choice with an offered alternative justified by that evidence. Never invent entries. Preserve other fields.\n", issue.Pointer), false, nil
			},
			apply: applyArrayConflict},
		{name: "singleton wrapper", class: repairMechanical, code: "invalid_type", operation: "replace",
			handles: func(s *repairState, issue ResultSubmissionIssue) bool {
				_, _, wrapped := s.wrapper(issue)
				return s.pinned && wrapped != nil
			},
			permission: "replace wraps an object unchanged in a singleton array when explicitly offered",
			guide:      guideWrapper, apply: applyWrapper, derive: deriveWrapper},
		{name: "projected status", class: repairMechanical, code: "projected_status", operation: "replace",
			permission: "replace sets the exact runtime-projected status",
			apply:      applyProjectedStatus,
			derive:     deriveProjectedStatus},
		{name: "missing property", class: repairFill, code: "missing_property", operation: "add",
			permission: "add fills a missing property",
			apply:      applyScalar},
		{name: "scalar type", class: repairUnpinned, code: "invalid_type", operation: "replace", handles: unpinnedOnly,
			permission: "replace corrects an invalid scalar",
			apply:      applyScalar},
		{name: "scalar enum", class: repairUnpinned, code: "invalid_enum", operation: "replace", handles: unpinnedOnly,
			permission: "replace corrects an invalid scalar",
			apply:      applyScalar},
		// Resolved by moving a field that belongs to another alternative.
		{name: "exclusive alternatives", class: repairMechanical, code: "one_of_overlap", handles: pinnedOnly,
			admit: func(s *repairState, issue ResultSubmissionIssue) error {
				if !candidateOverlapResolvable(s.schema, s.document, issue.Pointer, s.issues) {
					return fmt.Errorf("candidate_requires_review: %s satisfies multiple exclusive alternatives; edits cannot discard a submitted value", issue.Pointer)
				}
				return nil
			}},
	}
}

func claimsRemoval(_ *repairState, issue ResultSubmissionIssue, edit resultCandidateEdit) bool {
	return edit.Operation == "remove" && issue.Pointer == edit.Path
}

func pinnedOnly(s *repairState, _ ResultSubmissionIssue) bool   { return s.pinned }
func unpinnedOnly(s *repairState, _ ResultSubmissionIssue) bool { return !s.pinned }

// newRepairState reads the contract view shared by the repair prompt and the
// edit tool, so both resolve an issue to the same rule.
func (c *Coordinator) newRepairState(ctx context.Context, item *TodoItem, document map[string]any, issues []ResultSubmissionIssue) (*repairState, error) {
	compiled, err := c.compiledResultContract(item.ResultContract)
	if err != nil {
		return nil, err
	}
	schema := submissionSchema((&submitResultTool{coordinator: c, todoID: item.ID}).candidateValidationInfo())
	state := &repairState{
		ctx: ctx, coordinator: c, item: item, compiled: compiled, schema: schema, document: document, issues: issues,
		pinned: compiled != nil && compiled.pinnedCandidateRepair,
		note:   reviewableNote(compiled, schema, document, issues),
	}
	// Structural validation can fail before masking is checked. Keep the
	// specific reason for an edit that was already forbidden. Otherwise
	// stop before a correction elsewhere can admit the masked copy.
	if slices.ContainsFunc(issues, func(issue ResultSubmissionIssue) bool { return !isMaskedTextIssue(issue) }) && containsRedactionMarker(document) {
		if _, err := state.offer(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("candidate_requires_review: structural correction cannot authenticate masked content")
	}
	return state, nil
}

func (s *repairState) ruleForIssue(issue ResultSubmissionIssue) *repairRule {
	for i := range repairRules {
		rule := &repairRules[i]
		if rule.code == issue.Code && (rule.handles == nil || rule.handles(s, issue)) {
			return rule
		}
	}
	return nil
}

func (s *repairState) ruleForEdit(edit resultCandidateEdit) (*repairRule, ResultSubmissionIssue) {
	for i := range repairRules {
		rule := &repairRules[i]
		if rule.apply == nil {
			continue
		}
		for _, issue := range s.issues {
			if rule.code != issue.Code || rule.handles != nil && !rule.handles(s, issue) {
				continue
			}
			if rule.claims != nil && rule.claims(s, issue, edit) ||
				rule.claims == nil && rule.operation == edit.Operation && edit.From == "" && issue.Pointer == edit.Path {
				return rule, issue
			}
		}
	}
	return nil, ResultSubmissionIssue{}
}

// applyEdit admits one edit through the rule for its rejected field. Move is
// the one edit that is not tied to a single issue.
func (s *repairState) applyEdit(edit resultCandidateEdit) (*resultCondensation, error) {
	if rule, issue := s.ruleForEdit(edit); rule != nil {
		return rule.apply(s, issue, edit)
	}
	if edit.Path == "" || validateJSONPointer(edit.Path) != nil {
		return nil, fmt.Errorf("invalid destination pointer")
	}
	switch edit.Operation {
	case "move":
		return nil, moveResultCandidateValue(s.document, edit, s.issues, s.schema)
	case "remove":
		if edit.From != "" || len(edit.Value) != 0 {
			return nil, fmt.Errorf("remove cannot specify from or value")
		}
		return nil, fmt.Errorf("remove requires a diagnosed additional_property at the target path")
	case "add", "replace":
		// A type or enum error diagnoses a representation mismatch; it does
		// not tell us which value preserves the model's original judgment.
		if s.pinned && edit.Operation == "replace" {
			return nil, fmt.Errorf("pinned replacement requires an exact length trim or runtime-projected status")
		}
		return nil, fmt.Errorf("edit is outside the rejected fields")
	}
	return nil, fmt.Errorf("unknown edit operation")
}

// mechanicalEdits derives every fixed edit for preview. The runtime may
// submit them without a worker only when they cover every issue.
func (s *repairState) mechanicalEdits() ([]resultCandidateEdit, bool) {
	if !s.pinned || len(s.issues) == 0 {
		return nil, false
	}
	edits := make([]resultCandidateEdit, 0, len(s.issues))
	for _, issue := range s.issues {
		rule := s.ruleForIssue(issue)
		if rule == nil || rule.class != repairMechanical || rule.derive == nil {
			continue
		}
		if edit, ok := rule.derive(s, issue); ok {
			edits = append(edits, edit)
		}
	}
	return edits, len(edits) == len(s.issues)
}

// Resolve every issue against the original document, before applying any
// edits. Earlier edits cannot make an ambiguous destination appear unique.
type repairOffer struct {
	issues      []ResultSubmissionIssue
	permissions []string
	operations  []string
	moves       map[string]string
}

func (o *repairOffer) allow(operation, permission string) {
	if operation != "" && !slices.Contains(o.operations, operation) {
		o.operations = append(o.operations, operation)
	}
	if permission != "" && !slices.Contains(o.permissions, permission) {
		o.permissions = append(o.permissions, permission)
	}
}

func (s *repairState) offer() (repairOffer, error) {
	offer := repairOffer{issues: s.issues, moves: make(map[string]string)}
	if !s.pinned {
		offer.allow("move", "move preserves an existing misplaced value")
		for _, issue := range s.issues {
			rule := s.ruleForIssue(issue)
			if rule != nil {
				offer.allow(rule.operation, rule.permission)
			}
		}
		offer.operations = nil // Retain the legacy tool schema.
		return offer, nil
	}
	for _, issue := range s.issues {
		rule := s.ruleForIssue(issue)
		if rule != nil && rule.admit != nil {
			if err := rule.admit(s, issue); err != nil {
				return repairOffer{}, err
			}
		}
		switch {
		case rule == nil && !s.misplacedAlternative(issue):
			return repairOffer{}, s.unsupportedIssue(issue)
		case rule == nil || rule.operation == "move":
			target := candidateMoveDestination(s.schema, s.document, issue.Pointer, s.issues)
			if target == "" {
				return repairOffer{}, fmt.Errorf("candidate_requires_review: %s has no declared destination with unique ownership and an empty slot", issue.Pointer)
			}
			offer.moves[issue.Pointer] = target
			offer.allow("move", "move preserves an existing misplaced value")
		case s.note != nil:
			offer.allow("move", rule.permission)
			offer.allow("remove", rule.permission)
		}
	}
	if err := s.previewFixedEdits(&offer); err != nil {
		return repairOffer{}, err
	}
	for _, issue := range offer.issues {
		if rule := s.ruleForIssue(issue); rule != nil {
			offer.allow(rule.operation, rule.permission)
		}
	}
	return offer, nil
}

// Evaluate conditions after all fixed changes. A partial preview can expose
// a transient omission or hide one that only the complete batch reveals.
func (s *repairState) previewFixedEdits(offer *repairOffer) error {
	edits, _ := s.mechanicalEdits()
	for _, issue := range s.issues {
		if dest := offer.moves[issue.Pointer]; dest != "" {
			edits = append(edits, resultCandidateEdit{Operation: "move", From: issue.Pointer, Path: dest})
		}
	}
	if len(edits) == 0 {
		return nil
	}
	// Sequential application can succeed even when the patch would be
	// refused as a batch. Use the same check as decodeCandidatePatch.
	if err := validateCandidateEditSet(edits); err != nil {
		return fmt.Errorf("candidate_requires_review: %w", err)
	}
	preview := *s
	preview.document = cloneExecutionInputMap(s.document)
	for _, edit := range edits {
		if _, err := preview.applyEdit(edit); err != nil {
			return fmt.Errorf("candidate_requires_review: cannot preserve the value at %s", edit.Path)
		}
	}
	data, err := json.Marshal(preview.document)
	if err != nil {
		return err
	}
	tool := submitResultTool{coordinator: s.coordinator, todoID: s.item.ID}
	remaining, truncated, err := tool.candidateIssues(s.ctx, string(data))
	if err != nil || truncated {
		return fmt.Errorf("candidate_requires_review: cannot validate the complete correction")
	}
	for _, issue := range remaining {
		if issue.Code == "one_of_overlap" || !containsCandidateIssue(s.issues, issue) {
			return fmt.Errorf("candidate_requires_review: structural correction leaves %s at %s", issue.Code, issue.Pointer)
		}
	}
	// The move may create a parent or satisfy a choice between disjoint
	// paths. Offer only omissions still diagnosed after the whole batch,
	// including those from bound inputs. Keep the original pin for moves.
	offer.issues = slices.DeleteFunc(slices.Clone(s.issues), func(issue ResultSubmissionIssue) bool {
		return issue.Code == "missing_property" && !containsCandidateIssue(remaining, issue)
	})
	return nil
}

func containsCandidateIssue(issues []ResultSubmissionIssue, issue ResultSubmissionIssue) bool {
	return slices.ContainsFunc(issues, func(other ResultSubmissionIssue) bool {
		return other.Pointer == issue.Pointer && other.Code == issue.Code
	})
}

func (s *repairState) unsupportedIssue(issue ResultSubmissionIssue) error {
	value, _ := resolveJSONPointer(s.document, issue.Pointer)
	if text, ok := value.(string); ok && issue.Code == "invalid_type" && candidateSchemaAt(s.schema, issue.Pointer)["type"] == "object" && !jsontext.Value(text).IsValid() {
		return fmt.Errorf("candidate_requires_review: %s is malformed JSON text; edits cannot reconstruct the original object", issue.Pointer)
	}
	return fmt.Errorf("candidate_requires_review: %s has no lossless correction for %s", issue.Pointer, issue.Code)
}

// A type mismatch alone cannot establish that a declared value belongs
// elsewhere. A conflicting alternative can be resolved by an unchanged move.
func (s *repairState) misplacedAlternative(issue ResultSubmissionIssue) bool {
	parent, _, _ := strings.CutLast(issue.Pointer, "/")
	if issue.Code != "invalid_type" || !containsCandidateIssue(s.issues, ResultSubmissionIssue{Code: "one_of_overlap", Pointer: parent}) {
		return false
	}
	for _, choice := range satisfiedCandidateChoices(s.schema, s.document, parent) {
		for _, name := range choice {
			if parent+"/"+escapeJSONPointerToken(name) == issue.Pointer {
				return true
			}
		}
	}
	return false
}

func atomicRepair(issues []ResultSubmissionIssue) bool {
	return slices.ContainsFunc(issues, func(issue ResultSubmissionIssue) bool {
		return slices.ContainsFunc(repairRules, func(rule repairRule) bool { return rule.atomic && rule.code == issue.Code })
	})
}

func derivedReplace(pointer string, value any) (resultCandidateEdit, bool) {
	data, err := json.Marshal(value, json.Deterministic(true))
	if err != nil {
		return resultCandidateEdit{}, false
	}
	return resultCandidateEdit{Operation: "replace", Path: pointer, Value: jsontext.Value(data)}, true
}

func (s *repairState) condensable(issue ResultSubmissionIssue) (string, int, bool) {
	value, err := resolveJSONPointer(s.document, issue.Pointer)
	text, ok := value.(string)
	if err != nil || !ok {
		return "", 0, false
	}
	limit, ok := condensationLimit(s.compiled, text, issue, candidateSchemaAtPath(s.schema, issue.Pointer, true))
	return text, limit, ok
}

func applyRemoveNull(s *repairState, _ ResultSubmissionIssue, edit resultCandidateEdit) (*resultCondensation, error) {
	if edit.From != "" || len(edit.Value) != 0 {
		return nil, fmt.Errorf("remove cannot specify from or value")
	}
	if candidateSchemaAt(s.schema, edit.Path) != nil {
		return nil, fmt.Errorf("remove cannot delete a declared schema property")
	}
	parent, key, err := candidateObjectParent(s.document, edit.Path)
	if err != nil {
		return nil, err
	}
	v, exists := parent[key]
	if !exists || v != nil {
		return nil, fmt.Errorf("remove only withdraws an undeclared property whose value is null; a value moves unchanged to a declared field of the same name")
	}
	delete(parent, key)
	return nil, nil
}

func applyCondensation(s *repairState, issue ResultSubmissionIssue, edit resultCandidateEdit) (*resultCondensation, error) {
	original, limit, _ := s.condensable(issue)
	return condenseCandidateField(s.document, edit, original, limit)
}

// A trim is the only length edit when wording may not change. When it cannot
// fit, stop for review instead of asking for an impossible edit.
func guideTrim(_ *repairState, issue ResultSubmissionIssue, node map[string]any, value any) (string, bool, error) {
	text, ok := value.(string)
	if !ok {
		return "", false, fmt.Errorf("candidate_requires_review: %s has a length limit but is not a string", issue.Pointer)
	}
	if _, ok := trimmedLengthRepair(text, issue, node); !ok {
		return "", false, fmt.Errorf("candidate_requires_review: %s cannot satisfy its length limits by trimming surrounding whitespace; the original claim cannot be shortened without review", issue.Pointer)
	}
	data, err := json.Marshal(value, json.Deterministic(true))
	if err != nil {
		return "", false, err
	}
	return fmt.Sprintf("\n%s: Only remove whitespace at the beginning and end of this string. Do not rewrite or truncate any content. If the trimmed value still exceeds the limit, there is no safe automatic edit. Original value:\n%s\n", issue.Pointer, fenceUntrusted("json", string(data))), true, nil
}

func deriveTrim(s *repairState, issue ResultSubmissionIssue) (resultCandidateEdit, bool) {
	value, err := resolveJSONPointer(s.document, issue.Pointer)
	text, ok := value.(string)
	if err != nil || !ok {
		return resultCandidateEdit{}, false
	}
	trimmed, ok := trimmedLengthRepair(text, issue, candidateSchemaAtPath(s.schema, issue.Pointer, true))
	if !ok {
		return resultCandidateEdit{}, false
	}
	return derivedReplace(issue.Pointer, trimmed)
}

func guideCitation(s *repairState, issue ResultSubmissionIssue, _ map[string]any, _ any) (string, bool, error) {
	text, err := candidateCitationPrompt(s.document, issue)
	return text, err == nil, err
}

func applyObservedKey(s *repairState, issue ResultSubmissionIssue, edit resultCandidateEdit) (*resultCondensation, error) {
	return nil, s.coordinator.correctUnknownEvidence(s.ctx, s.item, s.compiled, s.document, issue, edit)
}

func applyTaggedItem(s *repairState, issue ResultSubmissionIssue, edit resultCandidateEdit) (*resultCondensation, error) {
	parent, key, err := candidateObjectParent(s.document, issue.Pointer)
	if err != nil {
		return nil, err
	}
	current, array := parent[key].([]any)
	proposed, err := decodeResultContractJSON(edit.Value)
	row, ok := proposed.(map[string]any)
	if !array || err != nil || !ok || row[issue.Expected[0]] != issue.Expected[1] {
		return nil, fmt.Errorf("add must supply the missing item with its required tag")
	}
	parent[key] = append(current, row)
	return nil, nil
}

func applyArrayConflict(s *repairState, issue ResultSubmissionIssue, edit resultCandidateEdit) (*resultCondensation, error) {
	return nil, repairArrayConflict(s.document, edit, issue, s.schema)
}

// Text that is not valid JSON where an object is required cannot be rebuilt
// by edits. An object where an array is required only needs its container.
func guideWrapper(_ *repairState, issue ResultSubmissionIssue, node map[string]any, value any) (string, bool, error) {
	wrapped := candidateArrayWrapper(issue, node, value)
	if wrapped == nil {
		return "", false, nil
	}
	example, err := json.Marshal(map[string]any{"edits": []any{map[string]any{"operation": "replace", "path": issue.Pointer, "value": wrapped}}}, json.Deterministic(true))
	if err != nil {
		return "", false, err
	}
	return fmt.Sprintf("\nWrap this object unchanged in a one-element array. Include this edit with any other required corrections. Example (untrusted data):\n%s\n", fenceUntrusted("json", string(example))), true, nil
}

func (s *repairState) wrapper(issue ResultSubmissionIssue) (map[string]any, string, []any) {
	parent, key, err := candidateObjectParent(s.document, issue.Pointer)
	if err != nil {
		return nil, "", nil
	}
	return parent, key, candidateArrayWrapper(issue, candidateSchemaAt(s.schema, issue.Pointer), parent[key])
}

func applyWrapper(s *repairState, issue ResultSubmissionIssue, edit resultCandidateEdit) (*resultCondensation, error) {
	parent, key, wrapped := s.wrapper(issue)
	proposed, err := decodeResultContractJSON(edit.Value)
	if wrapped == nil || err != nil || !reflect.DeepEqual(proposed, wrapped) {
		return nil, fmt.Errorf("pinned type repair must wrap the unchanged object in a single-element array")
	}
	parent[key] = wrapped
	return nil, nil
}

func deriveWrapper(s *repairState, issue ResultSubmissionIssue) (resultCandidateEdit, bool) {
	_, _, wrapped := s.wrapper(issue)
	if wrapped == nil {
		return resultCandidateEdit{}, false
	}
	return derivedReplace(issue.Pointer, wrapped)
}

// The runtime never reports a clean success on its own. A projection to
// success would erase the doubt its author stated, so that stays with the
// author.
func deriveProjectedStatus(_ *repairState, issue ResultSubmissionIssue) (resultCandidateEdit, bool) {
	if len(issue.Expected) != 1 || issue.Expected[0] == TaskResultStatusSuccess {
		return resultCandidateEdit{}, false
	}
	return derivedReplace(issue.Pointer, issue.Expected[0])
}

func applyProjectedStatus(s *repairState, issue ResultSubmissionIssue, edit resultCandidateEdit) (*resultCondensation, error) {
	var status string
	if len(issue.Expected) != 1 || json.Unmarshal(edit.Value, &status) != nil || status != issue.Expected[0] {
		return nil, fmt.Errorf("status must match the declared items projection")
	}
	s.document["status"] = status
	return nil, nil
}

// applyScalar fills a missing property, or for schemas that did not opt in
// replaces a scalar of the wrong type or enum. It never replaces a container.
func applyScalar(s *repairState, _ ResultSubmissionIssue, edit resultCandidateEdit) (*resultCondensation, error) {
	parent, key, err := candidateObjectParent(s.document, edit.Path)
	if err != nil {
		return nil, err
	}
	_, present := parent[key]
	if len(edit.Value) == 0 || present != (edit.Operation == "replace") {
		return nil, fmt.Errorf("edit is outside the rejected fields")
	}
	if _, ok := parent[key].(map[string]any); ok {
		return nil, fmt.Errorf("cannot replace an object")
	}
	if _, ok := parent[key].([]any); ok {
		return nil, fmt.Errorf("cannot replace an array")
	}
	if candidateSchemaAt(s.schema, edit.Path) == nil {
		return nil, fmt.Errorf("destination is not a declared model field")
	}
	v, err := decodeResultContractJSON(edit.Value)
	if err != nil {
		return nil, err
	}
	parent[key] = v
	return nil, nil
}
