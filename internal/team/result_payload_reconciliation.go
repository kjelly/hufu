package team

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/kjelly/hufu/internal/tools"
)

// ResultPayloadPublicSource names an operator-attested public source symbol
// within an artifact delivered to the original work attempt.
type ResultPayloadPublicSource struct {
	ArtifactID string                  `json:"artifact_id"`
	Range      tools.ArtifactByteRange `json:"range"`
}

type ResultPayloadReconciliation struct {
	Version           int                       `json:"version"`
	TaskID            string                    `json:"task_id"`
	Attempt           int                       `json:"attempt"`
	RunID             string                    `json:"run_id"`
	BranchID          string                    `json:"branch_id"`
	JournalHeadID     string                    `json:"journal_head_id"`
	JournalHeadSHA256 string                    `json:"journal_head_sha256"`
	AcceptedEventID   string                    `json:"accepted_event_id"`
	CompletionEventID string                    `json:"completion_event_id"`
	ReceiptSHA256     string                    `json:"receipt_sha256"`
	AcceptedSHA256    string                    `json:"accepted_sha256"`
	ProjectedSHA256   string                    `json:"projected_sha256"`
	PublicSource      ResultPayloadPublicSource `json:"public_source"`
	SymbolSHA256      string                    `json:"symbol_sha256"`
	Paths             []string                  `json:"paths"`
	PlanSHA256        string                    `json:"plan_sha256"`
}

type payloadReconciliationEvents struct {
	accepted, completed RunEvent
}

func (history *payloadReconciliationEvents) observe(event RunEvent) {
	switch EventType(event.Type) {
	case EventTaskResultCollectionCheckpointed:
		// Only a committed result has a typed result and an accepted artifact.
		if payload, err := decodeResultCollectionEvent(event); err == nil && payload.Result != nil {
			history.accepted = event
		}
	case EventTaskCompleted:
		history.completed = event
	}
}

func (plan ResultPayloadReconciliation) fingerprint() (string, error) {
	plan.PlanSHA256 = ""
	return collectionDigest(plan)
}

func decodeResultPayloadReconciliation(event RunEvent) (*ResultPayloadReconciliation, error) {
	var plan ResultPayloadReconciliation
	if err := json.Unmarshal(event.Payload, &plan, json.RejectUnknownMembers(true)); err != nil {
		return nil, err
	}
	digest, err := plan.fingerprint()
	if err != nil || plan.Version != 1 || plan.TaskID == "" || plan.TaskID != event.TaskID || plan.Attempt != event.Attempt || plan.Attempt <= 0 ||
		plan.BranchID == "" || plan.BranchID != event.BranchID || plan.RunID != event.RunID || event.Actor != "operator" ||
		plan.JournalHeadID == "" || !validCollectionDigest(plan.JournalHeadSHA256) ||
		event.PreviousID != "" && (plan.JournalHeadID != event.PreviousID || plan.JournalHeadSHA256 != event.PreviousHash) ||
		plan.AcceptedEventID == "" || plan.CompletionEventID == "" || plan.AcceptedEventID == plan.CompletionEventID ||
		!validArtifactID(plan.PublicSource.ArtifactID) || !validPublicSourceRange(plan.PublicSource.Range) || !validCollectionDigest(plan.SymbolSHA256) ||
		!validCollectionDigest(plan.ReceiptSHA256) || !validCollectionDigest(plan.AcceptedSHA256) || !validCollectionDigest(plan.ProjectedSHA256) ||
		plan.AcceptedSHA256 == plan.ProjectedSHA256 || !validArrayRestorationPointers(plan.Paths) ||
		digest != plan.PlanSHA256 || event.IdempotencyKey != "reconcile-result-payload:"+digest {
		return nil, fmt.Errorf("invalid accepted result payload reconciliation")
	}
	return &plan, nil
}

func validPublicSourceRange(value tools.ArtifactByteRange) bool {
	return value.Start >= 0 && value.End > value.Start && value.End-value.Start <= 128
}

func publicSymbolByte(value byte) bool {
	return value == '_' || value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z' || value >= '0' && value <= '9'
}

