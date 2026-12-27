package team

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strings"

	"charm.land/fantasy"
)

const (
	nonObjectRuntimePayload         = "structured payload must be an object to verify its runtime input bindings"
	unparseableStringRuntimePayload = "structured_payload was received as a string and cannot be parsed as a JSON object to verify its runtime input bindings"
)

func nonObjectRuntimePayloadError(payload []byte) error {
	trimmed := bytes.TrimSpace(payload)
	if jsontext.Value(trimmed).Kind() == '"' {
		if len(trimmed) > resultCandidateMaxBytes {
			return errors.New(unparseableStringRuntimePayload)
		}
		var body string
		if json.Unmarshal(trimmed, &body) != nil {
			return errors.New(unparseableStringRuntimePayload)
		}
		decoded, err := decodeUniqueJSON([]byte(body))
		if err != nil {
			return errors.New(unparseableStringRuntimePayload)
		}
		if _, ok := decoded.(map[string]any); !ok {
			return errors.New(unparseableStringRuntimePayload)
		}
	}
	return errors.New(nonObjectRuntimePayload)
}

func runtimeInputPointer(compiled *CompiledResultContract, pointer string) bool {
	if compiled == nil {
		return false
	}
	for _, spec := range compiled.runtimeInputs {
		if spec.Target == pointer || strings.HasPrefix(spec.Target, pointer+"/") {
			return true
		}
	}
	return false
}

func runtimeOwnedPointer(compiled *CompiledResultContract, pointer string) bool {
	if runtimeInputPointer(compiled, pointer) {
		return true
	}
	if compiled != nil && compiled.evidenceKeys != nil {
		for _, target := range compiled.evidenceKeys.Pointers {
			if target == pointer || strings.HasPrefix(target, pointer+"/") {
				return true
			}
		}
	}
	return false
}

func runtimeOwnedPayloadField(compiled *CompiledResultContract, name string) bool {
	return runtimeOwnedPointer(compiled, "/"+escapeJSONPointerToken(name))
}

func truncatedPayloadEnvelopeSafe(compiled *CompiledResultContract, raw string) bool {
	if compiled == nil || len(compiled.runtimeInputs) == 0 {
		return true
	}
	if !jsontext.Value(raw).IsValid() {
		return false
	}
	fields, incomplete := scanSourceMembers(raw)
	if incomplete {
		return false
	}
	for _, field := range fields {
		switch field.name {
		case "status", "summary", "structured_payload":
			continue
		}
		if runtimeOwnedPayloadField(compiled, field.name) {
			return false
		}
		var tail string
		if json.Unmarshal(field.raw, &tail) != nil {
			continue
		}
		name, _ := json.Marshal(field.name)
		decoder := jsontext.NewDecoder(strings.NewReader("{" + string(name) + ":" + tail))
		var keys []string
		for {
			tok, err := decoder.ReadToken()
			if err != nil {
				if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
					break
				}
				return false
			}
			depth := decoder.StackDepth()
			if depth == 0 || tok.Kind() != '"' {
				continue
			}
			kind, n := decoder.StackIndex(depth)
			if kind != '{' || n%2 == 0 {
				continue
			}
			for len(keys) < depth {
				keys = append(keys, "")
			}
			keys = keys[:depth]
			keys[depth-1] = escapeJSONPointerToken(tok.String())
			if runtimeOwnedPointer(compiled, "/"+strings.Join(keys, "/")) {
				return false
			}
		}
	}
	return true
}

func standaloneRuntimePayload(compiled *CompiledResultContract) bool {
	return compiled != nil && len(compiled.runtimeInputs) > 0 && compiled.evidenceInputs == nil && compiled.evidenceReferences == nil &&
		compiled.worksetInputs == nil && compiled.worksetPaths == nil && compiled.claimsProjection == nil && len(compiled.fixedCollections) == 0 && compiled.toolEvidence == nil
}

