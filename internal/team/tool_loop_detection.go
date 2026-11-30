package team

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"charm.land/fantasy"

	"github.com/kjelly/hufu/internal/utils"
)

// lastToolCallEntry tracks the most recent logical tool call for deadloop
// detection. The fingerprint canonicalizes JSON arguments so inconsequential
// key ordering or whitespace cannot evade the circuit breaker.
type lastToolCallEntry struct {
	toolName             string
	inputFingerprint     string
	consecutiveSuccesses int
	results              []ToolLoopResult
}

func (e *lastToolCallEntry) evidence(call fantasy.ToolCallContent, reason string, count, threshold int) *ToolLoopEvidence {
	return &ToolLoopEvidence{
		ToolName: utils.RedactSecrets(e.toolName), ArgumentsFingerprint: toolLoopArgumentsFingerprint(e.inputFingerprint),
		TriggerCallID: utils.RedactSecrets(call.ToolCallID), Reason: reason, Count: count, Threshold: threshold,
		Results: slices.Clone(e.results), ResultsOmitted: count - len(e.results),
	}
}

func (e *lastToolCallEntry) recordResult(result ToolLoopResult) {
	e.results = appendToolLoopResult(e.results, result)
}

func appendToolLoopResult(results []ToolLoopResult, result ToolLoopResult) []ToolLoopResult {
	if len(results) == maxRepeatedSuccessfulToolCalls {
		copy(results, results[1:])
		results = results[:len(results)-1]
	}
	return append(results, result)
}

// Correlate the raw ID while the matching gateway outcome is still recent.
// Only redacted diagnostic values are copied into the receipt.
func toolLoopResult(ctx context.Context, callID, toolName string) ToolLoopResult {
	result := ToolLoopResult{CallID: utils.RedactSecrets(callID), FinishedAt: time.Now().UTC()}
	if toolName == dynamicToolGatewayName {
		if sink, ok := ctx.Value(dynamicToolInvocationReporterKey{}).(dynamicToolInvocationSink); ok {
			invocation := sink.accumulator.latest(callID)
			result.LogicalTool = invocation.LogicalTool
			result.DescriptorSHA256 = invocation.DescriptorSHA256
			result.ReasonCode = invocation.ReasonCode
		}
	}
	return result
}

type toolLoopResults struct {
	count   int
	results []ToolLoopResult
}

func recordProtocolLoopRejection(failures map[string]*toolLoopResults, fingerprint, agentName, callID string) *toolLoopError {
	streak := failures[fingerprint]
	if streak == nil {
		streak = &toolLoopResults{}
		failures[fingerprint] = streak
	}
	streak.count++
	streak.results = appendToolLoopResult(streak.results, ToolLoopResult{
		CallID: utils.RedactSecrets(callID), FinishedAt: time.Now().UTC(),
	})
	if streak.count < maxRepeatedSubmitResultFailures {
		return nil
	}
	loop := newToolLoopError(agentName, submitResultToolName, streak.count)
	loop.evidence = &ToolLoopEvidence{
		ToolName: submitResultToolName, ProtocolFailureFingerprint: fingerprint,
		TriggerCallID: utils.RedactSecrets(callID), Reason: "repeated_protocol_rejection",
		Count: streak.count, Threshold: maxRepeatedSubmitResultFailures,
		Results: slices.Clone(streak.results), ResultsOmitted: streak.count - len(streak.results),
	}
	return loop
}

const (
	maxRepeatedSubmitResultFailures = 3
	maxRepeatedSuccessfulToolCalls  = 3
	maxRepeatedFailedToolCalls      = 2
)

// Keep the key in memory so exported receipts cannot be used to check
// guesses for secrets the redactor did not recognize.
var toolLoopFingerprintKey = sync.OnceValue(rand.Text)

func toolLoopArgumentsFingerprint(canonicalInput string) string {
	mac := hmac.New(sha256.New, []byte(toolLoopFingerprintKey()))
	_, _ = mac.Write([]byte(utils.RedactSecrets(canonicalInput)))
	return hex.EncodeToString(mac.Sum(nil)[:16])
}

func toolCallInputFingerprint(input string) string {
	decoder := json.NewDecoder(strings.NewReader(input))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err == nil {
		var trailing any
		if err := decoder.Decode(&trailing); errors.Is(err, io.EOF) {
			if canonical, err := json.Marshal(value); err == nil {
				return string(canonical)
			}
		}
	}
	return strings.TrimSpace(input)
}

// submitResultFailureFingerprint recognizes deterministic protocol rejections
// emitted by submit_result. The model may vary its JSON between attempts, so
// the error contract—not the raw tool input—is the stable loop identity.
func submitResultFailureFingerprint(toolName, result string) (string, bool) {
	if toolName != submitResultToolName {
		return "", false
	}
	normalized := strings.ToLower(strings.TrimSpace(NormalizeFailureError(result)))
	deterministicPrefixes := []struct {
		prefix   string
		category string
	}{
		{prefix: "invalid submit_result arguments:", category: "invalid_arguments"},
		{prefix: "invalid evidence key:", category: "invalid_evidence_key"},
		{prefix: strings.ToLower(toolSchemaValidationPromptPrefix(submitResultToolName)), category: "invalid_arguments"},
		{prefix: structuredPayloadInvalidCode + ":", category: structuredPayloadInvalidCode},
		{prefix: structuredPayloadMissingCode + ":", category: structuredPayloadMissingCode},
		{prefix: "missing required parameter: structured_payload", category: structuredPayloadMissingCode},
		{prefix: "summary is required", category: "summary_required"},
		{prefix: "status must be success", category: "status_must_be_success"},
		{prefix: "submit_result contract violation:", category: "contract_violation"},
		{prefix: "invalid invariant assessment:", category: "invalid_invariant_assessment"},
		{prefix: "ordinary task must omit invariant_assessments", category: "ordinary_task_invariant_assessments"},
		{prefix: "protocol repair cannot add artifact evidence", category: "repair_artifact_evidence"},
		{prefix: "outputs are runtime-owned", category: "runtime_owned_outputs"},
		{prefix: "raw_output_ref is runtime-owned", category: "runtime_owned_raw_output_ref"},
		{prefix: "artifacts are forbidden by this task's execution contract", category: "forbidden_artifacts"},
		{prefix: "tool argument schema violation:", category: "tool_argument_schema_violation"},
	}
	for _, entry := range deterministicPrefixes {
		if strings.HasPrefix(normalized, entry.prefix) {
			// Only the stable rejection category belongs in the loop identity.
			// Variable invariant IDs, JSON paths, and schema details must not let
			// a model evade the bounded circuit breaker by changing its payload.
			fingerprint := NewFailureFingerprint("", "worker", submitResultToolName, FailureProtocol, entry.category)
			return fingerprint.Digest, true
		}
	}
	return "", false
}