func validPublicSymbol(value string) bool {
	if len(value) < 8 || len(value) > 128 || value[0] >= '0' && value[0] <= '9' {
		return false
	}
	for i := range len(value) {
		if !publicSymbolByte(value[i]) {
			return false
		}
	}
	return true
}

func reconciledPayloadDifference(accepted, projected []byte) (string, []string, error) {
	before, err := decodeUniqueJSON(accepted)
	if err != nil {
		return "", nil, err
	}
	after, err := decodeUniqueJSON(projected)
	if err != nil {
		return "", nil, err
	}
	var difference payloadRedactionDifference
	if !difference.compare(before, after, "") || difference.symbol == "" {
		return "", nil, fmt.Errorf("projected payload differs beyond the attested symbol redaction")
	}
	slices.Sort(difference.paths)
	return difference.symbol, difference.paths, nil
}

type payloadRedactionDifference struct {
	symbol string
	paths  []string
}

func (difference *payloadRedactionDifference) compare(before, after any, path string) bool {
	if reflect.DeepEqual(before, after) {
		return true
	}
	switch before := before.(type) {
	case map[string]any:
		other, ok := after.(map[string]any)
		if !ok || len(before) != len(other) {
			return false
		}
		for key, value := range before {
			candidate, present := other[key]
			if !present || !difference.compare(value, candidate, path+"/"+escapeJSONPointerToken(key)) {
				return false
			}
		}
	case []any:
		other, ok := after.([]any)
		if !ok || len(before) != len(other) {
			return false
		}
		for i := range before {
			if !difference.compare(before[i], other[i], path+"/"+strconv.Itoa(i)) {
				return false
			}
		}
	case string:
		other, ok := after.(string)
		return ok && difference.compareText(before, other, path)
	default:
		return false
	}
	return true
}

func (difference *payloadRedactionDifference) compareText(before, after, path string) bool {
	const marker = "[REDACTED]"
	if path == "" || len(difference.paths) >= maxResultIssues || strings.Contains(before, marker) || strings.Count(after, marker) != 1 {
		return false
	}
	left, right, _ := strings.Cut(after, marker)
	if len(before) <= len(left)+len(right) || !strings.HasPrefix(before, left) || !strings.HasSuffix(before, right) {
		return false
	}
	symbol := before[len(left) : len(before)-len(right)]
	if !validPublicSymbol(symbol) || difference.symbol != "" && difference.symbol != symbol ||
		len(left) > 0 && publicSymbolByte(left[len(left)-1]) || len(right) > 0 && publicSymbolByte(right[0]) {
		return false
	}
	difference.symbol = symbol
	difference.paths = append(difference.paths, path)
	return true
}

func payloadPublicSourceArtifact(binding *WorksetBinding, source ResultPayloadPublicSource) (ArtifactRef, bool) {
	if binding == nil || !validPublicSourceRange(source.Range) {
		return ArtifactRef{}, false
	}
	for _, ref := range binding.Inputs {
		if ref.ID != source.ArtifactID {
			continue
		}
		for _, read := range binding.RequiredReads {
			if read.ArtifactID == ref.ID && read.SHA256 == ref.SHA256 && read.ByteSize == ref.ByteSize && source.Range.End <= ref.ByteSize &&
				slices.ContainsFunc(read.Ranges, func(r tools.ArtifactByteRange) bool {
					return r.Start <= source.Range.Start && source.Range.End <= r.End
				}) {
				return ref, true
			}
		}
	}
	return ArtifactRef{}, false
}