// A truncated string has no authoritative object. Only classify it as a
// format error if every token up to EOF is readable, and none of the fields
// could carry an independent source claim. Never use this prefix as a result.
func truncatedPayloadObject(compiled *CompiledResultContract, payload []byte) bool {
	if !standaloneRuntimePayload(compiled) {
		return false
	}
	var body string
	if len(payload) > resultCandidateMaxBytes || json.Unmarshal(payload, &body) != nil {
		return false
	}
	decoder := jsontext.NewDecoder(strings.NewReader(body))
	if tok, err := decoder.ReadToken(); err != nil || tok.Kind() != '{' {
		return false
	}
	for {
		tok, err := decoder.ReadToken()
		if err != nil {
			return errors.Is(err, io.ErrUnexpectedEOF)
		}
		if decoder.StackDepth() == 0 {
			return false
		}
		if decoder.StackDepth() != 1 || tok.Kind() != '"' {
			continue
		}
		_, n := decoder.StackIndex(1)
		if n%2 == 0 {
			continue
		}
		if runtimeOwnedPayloadField(compiled, tok.String()) {
			return false
		}
	}
}

// Only inspect a standalone string in a complete envelope. A document
// containing source claims must go through ordinary source authentication.
func payloadFramingError(compiled *CompiledResultContract, raw string) error {
	if !standaloneRuntimePayload(compiled) || len(raw) > resultCandidateMaxBytes {
		return nil
	}
	var fields map[string]jsontext.Value
	if json.Unmarshal([]byte(raw), &fields) != nil || len(fields) != 3 || fields["status"] == nil || fields["summary"] == nil {
		return nil
	}
	var body string
	if fields["structured_payload"].Kind() != '"' || json.Unmarshal(fields["structured_payload"], &body) != nil {
		return nil
	}
	decoder := jsontext.NewDecoder(strings.NewReader(body))
	if tok, err := decoder.ReadToken(); err != nil || tok.Kind() != '{' {
		return nil
	}
	for {
		_, err := decoder.ReadToken()
		depth := decoder.StackDepth()
		if err == nil && depth != 0 {
			continue
		}
		tail := strings.TrimLeft(body[decoder.InputOffset():], " \t\r\n")
		problem := "trailing data"
		if err != nil {
			kind, n := decoder.StackIndex(depth)
			if kind != '{' || n == 0 || n%2 != 0 || !strings.HasPrefix(tail, `"`) {
				return nil
			}
			problem = "missing separator"
		}
		if tail == "" || tail[0] == '{' || tail[0] == '[' || !payloadSourceFree(compiled, body) {
			return nil
		}
		return fmt.Errorf("structured_payload received as a string: %s at byte %d. Resubmit one complete JSON object, preserving all findings and evidence", problem, len(body)-len(tail)+1)
	}
}

// Scan quoted names on both sides of the syntax fault, including escaped
// keys. Never reconstruct or admit a prefix. An empty evidence array has
// no selectors, but even an empty runtime-owned field is an override.
func payloadSourceFree(compiled *CompiledResultContract, body string) bool {
	for {
		start := strings.IndexByte(body, '"')
		if start < 0 {
			return true
		}
		body = body[start:]
		d := jsontext.NewDecoder(strings.NewReader(body))
		name, err := d.ReadToken()
		if err != nil {
			return false
		}
		body = strings.TrimLeft(body[d.InputOffset():], " \t\r\n")
		if !runtimeOwnedPayloadField(compiled, name.String()) {
			continue
		}
		if runtimeInputPointer(compiled, "/"+escapeJSONPointerToken(name.String())) {
			return false
		}
		value, ok := strings.CutPrefix(body, ":")
		if !ok || !strings.HasPrefix(strings.TrimSpace(value), "[]") {
			return false
		}
	}
}

