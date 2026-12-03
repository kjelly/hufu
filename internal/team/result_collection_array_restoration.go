package team

import (
	"bytes"
	"context"
	jsonv1 "encoding/json"
	"encoding/json/v2"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// ResultCollectionArrayRestoration binds an atomic local correction to the
// two responses from the same sealed work. Prepared contains the derived
// claims; the original request and response references remain on the receipt.
type ResultCollectionArrayRestoration struct {
	PredecessorEventID   string              `json:"predecessor_event_id"`
	CorrectionEventID    string              `json:"correction_event_id"`
	ResponseEventID      string              `json:"response_event_id"`
	Pointer              string              `json:"pointer,omitempty"`
	Pointers             []string            `json:"pointers,omitempty"`
	Prepared             ResultCollectionRef `json:"prepared"`
	WorksetBinding       string              `json:"workset_binding,omitempty"`
	WorksetBindingSHA256 string              `json:"workset_binding_sha256,omitempty"`
}

func (p *ResultCollectionArrayRestoration) validPointers(revision int) bool {
	if p.Pointer != "" {
		return len(p.Pointers) == 0 && validateJSONPointer(p.Pointer) == nil
	}
	return revision >= resultRecoveryArraySetRestorationRevision && len(p.Pointers) >= 2 && validArrayRestorationPointers(p.Pointers)
}

func (p *ResultCollectionArrayRestoration) validCheckpoint(a *ResultCollectionRecoveryAssessment) bool {
	if p.WorksetBinding == "" {
		return p.WorksetBindingSHA256 == "" && a.OriginalReason == RepairFailureInvalidSchema && eligibleCollectionArrayRestoration(a.Checkpoint)
	}
	return a.ValidatorRevision >= resultRecoveryWorksetArrayRevision && a.OriginalReason == RepairFailureSource &&
		eligibleCollectionWorksetArrayRestoration(a.Checkpoint) && strings.TrimSpace(p.WorksetBinding) != "" && len(p.WorksetBinding) <= maxWorksetKeyBytes &&
		validCollectionDigest(p.WorksetBindingSHA256) && strings.HasPrefix(p.Pointer, "/structured_payload/")
}

func (p *ResultCollectionArrayRestoration) matchesWorksetBinding(binding *WorksetBinding) bool {
	if p.WorksetBinding == "" {
		return true
	}
	ids, err := resultWorksetInputIDs(&resultWorksetInputsSpec{Binding: p.WorksetBinding}, binding)
	digest, hashErr := collectionDigest(binding)
	return err == nil && len(ids) == 0 && hashErr == nil && digest == p.WorksetBindingSHA256
}

func validArrayRestorationPointers(pointers []string) bool {
	if len(pointers) == 0 || len(pointers) > maxResultIssues || !slices.IsSorted(pointers) {
		return false
	}
	for i, pointer := range pointers {
		if pointer == "" || validateJSONPointer(pointer) != nil || slices.ContainsFunc(pointers[:i], func(other string) bool {
			return resultPointersOverlap(other, pointer)
		}) {
			return false
		}
	}
	return true
}

type localCollectionCommitOnlyKey struct{}

func localCollectionCommitOnly(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	only, _ := ctx.Value(localCollectionCommitOnlyKey{}).(bool)
	return only
}

func (c *Coordinator) activeLocalCollectionCommit(ctx context.Context) bool {
	if localCollectionCommitOnly(ctx) {
		return true
	}
	watchdog := c.invocationWatchdog.Load()
	return watchdog != nil && localCollectionCommitOnly(watchdog.ctx)
}

func (c *Coordinator) withLocalCollectionCommit(ctx context.Context) context.Context {
	if c.ResultRepairRequiresLocalCommit(ctx) {
		return context.WithValue(ctx, localCollectionCommitOnlyKey{}, true)
	}
	return ctx
}

// ResultRepairRequiresLocalCommit lets startup avoid provider probes before a
// local-only repair can be admitted against the canonical journal.
func (c *Coordinator) ResultRepairRequiresLocalCommit(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	taskID, _ := ctx.Value(resultOnlyRepairKey{}).(string)
	model, _ := ctx.Value(resultRepairModelKey{}).(string)
	output, _ := ctx.Value(resultRepairMaxOutputKey{}).(int)
	resume, _ := ctx.Value(sessionResumeKey{}).(bool)
	if !resume || taskID == "" || model != "" || output != 0 || len(selectedAcceptedReferences(ctx)) != 0 {
		return false
	}
	item := c.todoItemByID(taskID)
	cp := currentResultCollection(item)
	if eligibleCollectionArrayRestoration(cp) || HasPendingLocalResultRestoration(item) {
		return true
	}
	if !eligibleCollectionWorksetArrayRestoration(cp) || item.WorksetBinding == nil {
		return false
	}
	ref, compiled, err := c.boundResultContract(taskID)
	if err != nil || ref == nil || ref.Normalizer != "" || compiled == nil || compiled.worksetInputs == nil {
		return false
	}
	ids, err := resultWorksetInputIDs(compiled.worksetInputs, item.WorksetBinding)
	return err == nil && len(ids) == 0
}

// HasPendingLocalResultRestoration classifies an explicit retry as local.
// Authority to use the prepared claims is checked again before execution.
func HasPendingLocalResultRestoration(item *TodoItem) bool {
	return item != nil && isInterruptedStatus(item.Status) && localArrayRestorationGrant(item) != nil
}

func localArrayRestorationGrant(item *TodoItem) *ResultRepairGrant {
	cp := currentResultCollection(item)
	if cp == nil {
		return nil
	}
	for _, grant := range collectionRepairGrants(item.ExecutionReceipt) {
		if grant.Recovery != nil && grant.Recovery.ArrayRestoration != nil && grant.Recovery.Checkpoint != nil && grant.Recovery.Checkpoint.Work == cp.Work {
			return new(grant)
		}
	}
	return nil
}

func (c *Coordinator) validateLocalResultRestoration(ctx context.Context, item *TodoItem, grant *ResultRepairGrant) error {
	cp := currentResultCollection(item)
	if !HasPendingLocalResultRestoration(item) || grant == nil || cp == nil || cp.Prepared == nil || cp.Request == nil || cp.Response == nil ||
		cp.BranchID != c.activeBranchID() || grant.BranchID != cp.BranchID || !localCollectionVerificationAllowed(item) {
		return errResultCollectionStale
	}
	if cp.State != ResultCollectionPrepared && cp.State != ResultCollectionCommitted {
		return errResultCollectionStale
	}
	if err := validateStoredRecoveryGrant(*grant, cp); err != nil {
		return err
	}
	original := grant.Recovery.Checkpoint
	proof := grant.Recovery.ArrayRestoration
	if *cp.Prepared != proof.Prepared || !proof.matchesWorksetBinding(item.WorksetBinding) || !sameCollectionResponse(cp, original) ||
		cp.TurnsUsed != original.TurnsUsed || cp.TurnLimit != original.TurnLimit {
		return errResultCollectionStale
	}
	if proof.WorksetBinding != "" {
		ref, compiled, err := c.boundResultContract(item.ID)
		if err != nil {
			return err
		}
		if ref == nil || ref.Normalizer != "" || compiled == nil || compiled.worksetInputs == nil ||
			compiled.worksetInputs.Binding != proof.WorksetBinding || "/structured_payload"+compiled.worksetInputs.ItemsPointer != proof.Pointer {
			return errResultCollectionStale
		}
		binding, err := c.verifiedResultWorksetBinding(ctx, item.ID)
		if err != nil {
			return fmt.Errorf("verify restored workset array source: %w", err)
		}
		if !proof.matchesWorksetBinding(binding) {
			return errResultCollectionStale
		}
	}
	_, err := c.readCollectionBlob(ctx, cp, "claims", cp.Prepared)
	return err
}

func localCollectionVerificationAllowed(item *TodoItem) bool {
	if item == nil || item.AdversarialVerify > 0 || item.Verify != "" {
		return false
	}
	spec := item.VerifySpec
	return spec == nil || spec.Type != VerifyCommandExit && spec.Command == ""
}

func (c *Coordinator) runLocalCollectionCommit(ctx context.Context, prompt string) (string, error) {
	if ctx.Value(coordinatorMediaInputKey{}) != nil || pendingHistoricalResultRequest(ctx) != nil || c.AwaitingDerivedForkRequest() {
		err := fmt.Errorf("local result restoration requires the existing frozen request and workspace")
		return "", c.finalizePublicInvocationFailureError(err)
	}
	if err := c.prepareInvocationInputs(ctx, prompt); err != nil {
		return "", c.finalizePublicInvocationFailureError(err)
	}
	c.reconcileTaskStatusProjection()
	c.initTaskJournal()
	taskID, _ := ctx.Value(resultOnlyRepairKey{}).(string)
	if _, err := c.ResumeInterruptedTasks(ctx); err != nil {
		return "", c.finalizePublicInvocationFailureError(err)
	}
	if err := context.Cause(ctx); err != nil {
		return "", c.finalizePublicInvocationFailureError(err)
	}
	if item := c.todoItemByID(taskID); item == nil || item.Status != TaskDone {
		return "", c.finalizePublicInvocationFailureError(fmt.Errorf("task %s local result did not complete verification", taskID))
	}
	items := c.taskTracker.TodoList().Items()
	response := fmt.Sprintf("Task %s result restored and verified. Resume the workflow normally for any remaining work and acceptance.", taskID)
	result := EvaluateRunOutcome(RunEvaluationInput{
		UnresolvedTasks: UnresolvedTaskReferences(items), Response: response,
		Stats: SummarizeRunStats(items), Metrics: c.Metrics(), GoalMode: c.GoalMode(),
	})
	c.saveCheckpoint()
	completed := c.requestTerminalResult(ctx, TerminalEntryPartialAck, "local_result_repair", false, &result, nil)
	c.finishCalled.Store(true)
	c.SetCurrentStage("idle")
	return response, runCompletionError(completed)
}

func eligibleCollectionArrayRestoration(cp *ResultCollectionCheckpoint) bool {
	return exhaustedCollectionArrayRestoration(cp) && cp.FailureReason == RepairFailureInvalidSchema && cp.LastRejectedTurn == cp.TurnsUsed
}

func eligibleCollectionWorksetArrayRestoration(cp *ResultCollectionCheckpoint) bool {
	return exhaustedCollectionArrayRestoration(cp) && cp.FailureReason == RepairFailureSource && cp.LastRejectedTurn == 1
}

func exhaustedCollectionArrayRestoration(cp *ResultCollectionCheckpoint) bool {
	return cp != nil && cp.State == ResultCollectionBlocked &&
		cp.TurnsUsed == resultCollectionDefaultTurns && cp.TurnLimit == resultCollectionDefaultTurns &&
		cp.Request != nil && cp.Response != nil && cp.Prepared == nil &&
		cp.ContractUpgrade == nil && cp.LegacySubmission == nil && !cp.FanoutLeaf
}

type arrayRestorationHistory struct {
	predecessor RunEvent
	correction  RunEvent
	response    RunEvent
	previous    *ResultCollectionCheckpoint
}

func sameCollectionRequest(a, b *ResultCollectionCheckpoint) bool {
	return a.Request != nil && b.Request != nil && *a.Request == *b.Request &&
		a.InvocationID == b.InvocationID && a.InvocationRunID == b.InvocationRunID
}

func sameCollectionResponse(a, b *ResultCollectionCheckpoint) bool {
	return sameCollectionRequest(a, b) && a.Response != nil && b.Response != nil && *a.Response == *b.Response
}

func collectionArrayRestorationHistory(events []RunEvent, cp *ResultCollectionCheckpoint) arrayRestorationHistory {
	var history arrayRestorationHistory
	worksetSourceRejection := eligibleCollectionWorksetArrayRestoration(cp)
	if !worksetSourceRejection && !eligibleCollectionArrayRestoration(cp) {
		return history
	}
	binding, err := collectionBindingDigest(cp)
	if err != nil {
		return history
	}
	for _, event := range events {
		if event.Type != string(EventTaskResultCollectionCheckpointed) || event.TaskID != cp.TaskID ||
			event.BranchID != cp.BranchID || event.RunID != cp.InvocationRunID || event.Attempt != cp.Attempt {
			continue
		}
		payload, err := decodeResultCollectionEvent(event)
		if err != nil {
			return arrayRestorationHistory{}
		}
		old := payload.Receipt.ResultCollection
		if old.Work != cp.Work || old.Revision >= cp.Revision {
			continue
		}
		if hash, err := collectionBindingDigest(old); err != nil || hash != binding || old.TurnLimit != cp.TurnLimit {
			return arrayRestorationHistory{}
		}
		switch {
		case old.TurnsUsed == 1 && old.LastRejectedTurn == 1 && old.State == ResultCollectionReceived &&
			old.FailureReason == RepairFailureInvalidSchema && old.Request != nil && old.Response != nil:
			if history.previous != nil {
				return arrayRestorationHistory{}
			}
			history.predecessor, history.previous = event, old
		case old.TurnsUsed == cp.TurnsUsed && old.State == ResultCollectionInFlight && sameCollectionRequest(old, cp):
			if history.previous == nil || history.correction.ID != "" || old.LastRejectedTurn != 1 || old.LastRejectedSHA256 != history.previous.LastRejectedSHA256 {
				return arrayRestorationHistory{}
			}
			history.correction = event
		case old.TurnsUsed == cp.TurnsUsed && old.State == ResultCollectionReceived && sameCollectionResponse(old, cp) && old.LastRejectedTurn == 1:
			if history.correction.ID == "" || history.response.ID != "" || old.LastRejectedSHA256 != history.previous.LastRejectedSHA256 {
				return arrayRestorationHistory{}
			}
			history.response = event
		}
	}
	if history.response.ID == "" || worksetSourceRejection && cp.LastRejectedSHA256 != history.previous.LastRejectedSHA256 {
		return arrayRestorationHistory{}
	}
	return history
}

func (c *Coordinator) collectionArrayRestoration(ctx context.Context, cp *ResultCollectionCheckpoint, current *resultCollectionBlob, workset *resultWorksetInputsSpec) (*ResultCollectionArrayRestoration, []byte, error) {
	if current == nil || current.ResponseIssue != nil ||
		workset == nil && !eligibleCollectionArrayRestoration(cp) ||
		workset != nil && !eligibleCollectionWorksetArrayRestoration(cp) {
		return nil, nil, nil
	}
	events, err := c.dependencyViewLineage(ctx)
	if err != nil {
		return nil, nil, err
	}
	history := collectionArrayRestorationHistory(events, cp)
	if history.previous == nil {
		return nil, nil, nil
	}
	prior, err := c.readCollectionBlobRecord(ctx, history.previous, "response", history.previous.Response)
	if err != nil || prior.ResponseIssue != nil {
		return nil, nil, err
	}
	priorHash, err := collectionRejectionDigest(prior.Data)
	if err != nil || priorHash != history.previous.LastRejectedSHA256 {
		return nil, nil, err
	}
	if workset == nil {
		currentHash, err := collectionRejectionDigest(current.Data)
		if err != nil || currentHash != cp.LastRejectedSHA256 {
			return nil, nil, err
		}
	}
	priorRequest, err := c.collectionRestorationRequest(ctx, history.previous)
	if err != nil {
		return nil, nil, err
	}
	request, err := c.collectionRestorationRequest(ctx, cp)
	schema := request.ClaimsSchema
	if err != nil || len(schema) == 0 || !sameCanonicalEvidence(priorRequest.ClaimsSchema, schema) {
		return nil, nil, err
	}
	if !verifiedArrayRestorationFeedback(request, prior.Data) {
		return nil, nil, nil
	}
	proof := &ResultCollectionArrayRestoration{
		PredecessorEventID: history.predecessor.ID, CorrectionEventID: history.correction.ID, ResponseEventID: history.response.ID,
	}
	var claims []byte
	if workset != nil {
		claims, err = c.deriveCollectionWorksetArray(ctx, cp.TaskID, prior.Data, current.Data, schema, workset, proof)
	} else {
		var pointers []string
		claims, pointers, err = deriveCollectionRequiredArrays(prior.Data, current.Data, schema)
		if len(pointers) == 1 {
			proof.Pointer = pointers[0]
		} else {
			proof.Pointers = pointers
		}
	}
	if err != nil || claims == nil {
		return nil, nil, err
	}
	prepared, limit, err := encodeCollectionBlob(cp, resultCollectionBlob{Kind: "claims", Data: claims})
	if err != nil || len(prepared) > limit {
		return nil, nil, err
	}
	var record resultCollectionBlob
	if err := json.Unmarshal(prepared, &record); err != nil || !bytes.Equal(record.Data, claims) {
		return nil, nil, err
	}
	digest := sha256HexBytes(prepared)
	proof.Prepared = ResultCollectionRef{ArtifactID: "sha256-" + digest, SHA256: digest, Bytes: int64(len(prepared))}
	return proof, claims, nil
}

func (c *Coordinator) collectionRestorationRequest(ctx context.Context, cp *ResultCollectionCheckpoint) (frozenCollectionRequest, error) {
	request, err := c.readCollectionBlob(ctx, cp, "request", cp.Request)
	if err != nil {
		return frozenCollectionRequest{}, err
	}
	return decodeFrozenCollectionRequest(request, cp)
}

// The collector appends one fenced, single-line runtime JSON object. Decode
// its saved structured feedback and bind previous_response to the sealed bytes.
func verifiedArrayRestorationFeedback(request frozenCollectionRequest, prior []byte) bool {
	prompt, fence, ok := strings.CutLast(request.Prompt, "\n")
	if !ok || len(fence) < 3 || strings.Trim(fence, "`") != "" {
		return false
	}
	_, data, ok := strings.CutLast(prompt, fence+"json\n")
	if !ok || strings.Contains(data, "\n") {
		return false
	}
	var context struct {
		Schema   map[string]any            `json:"claims_schema"`
		Previous string                    `json:"previous_response"`
		Feedback *collectionFormatFeedback `json:"format_feedback"`
	}
	if err := json.Unmarshal([]byte(data), &context); err != nil || context.Previous != string(prior) ||
		context.Feedback == nil || context.Feedback.Truncated || context.Feedback.Stage != "" ||
		!sameCanonicalEvidence(context.Schema, request.ClaimsSchema) {
		return false
	}
	issues, truncated, err := resultSubmissionIssuesForSchema(context.Previous, request.ClaimsSchema)
	return err == nil && !truncated && len(issues) > 0 && sameCanonicalEvidence(issues, context.Feedback.Issues)
}

func (c *Coordinator) assessCollectionArrayRestoration(ctx context.Context, a *ResultCollectionRecoveryAssessment, work *resultCollectionWork, compiled *CompiledResultContract, blob *resultCollectionBlob, workset *resultWorksetInputsSpec, check func(string, error) bool) bool {
	cp := a.Checkpoint
	item := c.todoItemByID(cp.TaskID)
	if a.MaxOutputTokens != 0 || localArrayRestorationGrant(item) != nil || !localCollectionVerificationAllowed(item) {
		return false
	}
	proof, claims, err := c.collectionArrayRestoration(ctx, cp, blob, workset)
	if err != nil {
		check("array_restoration", err)
		return false
	}
	if proof == nil {
		return false
	}
	if workset != nil {
		check("workset_array_binding", nil)
	}
	probe, diagnostic, err := c.collectionSourceFieldRepair(ctx, cp, compiled, string(claims))
	if err == nil && diagnostic != "" {
		err = fmt.Errorf("restored claims require source-field recollection")
	}
	if err == nil {
		probe, err = c.resolveResultEvidenceKeys(ctx, cp.TaskID, probe)
		if workset != nil && err == nil {
			check("evidence_keys", nil)
		}
	}
	if err == nil {
		c.validateRecoveryIndependentClaims(ctx, cp, work, compiled, probe, func(code string, failure error) bool {
			if workset != nil {
				check(code, failure)
			}
			if failure != nil {
				err = fmt.Errorf("%s: %w", code, failure)
			}
			return failure == nil
		})
	}
	if err == nil {
		err = c.validateRecoveryCanonicalClaims(ctx, cp, []byte(probe), nil, nil, nil)
	}
	if !check("array_restoration", err) {
		return false
	}
	check("canonical_claims", nil)
	a.ArrayRestoration, a.preparedArrayClaims = proof, claims
	a.Disposition, a.ContinuesWorkflow = RecoveryCommitLocal, false
	return true
}

func deriveCollectionRequiredArrays(previous, latest []byte, schema map[string]any) ([]byte, []string, error) {
	issues, truncated, err := resultSubmissionIssuesForSchema(string(latest), schema)
	if err != nil || truncated || len(issues) == 0 {
		return nil, nil, err
	}
	sites, pointers, outer := arrayRestorationSites(schema, issues)
	if sites == nil {
		return nil, nil, nil
	}
	before, short, err := resultSubmissionIssuesForSchema(string(previous), schema)
	if err != nil || short || len(before) == 0 || slices.ContainsFunc(before, func(issue ResultSubmissionIssue) bool {
		return issue.Pointer == "" || resultPointersOverlap(issue.Pointer, outer)
	}) {
		return nil, nil, err
	}
	prior, err := decodeUniqueJSON(previous)
	if err != nil {
		return nil, nil, err
	}
	current, err := decodeUniqueJSON(latest)
	if err != nil {
		return nil, nil, err
	}
	for _, site := range sites {
		if !site.restore(prior, current) {
			return nil, nil, nil
		}
	}
	oldOuter, _ := resolveJSONPointer(prior, outer)
	newOuter, _ := resolveJSONPointer(current, outer)
	if !sameCanonicalEvidence(oldOuter, newOuter) {
		return nil, nil, nil
	}
	claims, err := validateRestoredArrayClaims(current, schema)
	return claims, pointers, err
}

func (c *Coordinator) deriveCollectionWorksetArray(ctx context.Context, taskID string, previous, latest []byte, schema map[string]any, spec *resultWorksetInputsSpec, proof *ResultCollectionArrayRestoration) ([]byte, error) {
	pointer := "/structured_payload" + spec.ItemsPointer
	claims, err := restoreMissingWorksetArray(previous, latest, schema, pointer)
	if err != nil || claims == nil {
		return nil, err
	}
	binding, err := c.verifiedResultWorksetBinding(ctx, taskID)
	if err != nil {
		return nil, err
	}
	ids, err := resultWorksetInputIDs(spec, binding)
	if err != nil || len(ids) != 0 {
		return nil, err
	}
	digest, err := collectionDigest(binding)
	if err != nil {
		return nil, err
	}
	proof.Pointer, proof.WorksetBinding, proof.WorksetBindingSHA256 = pointer, spec.Binding, digest
	return claims, nil
}

func restoreMissingWorksetArray(previous, latest []byte, schema map[string]any, pointer string) ([]byte, error) {
	parent, field, ok := strings.CutLast(pointer, "/")
	if !ok || parent == "" || field == "" {
		return nil, nil
	}
	field = strings.ReplaceAll(strings.ReplaceAll(field, "~1", "/"), "~0", "~")
	ownerSchema := collectionFeedbackSchemaAt(schema, parent)
	if ownerSchema["type"] != "object" || !requiresRestorableArray(ownerSchema, field) {
		return nil, nil
	}
	issues, truncated, err := resultSubmissionIssuesForSchema(string(latest), schema)
	if err != nil || truncated || len(issues) != 1 || issues[0].Code != "missing_property" || issues[0].Pointer != pointer {
		return nil, err
	}
	before, truncated, err := resultSubmissionIssuesForSchema(string(previous), schema)
	if err != nil || truncated || len(before) == 0 || slices.ContainsFunc(before, func(issue ResultSubmissionIssue) bool {
		return issue.Pointer == "" || resultPointersOverlap(issue.Pointer, pointer)
	}) {
		return nil, err
	}
	prior, err := decodeUniqueJSON(previous)
	if err != nil {
		return nil, err
	}
	value, err := resolveJSONPointer(prior, pointer)
	empty, explicit := value.([]any)
	if err != nil || !explicit || len(empty) != 0 {
		return nil, nil
	}
	current, err := decodeUniqueJSON(latest)
	if err != nil {
		return nil, err
	}
	value, err = resolveJSONPointer(current, parent)
	owner, object := value.(map[string]any)
	if err != nil || !object {
		return nil, nil
	}
	if _, present := owner[field]; present {
		return nil, nil
	}
	owner[field] = empty
	return validateRestoredArrayClaims(current, schema)
}

func validateRestoredArrayClaims(current any, schema map[string]any) ([]byte, error) {
	claims, err := json.Marshal(current, jsonv1.DefaultOptionsV1(), json.Deterministic(true))
	if err == nil && len(claims) > resultCollectionResponseMaxBytes {
		err = fmt.Errorf("restored collection exceeds its response limit")
	}
	if err != nil {
		return nil, err
	}
	if issues, shortened, err := resultSubmissionIssuesForSchema(string(claims), schema); err != nil || shortened || len(issues) != 0 {
		return nil, err
	}
	return claims, nil
}

type arrayRestorationPosition struct {
	array string
	index int
}

type arrayRestorationSite struct {
	owner string
	field string
	path  []arrayRestorationPosition
}

func arrayRestorationSites(schema map[string]any, issues []ResultSubmissionIssue) ([]arrayRestorationSite, []string, string) {
	sites := make([]arrayRestorationSite, 0, len(issues))
	pointers := make([]string, 0, len(issues))
	owners := make(map[string]bool, len(issues))
	var outer string
	for _, issue := range issues {
		if issue.Code != "missing_property" {
			return nil, nil, ""
		}
		site, ok := arrayRestorationSiteAt(schema, issue.Pointer)
		if !ok || owners[site.owner] || (outer != "" && outer != site.path[0].array) {
			return nil, nil, ""
		}
		outer = site.path[0].array
		owners[site.owner] = true
		sites = append(sites, site)
		pointers = append(pointers, issue.Pointer)
	}
	if !validArrayRestorationPointers(pointers) {
		return nil, nil, ""
	}
	return sites, pointers, outer
}

func arrayRestorationSiteAt(schema map[string]any, pointer string) (arrayRestorationSite, bool) {
	owner, field, ok := strings.CutLast(pointer, "/")
	if !ok || owner == "" || field == "" {
		return arrayRestorationSite{}, false
	}
	field = strings.ReplaceAll(strings.ReplaceAll(field, "~1", "/"), "~0", "~")
	site := arrayRestorationSite{owner: owner, field: field}
	path := ""
	for token := range strings.SplitSeq(strings.TrimPrefix(owner, "/"), "/") {
		if schema["type"] == "array" {
			index, err := strconv.Atoi(token)
			if path == "" || err != nil || index < 0 || strconv.Itoa(index) != token {
				return arrayRestorationSite{}, false
			}
			site.path = append(site.path, arrayRestorationPosition{array: path, index: index})
		}
		schema = collectionFeedbackSchemaAt(schema, "/"+token)
		path += "/" + token
	}
	if len(site.path) == 0 {
		return arrayRestorationSite{}, false
	}
	last := site.path[len(site.path)-1]
	return site, owner == last.array+"/"+strconv.Itoa(last.index) && requiresRestorableArray(schema, site.field)
}

func requiresRestorableArray(schema map[string]any, field string) bool {
	required, _ := schema["required"].([]any)
	properties, _ := schema["properties"].(map[string]any)
	fieldSchema, _ := properties[field].(map[string]any)
	return fieldSchema["type"] == "array" &&
		slices.ContainsFunc(required, func(value any) bool { return value == field })
}

func (site arrayRestorationSite) restore(previous, latest any) bool {
	last := len(site.path) - 1
	for i, pos := range site.path {
		value, _ := resolveJSONPointer(previous, pos.array)
		rows, _ := value.([]any)
		ignored := ""
		if i == last {
			ignored = site.field
		}
		if !uniqueRestorationOwner(rows, pos.index, ignored) {
			return false
		}
	}
	priorRow, _ := resolveJSONPointer(previous, site.owner)
	latestRow, _ := resolveJSONPointer(latest, site.owner)
	old, oldObject := priorRow.(map[string]any)
	current, currentObject := latestRow.(map[string]any)
	if !oldObject || !currentObject {
		return false
	}
	empty, explicit := old[site.field].([]any)
	if _, exists := current[site.field]; exists || !explicit || len(empty) != 0 {
		return false
	}
	if !sameCanonicalEvidence(restorationOwner(old, site.field), current) {
		return false
	}
	current[site.field] = empty
	return true
}

func uniqueRestorationOwner(rows []any, position int, ignored string) bool {
	if position >= len(rows) {
		return false
	}
	selected := restorationOwner(rows[position], ignored)
	for i, sibling := range rows {
		if i != position && sameCanonicalEvidence(selected, restorationOwner(sibling, ignored)) {
			return false
		}
	}
	return true
}

func restorationOwner(value any, ignored string) any {
	object, ok := value.(map[string]any)
	if !ok || ignored == "" {
		return value
	}
	owner := maps.Clone(object)
	delete(owner, ignored)
	return owner
}