func acceptedPayloadReconciliationCandidate(item *TodoItem, history payloadReconciliationEvents, source ResultPayloadPublicSource) (*ResultPayloadReconciliation, *TaskResult, string, error) {
	cp := currentResultCollection(item)
	if err := validatePayloadReconciliationHistory(item, cp, history); err != nil {
		return nil, nil, "", err
	}
	if _, ok := payloadPublicSourceArtifact(item.WorksetBinding, source); !ok {
		return nil, nil, "", fmt.Errorf("attested public range is outside the original required artifact reads")
	}
	original, err := decodeResultCollectionEvent(history.accepted)
	if err != nil || original.Result == nil {
		return nil, nil, "", errResultCollectionStale
	}
	checkpointHash, err := collectionDigest(cp)
	oldHash, oldErr := collectionDigest(original.Receipt.ResultCollection)
	if err != nil || oldErr != nil || checkpointHash != oldHash {
		return nil, nil, "", errResultCollectionStale
	}
	var completion struct {
		Result  *TaskResult       `json:"typed_result"`
		Receipt *ExecutionReceipt `json:"execution_receipt"`
	}
	if err := json.Unmarshal(history.completed.Payload, &completion, collectionDurationFormat); err != nil ||
		!sameCanonicalEvidence(completion.Result, item.TypedResult) || !sameCanonicalEvidence(completion.Receipt, item.ExecutionReceipt) {
		return nil, nil, "", errResultCollectionStale
	}
	accepted, projected := original.Result.StructuredPayload, item.TypedResult.StructuredPayload
	if accepted == nil || projected == nil || accepted.Contract.Normalizer != "" || !validNormalizedResultPayload(accepted) ||
		!validNormalizedResultPayload(projected) || !receiptMatchesResultPayload(item.ExecutionReceipt, projected) ||
		sha256HexBytes(accepted.Value) != accepted.SHA256 || !matchingPayloadMetadata(accepted, projected) {
		return nil, nil, "", errResultCollectionStale
	}
	projectedDigest := sha256HexBytes(projected.Value)
	if projectedDigest == accepted.SHA256 {
		return nil, nil, "", fmt.Errorf("accepted result payload is already intact")
	}
	symbol, paths, err := reconciledPayloadDifference(accepted.Value, projected.Value)
	if err != nil {
		return nil, nil, "", err
	}
	receiptHash, err := collectionDigest(item.ExecutionReceipt)
	if err != nil {
		return nil, nil, "", err
	}
	return &ResultPayloadReconciliation{
		Version: 1, TaskID: item.ID, Attempt: cp.Attempt, RunID: cp.SourceRunID, BranchID: cp.BranchID,
		AcceptedEventID: history.accepted.ID, CompletionEventID: history.completed.ID, ReceiptSHA256: receiptHash,
		AcceptedSHA256: accepted.SHA256, ProjectedSHA256: projectedDigest, PublicSource: source, SymbolSHA256: sha256HexBytes([]byte(symbol)), Paths: paths,
	}, original.Result, symbol, nil
}

func validatePayloadReconciliationHistory(item *TodoItem, cp *ResultCollectionCheckpoint, history payloadReconciliationEvents) error {
	if cp == nil || cp.State != ResultCollectionCommitted || cp.ContractUpgrade != nil || cp.LegacySubmission != nil || cp.FanoutLeaf ||
		item.Status != TaskDone || item.SideEffect != SideEffectNone || item.TypedResult == nil || !taskResultStatusIsSuccessful(item.TypedResult.Status) ||
		!isVerifySuccess(item.VerifyResult) || history.completed.Type != string(EventTaskCompleted) || history.accepted.ID == "" || history.completed.ID == "" {
		return errResultCollectionStale
	}
	for _, event := range []RunEvent{history.accepted, history.completed} {
		if event.TaskID != item.ID || event.BranchID != cp.BranchID || event.RunID != cp.SourceRunID ||
			event.Attempt != 0 && event.Attempt != cp.Attempt || event.VerifyHash() != nil {
			return errResultCollectionStale
		}
	}
	return nil
}

func matchingPayloadMetadata(first, second *ResultPayload) bool {
	a, b := *first, *second
	a.Value, b.Value = nil, nil
	return sameCanonicalEvidence(a, b)
}

func restoreReconciledPayload(item *TodoItem, history payloadReconciliationEvents, plan *ResultPayloadReconciliation) error {
	proof, original, _, err := acceptedPayloadReconciliationCandidate(item, history, plan.PublicSource)
	if err != nil {
		return err
	}
	proof.JournalHeadID = plan.JournalHeadID
	proof.JournalHeadSHA256 = plan.JournalHeadSHA256
	proof.PlanSHA256, err = proof.fingerprint()
	if err != nil || proof.PlanSHA256 != plan.PlanSHA256 {
		return errResultCollectionStale
	}
	item.TypedResult.StructuredPayload.Value = bytes.Clone(original.StructuredPayload.Value)
	return nil
}