// Some function calls split an unfinished string and its following member
// across two envelope arguments. Restore only the missing JSON delimiters.
// Validate sources on the stitched payload before classifying schema issues.
func (t *submitResultTool) joinedPayloadArguments(ctx context.Context, raw string, compiled *CompiledResultContract) (string, error) {
	if len(raw) > resultCandidateMaxBytes || !jsontext.Value(raw).IsValid() {
		return "", nil
	}
	fields := readableSourceMembers(raw)
	if len(fields) != 4 {
		return "", nil
	}
	var head, tail string
	envelope := make(map[string]jsontext.Value)
	member := ""
	for _, field := range fields {
		switch field.name {
		case "status", "summary":
			envelope[field.name] = field.raw
		case "structured_payload":
			if !truncatedPayloadObject(compiled, field.raw) || json.Unmarshal(field.raw, &head) != nil {
				return "", nil
			}
		default:
			if member != "" || json.Unmarshal(field.raw, &tail) != nil {
				return "", nil
			}
			member = field.name
		}
	}
	if len(envelope) != 2 || member == "" || head == "" || tail == "" {
		return "", nil
	}
	// Never reinterpret a reserved envelope claim as a payload field.
	info := t.fullInfo()
	for key := range info.Parameters {
		if strings.EqualFold(key, member) {
			return "", nil
		}
	}
	schema, _ := info.Parameters["structured_payload"].(map[string]any)
	properties, _ := schema["properties"].(map[string]any)
	if properties[member] == nil && !runtimeOwnedPayloadField(compiled, member) {
		return "", nil
	}
	name, _ := json.Marshal(member)
	object := head + "\"," + string(name) + ":" + tail
	var payload map[string]jsontext.Value
	if json.Unmarshal([]byte(object), &payload) != nil || payload[member] == nil {
		return "", nil
	}
	doc, err := decodeUniqueJSON([]byte(object))
	if err != nil {
		return "", nil
	}
	for _, spec := range compiled.runtimeInputs {
		if _, err := resolveJSONPointer(doc, spec.Target); err == nil {
			return "", rejectLocalResult(RepairFailureSource, errors.New(nonObjectRuntimePayload))
		}
	}
	envelope["structured_payload"] = jsontext.Value(object)
	data, err := json.Marshal(envelope, json.Deterministic(true))
	if err != nil || len(data) > resultCandidateMaxBytes {
		return "", nil
	}
	if t.coordinator != nil {
		if err := t.coordinator.validateReadablePayloadSources(ctx, t.todoID, compiled, string(data), true); err != nil && localResultRejectionReason(err) != RepairFailureInvalidSchema {
			return "", err
		}
	}
	issues, truncated, err := t.candidateIssues(ctx, string(data))
	if err != nil || truncated || len(issues) > 0 {
		return "", nil
	}
	return string(data), nil
}

func (t *submitResultTool) prepareSplitPayloadCall(ctx context.Context, call fantasy.ToolCall) (context.Context, fantasy.ToolCall, *fantasy.ToolResponse) {
	if t.coordinator == nil || !strings.Contains(call.Input, "structured_payload") {
		return ctx, call, nil
	}
	ref, compiled, err := t.coordinator.boundResultContract(t.todoID)
	if err != nil || ref == nil || ref.Normalizer != "" || compiled == nil || len(compiled.runtimeInputs) == 0 {
		return ctx, call, nil
	}
	joined, joinErr := t.joinedPayloadArguments(ctx, call.Input, compiled)
	// An invalid string contains no candidate object to edit. Only a
	// standalone submission can request a fresh result. Check receipts and
	// independent sources below before returning the framing diagnostic.
	framingErr := payloadFramingError(compiled, call.Input)
	if joinErr != nil || joined != "" || framingErr != nil {
		workspace := ""
		if t.coordinator.session != nil {
			workspace = t.coordinator.session.Workspace
		}
		if err := t.coordinator.validateSubmissionSourceEnvelope(ctx, t.todoID, workspace, call.Input, nil, compiled); err != nil {
			resp := sourceSubmissionFailure(err)
			return ctx, call, &resp
		}
		if err := t.coordinator.validateIndependentSubmissionSources(ctx, t.todoID, compiled, submissionSourceOmissions(compiled, call.Input, true)); err != nil {
			resp := sourceSubmissionFailure(err)
			return ctx, call, &resp
		}
	}
	if framingErr != nil {
		resp := submissionFailureResponse(RepairFailureInvalidSchema, framingErr.Error())
		resp.StopTurn = true
		return ctx, call, &resp
	}
	if joinErr != nil {
		resp := submissionRejectionResponse(joinErr)
		return ctx, call, &resp
	}
	if joined != "" {
		call.Input = joined
		ctx = context.WithValue(ctx, originalSubmitResultInputKey{}, joined)
	}
	return ctx, call, nil
}

func splitSubmissionTarget(item *TodoItem) bool {
	if item == nil || item.ExecutionReceipt == nil || item.ResultContract == nil || !item.ResultContract.RequireStructured || item.ResultContract.Normalizer != "" ||
		!item.Execution.SubmitAfterRequiredReads || item.SideEffect != SideEffectNone || item.ResultCandidate != nil || item.TypedResult != nil || item.FailureEvent == nil {
		return false
	}
	r := item.ExecutionReceipt
	p := r.RepairProvenance
	return r.ResultCollection == nil && validArtifactID(r.TranscriptRef) && r.WorkSubmissionFailure == RepairFailureSource &&
		p != nil && !p.Attempted && !p.Success && p.FailureReason == RepairFailureSource && p.Error == nonObjectRuntimePayload &&
		p.SubmissionReceiptID != "" && item.FailureEvent.ReceiptID == p.SubmissionReceiptID && p.RepairAttempts == 0 && len(p.History) == 0 && len(p.OperatorGrants) == 0
}

// Authenticate the original call, not the operator-visible diagnostic. This
// grant cannot invoke a model or substitute new claims for the sealed ones.
func (c *Coordinator) splitSubmissionArguments(ctx context.Context, item *TodoItem) (string, error) {
	r := item.ExecutionReceipt
	transcript, err := c.restoreProtocolRepairToolEvidence(ctx, item)
	if err != nil {
		return "", err
	}
	if _, _, err = c.protocolRepairObservations(ctx, item.ID, transcript, nil); err != nil {
		return "", err
	}
	steps := protocolRepairTranscriptSteps(transcript)
	failure := submissionFailureDetails(steps)
	raw, diagnostic := lastRejectedSubmitResult(steps)
	// Require one matched pair. A later result or reused call ID must
	// never lend its receipt to a different set of arguments.
	calls, results := 0, 0
	for _, record := range transcript.evidenceRecords() {
		if record.Tool != submitResultToolName {
			continue
		}
		switch record.Event {
		case "tool_call":
			calls++
		case "tool_result":
			results++
		}
	}
	if calls != 1 || results != 1 || failure.Reason != RepairFailureSource || diagnostic != nonObjectRuntimePayload || failure.receiptID(item.ID, r.Attempt, 0) != r.RepairProvenance.SubmissionReceiptID {
		return "", errResultCollectionStale
	}
	// Historical transcripts seal the sanitized input, with no digest of
	// the original. A literal marker is indistinguishable from a replaced
	// claim. Refuse both generic and named secret markers before granting
	// or replaying a local repair.
	if strings.Contains(raw, "[REDACTED]") || strings.Contains(raw, "[REDACTED:") {
		return "", errResultCandidateRedaction
	}
	_, compiled, err := c.boundResultContract(item.ID)
	if err != nil {
		return "", err
	}
	tool := submitResultTool{coordinator: c, todoID: item.ID}
	joined, err := tool.joinedPayloadArguments(ctx, raw, compiled)
	if err != nil {
		return "", err
	}
	if joined == "" {
		return "", fmt.Errorf("cannot restore a unique schema-valid payload from the rejected arguments")
	}
	if err := c.validateSubmissionSourceEnvelope(ctx, item.ID, c.session.Workspace, raw, nil, compiled); err != nil {
		return "", err
	}
	if err := c.validateIndependentResultSources(ctx, item.ID, compiled, resultSourceOmissions{}); err != nil {
		return "", err
	}
	if err := c.validateReadablePayloadSources(ctx, item.ID, compiled, joined, true); err != nil {
		return "", err
	}
	return joined, nil
}

func pendingSplitSubmission(item *TodoItem) bool {
	r := item.ExecutionReceipt
	if r == nil || r.RepairProvenance == nil || item.ResultCandidate != nil {
		return false
	}
	p := r.RepairProvenance
	return !p.Attempted && p.FailureReason == RepairFailureInvalidSchema && len(p.OperatorGrants) == 1 && p.OperatorGrants[0].SplitPayloadSHA256 != "" && p.OperatorGrants[0].AdditionalAttempts == 0
}

func (c *Coordinator) resumeSplitSubmission(ctx context.Context, task TaskDef, item *TodoItem) (string, error) {
	raw, err := c.splitSubmissionArguments(ctx, item)
	if err != nil {
		return "", err
	}
	grant := item.ExecutionReceipt.RepairProvenance.OperatorGrants[0]
	if grant.SplitPayloadSHA256 != sha256HexBytes([]byte(raw)) || grant.TranscriptRef != item.ExecutionReceipt.TranscriptRef || grant.BranchID != c.activeBranchID() {
		return "", errResultCollectionStale
	}
	c.setCurrentTaskAttempt(item.ID, item.ExecutionReceipt.Attempt)
	identity, ok := c.activeTaskResultOccurrence(item.ID)
	if !ok {
		return "", errTaskResultStale
	}
	ctx = withSubmitResultRuntimeIdentity(ctx, identity)
	if _, err = c.saveResultCandidate(ctx, item.ID, raw, nil, false, nil); err != nil {
		return "", err
	}
	return c.resumePreparedResultCandidate(ctx, task, c.todoItemByID(item.ID))
}
