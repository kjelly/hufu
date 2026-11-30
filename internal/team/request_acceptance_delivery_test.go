package team

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"strings"
	"testing"

	"charm.land/fantasy"
)

func deliveryExtraction(request, verification string, delivery RequestDelivery) []byte {
	raw, _ := json.Marshal(map[string]any{"requirements": []any{map[string]any{
		"statement": request, "source_quote": request, "required": true, "verification": verification, "delivery": delivery,
	}}})
	return raw
}

func freezeDeliveryFixture(t *testing.T, c *Coordinator, request string, delivery RequestDelivery) *RunInputSnapshot {
	t.Helper()
	c.SetRequestAcceptanceModel(withRequestMaterialReview(requestAcceptanceModelFunc(func(_ context.Context, operation, _ string) ([]byte, error) {
		if operation == "contract" {
			return faithfulRequestContract(), nil
		}
		return deliveryExtraction(request, "observed", delivery), nil
	})))
	ctx, end := c.beginInvocationExecutionRun(t.Context())
	t.Cleanup(end)
	if err := c.checkRunAdmission(); err != nil {
		t.Fatal(err)
	}
	if err := c.resolveRunInputsForInvocation(ctx, request); err != nil {
		t.Fatal(err)
	}
	return c.RunInputSnapshot()
}

func assessedRequestReview(sourceID string, assessment RequestDeliveryAssessment) []byte {
	raw, _ := json.Marshal(map[string]any{"request_covered": true, "checks": []any{map[string]any{
		"id": "requirement-1", "status": "satisfied", "reason": "Related coverage was useful for the analysis.",
		"delivery": assessment, "evidence": []any{map[string]any{"source_id": sourceID, "quote_index": 0}},
	}}})
	return raw
}

func TestRequestAcceptanceRepairsOnlyInapplicableObservedSource(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, policy, status, source, reply                     string
		wantCalls                                               int
		invalidProof, omitProof, responseProof, gap, veto, pass bool
	}{
		{name: "relevant observation", reply: `{"source":"primary"}`, wantCalls: 2, pass: true},
		{name: "secondary allowed", reply: `{"source":"secondary"}`, wantCalls: 2, pass: true},
		{name: "normalize source", reply: `{"source":" PRIMARY "}`, wantCalls: 2, pass: true},
		{name: "primary required", policy: "primary", reply: `{"source":"secondary"}`, wantCalls: 2},
		{name: "still inapplicable", reply: `{"source":"not_applicable"}`, wantCalls: 2},
		{name: "attempt to replace evidence", reply: `{"source":"primary","evidence":[]}`, wantCalls: 2},
		{name: "oversized repair", reply: strings.Repeat(" ", maxRunInputValueBytes) + `{"source":"primary"}`, wantCalls: 2},
		{name: "missing evidence", omitProof: true, wantCalls: 1},
		{name: "invalid evidence", invalidProof: true, wantCalls: 1},
		{name: "response evidence", responseProof: true, wantCalls: 1},
		{name: "blocking gap", gap: true, wantCalls: 1},
		{name: "negative verdict", status: "missing", wantCalls: 1},
		{name: "blocked verdict", status: "blocked", wantCalls: 1},
		{name: "unknown source", source: "unknown", wantCalls: 1},
		{name: "independent veto", reply: `{"source":"primary"}`, wantCalls: 2, veto: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const quote = "The public profile shows a contact button and no biography."
			const response = "The public profile is contact-only. Its owner is unknown."
			c := requestAcceptanceFixture(t)
			policy := cmp.Or(tc.policy, "any")
			snapshot := freezeDeliveryFixture(t, c, "Investigate the public profile", RequestDelivery{
				Target: "Public profile", Extent: "relevant_parts", Source: policy, AllowedSubstitutes: []RequestDeliverySubstitute{},
			})
			item := completedRequestEvidence(t, c, quote, false)
			sources, err := c.requestAcceptanceSources(t.Context(), snapshot)
			if err != nil || len(sources) == 0 {
				t.Fatalf("sources=%#v error=%v", sources, err)
			}
			source := cmp.Or(tc.source, "not_applicable")
			gaps := []string{}
			if tc.gap {
				gaps = append(gaps, "Requested material is missing.")
			}
			proofs := []map[string]any{}
			sourceID, quoteIndex := sources[0].ID, 0
			if tc.invalidProof {
				quoteIndex = 999
			}
			if tc.responseProof {
				sourceID = requestAcceptanceFinalResponseSource
			}
			if !tc.omitProof {
				proofs = append(proofs, map[string]any{"source_id": sourceID, "quote_index": quoteIndex})
			}
			initial, err := json.Marshal(map[string]any{"request_covered": true, "checks": []any{map[string]any{
				"id": "requirement-1", "status": cmp.Or(tc.status, "satisfied"), "reason": "The selected observation supports the finding.",
				"delivery": RequestDeliveryAssessment{Match: "requested", Extent: "relevant_parts", Source: source, Gaps: gaps, Limitations: []string{"Owner unknown."}},
				"evidence": proofs,
			}}})
			if err != nil {
				t.Fatal(err)
			}
			reviewCalls, evidenceCalls := 0, 0
			var reviewPrompt string
			c.SetRequestAcceptanceModel(requestAcceptanceModelFunc(func(_ context.Context, operation, prompt string) ([]byte, error) {
				switch operation {
				case "review":
					reviewCalls++
					if reviewCalls == 1 {
						reviewPrompt = prompt
						return initial, nil
					}
					if !strings.Contains(prompt, quote) {
						t.Fatal("source repair omitted the bound observation")
					}
					return []byte(tc.reply), nil
				case "evidence":
					evidenceCalls++
					if tc.veto {
						return []byte(`{"checks":[{"id":"requirement-1","adequate":false,"form":"indirect","reason":"Indirect material."}]}`), nil
					}
					return []byte(`{"checks":[{"id":"requirement-1","adequate":true,"form":"direct","reason":"The observation shows the requested profile."}]}`), nil
				default:
					t.Fatalf("unexpected acceptance operation %q", operation)
					return nil, nil
				}
			}))
			var acceptance *AcceptanceResult
			if tc.pass {
				tool := &finishTool{coordinator: c}
				output, err := tool.Run(t.Context(), fantasy.ToolCall{Input: `{"response":"` + response + `"}`})
				result := c.LastRunResult()
				if err != nil || output.IsError || result == nil || result.Outcome != RunOutcomeCompleted || !result.GoalSatisfied {
					t.Fatalf("finish failed: output=%#v result=%#v error=%v", output, result, err)
				}
				acceptance = result.Acceptance
			} else {
				acceptance, err = c.runAcceptance(t.Context(), response)
			}
			if reviewCalls != tc.wantCalls || (err == nil && acceptance.IsPassed()) != tc.pass {
				t.Fatalf("review calls=%d, want %d; acceptance=%#v error=%v", reviewCalls, tc.wantCalls, acceptance, err)
			}
			wantSources := `"satisfied_sources":["primary","secondary"]`
			if policy == "primary" {
				wantSources = `"satisfied_sources":["primary"]`
			}
			if !strings.Contains(reviewPrompt, wantSources) {
				t.Fatal("review omitted contract-specific source rules")
			}
			check := acceptance.RequestAcceptance.Checks[0]
			if tc.status != "" && check.Status != tc.status {
				t.Fatalf("negative verdict changed to %q", check.Status)
			}
			if !tc.pass && !tc.veto {
				if evidenceCalls != 0 || check.Delivery.Source != source {
					t.Fatalf("rejected correction changed the source or reached material review: %#v; calls=%d", check, evidenceCalls)
				}
				return
			}
			if evidenceCalls != 1 || len(check.Evidence) != 1 || check.Evidence[0].Quote != quote ||
				len(check.Delivery.Limitations) != 1 || check.Delivery.Limitations[0] != "Owner unknown." {
				t.Fatalf("repair changed the bound evidence or limitations: %#v; evidence calls=%d", check, evidenceCalls)
			}
			if !tc.pass {
				return
			}
			store, err := OpenFileArtifactStoreReadOnly(c.session.Workspace, c.session.Workspace)
			if err != nil {
				t.Fatal(err)
			}
			events, err := c.EventJournal().ReadEvents(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			result := ReduceToSessionData(events).RunResult
			if result == nil || result.Outcome != RunOutcomeCompleted || result.RunInputs.SnapshotHash != snapshot.SnapshotHash {
				t.Fatalf("replay lost the completed acceptance or input snapshot: %#v", result)
			}
			if err := ValidateRequestAcceptanceBinding(t.Context(), result, []*TodoItem{item}, store); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRequestAcceptanceOptionalSourceCorrectionPreservesRequiredDelivery(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, reply            string
		pass, badRequiredProof bool
	}{
		{"unknown source", `{"source":"unknown"}`, true, false},
		{"insufficient provenance", `{"source":"secondary"}`, true, false},
		{"invalid protocol", `{"source":"unspecified"}`, false, false},
		{"invalid required proof", "", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const request = "Explain the finding and optionally inspect the original report."
			const answer = "The finding is explained."
			c := requestAcceptanceFixture(t)
			extraction := []byte(`{"requirements":[{"statement":"Explain the finding","source_quote":"Explain the finding","required":true,"verification":"response","delivery":{"target":"explanation","extent":"not_applicable","source":"any","allowed_substitutes":[]}},{"statement":"Inspect the original report","source_quote":"optionally inspect the original report","required":false,"verification":"observed","delivery":{"target":"original report","extent":"relevant_parts","source":"primary","allowed_substitutes":[]}}]}`)
			c.SetRequestAcceptanceModel(requestAcceptanceModelFunc(func(_ context.Context, operation, prompt string) ([]byte, error) {
				if operation == "contract" {
					return faithfulRequestContract(), nil
				}
				return extraction, nil
			}))
			ctx, end := c.beginInvocationExecutionRun(t.Context())
			t.Cleanup(end)
			if err := c.checkRunAdmission(); err != nil {
				t.Fatal(err)
			}
			if err := c.resolveRunInputsForInvocation(ctx, request); err != nil {
				t.Fatal(err)
			}
			completedRequestEvidence(t, c, "Some text describing the original report.", false)
			sources, err := c.requestAcceptanceSources(ctx, c.RunInputSnapshot())
			if err != nil || len(sources) == 0 {
				t.Fatalf("no bound observation: %v", err)
			}
			calls := 0
			const (
				candidateProof        = `"source_id":"candidate-response","quote_index":0`
				invalidCandidateProof = `"source_id":"candidate-response","quote_index":999`
				optionalPositive      = `"status":"satisfied","reason":"The original was inspected."`
				optionalMissing       = `"status":"missing","reason":"Original provenance was not established."`
			)
			c.SetRequestAcceptanceModel(requestAcceptanceModelFunc(func(_ context.Context, operation, prompt string) ([]byte, error) {
				if operation != "review" {
					t.Fatalf("unexpected review operation %s", operation)
				}
				calls++
				initial := `{"request_covered":true,"checks":[{"id":"requirement-1","status":"satisfied","reason":"Explanation delivered.","delivery":{"match":"requested","extent":"not_applicable","source":"not_applicable","gaps":[]},"evidence":[{"source_id":"candidate-response","quote_index":0}]},{"id":"requirement-2","status":"satisfied","reason":"The original was inspected.","delivery":{"match":"requested","extent":"relevant_parts","source":"not_applicable","gaps":[]},"evidence":[{"source_id":"` + sources[0].ID + `","quote_index":0}]}]}`
				if tc.badRequiredProof {
					if calls == 1 {
						return []byte(strings.Replace(initial, candidateProof, invalidCandidateProof, 1)), nil
					}
					if !strings.Contains(prompt, "previous review failed deterministic proof validation") {
						t.Fatal("expected proof repair")
					}
					return []byte(strings.Replace(initial, optionalPositive, optionalMissing, 1)), nil
				}
				if calls == 1 {
					return []byte(initial), nil
				}
				return []byte(tc.reply), nil
			}))
			acceptance, err := c.runAcceptance(ctx, answer)
			if calls != 2 || (err == nil && acceptance.IsPassed()) != tc.pass {
				t.Fatalf("calls=%d acceptance=%#v error=%v", calls, acceptance, err)
			}
			checks := acceptance.RequestAcceptance.Checks
			if checks[0].Status != "satisfied" || checks[1].Status != "missing" {
				t.Fatalf("original required result and optional shortfall were not preserved: %+v", checks)
			}
		})
	}
}

func TestRequestAcceptanceDeliveryRejectsKnownGapsWithoutProofRepair(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"partial", "secondary", "wrong target", "unknown", "declared gap", "unauthorized substitute"} {
		t.Run(scenario, func(t *testing.T) {
			c := requestAcceptanceFixture(t)
			snapshot := freezeDeliveryFixture(t, c, "Retrieve the complete original document from its publisher", RequestDelivery{
				Target: "The requested original document", Extent: "full", Source: "primary", AllowedSubstitutes: []RequestDeliverySubstitute{},
			})
			item := completedRequestEvidence(t, c, "Related commentary and excerpts were retrieved; the complete original document was not obtained.", false)
			sources, err := c.requestAcceptanceSources(t.Context(), snapshot)
			if err != nil || len(sources) == 0 {
				t.Fatalf("sources=%#v error=%v", sources, err)
			}
			assessment := RequestDeliveryAssessment{Match: "requested", Extent: "full", Source: "primary", Gaps: []string{}}
			switch scenario {
			case "partial":
				assessment.Extent = "partial"
			case "secondary":
				assessment.Source = "secondary"
			case "wrong target":
				assessment.Match = "none"
			case "unknown":
				assessment.Source = "unknown"
			case "declared gap":
				assessment.Gaps = []string{"The full original is still missing."}
			case "unauthorized substitute":
				assessment.Match, assessment.SubstituteIndex = "allowed_substitute", new(0)
			}
			calls := 0
			c.SetRequestAcceptanceModel(withRequestMaterialReview(requestAcceptanceModelFunc(func(context.Context, string, string) ([]byte, error) {
				calls++
				return assessedRequestReview(sources[0].ID, assessment), nil
			})))
			acceptance, err := c.runAcceptance(t.Context(), "The original is unavailable. Here is a provisional analysis of related material.")
			if err == nil || acceptance.IsPassed() || calls != 1 || acceptance.RequestAcceptance.Checks[0].Status != "missing" {
				t.Fatalf("known shortfall escaped or was protocol-repaired: calls=%d review=%#v error=%v", calls, acceptance.RequestAcceptance, err)
			}
			// Even an edited saved success claim must fail offline verification;
			// no semantic model or action is called during this audit.
			acceptance.RequestAcceptance.Error = ""
			acceptance.RequestAcceptance.Checks[0].Status = "satisfied"
			result := &RunResult{RunID: c.executionRunID, Outcome: RunOutcomeCompleted, GoalSatisfied: true, RunInputs: snapshot, Acceptance: acceptance}
			if err := ValidateRequestAcceptanceBinding(t.Context(), result, []*TodoItem{item}, nil); err == nil {
				t.Fatal("offline audit accepted contradictory delivery dimensions")
			}
		})
	}
}

func TestRequestAcceptanceExplicitSubstituteAndFullOriginal(t *testing.T) {
	t.Parallel()
	for _, substitute := range []bool{false, true} {
		t.Run(map[bool]string{false: "full original", true: "authorized summary"}[substitute], func(t *testing.T) {
			c := requestAcceptanceFixture(t)
			request := "Retrieve the complete original; a third-party summary is acceptable if unavailable."
			delivery := RequestDelivery{Target: "original", Extent: "full", Source: "primary", AllowedSubstitutes: []RequestDeliverySubstitute{{
				Description: "third-party summary", SourceQuote: "a third-party summary is acceptable if unavailable", Extent: "relevant_parts", Source: "any",
			}}}
			snapshot := freezeDeliveryFixture(t, c, request, delivery)
			text := "The complete original document."
			assessment := RequestDeliveryAssessment{Match: "requested", Extent: "full", Source: "primary", Gaps: []string{}}
			if substitute {
				text = "The requested third-party summary."
				assessment.Match, assessment.SubstituteIndex, assessment.Extent, assessment.Source = "allowed_substitute", new(0), "relevant_parts", "secondary"
			}
			item := completedRequestEvidence(t, c, text, false)
			sources, err := c.requestAcceptanceSources(t.Context(), snapshot)
			if err != nil || len(sources) == 0 {
				t.Fatalf("sources=%#v error=%v", sources, err)
			}
			c.SetRequestAcceptanceModel(withRequestMaterialReview(requestAcceptanceModelFunc(func(context.Context, string, string) ([]byte, error) {
				return assessedRequestReview(sources[0].ID, assessment), nil
			})))
			acceptance, err := c.runAcceptance(t.Context())
			if err != nil || !acceptance.IsPassed() {
				t.Fatalf("authorized delivery failed: %#v error=%v", acceptance, err)
			}
			store, err := OpenFileArtifactStoreReadOnly(c.session.Workspace, c.session.Workspace)
			if err != nil {
				t.Fatal(err)
			}
			result := &RunResult{RunID: c.executionRunID, Outcome: RunOutcomeCompleted, GoalSatisfied: true, RunInputs: snapshot, Acceptance: acceptance}
			if err := ValidateRequestAcceptanceBinding(t.Context(), result, []*TodoItem{item}, store); err != nil {
				t.Fatal(err)
			}
			contract, err := RequestAcceptanceContractFromSnapshot(snapshot)
			if err != nil || contract.Version != 3 || contract.Requirements[0].Delivery.AllowedSubstitutes[0].SourceQuote != delivery.AllowedSubstitutes[0].SourceQuote {
				t.Fatalf("delivery contract changed: %#v error=%v", contract, err)
			}
			events, err := c.EventJournal().ReadEvents(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			audited := 0
			for _, event := range events {
				if event.Type != "request_acceptance_contract_reviewed" {
					continue
				}
				var audit struct {
					ContractHash string `json:"contract_hash"`
					Faithful     bool   `json:"faithful"`
				}
				if err := json.Unmarshal(event.Payload, &audit); err != nil || !audit.Faithful || audit.ContractHash != runInputHash(snapshot.Inputs[0].CanonicalValue) {
					t.Fatalf("audit was not bound to the frozen contract: %#v error=%v", audit, err)
				}
				audited++
			}
			if audited != 1 {
				t.Fatalf("expected one independent pre-freeze audit, got %d", audited)
			}
		})
	}
}

func TestRequestAcceptanceContractAuditVetoesBeforeFreeze(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		verdict string
		calls   int
	}{
		{`{"faithful":false,"reason":"Requested original material was weakened into related coverage."}`, 3},
		{`{"faithful":false,"reason":"The original task requests opinions; primary-source acquisition was invented."}`, 3},
		{`{"reason":"Missing verdict"}`, 3},
		{`{"faithful":true,"reason":"ok","command":"unexpected"}`, 3},
		{`{"faithful":true,"reason":""}`, 3},
		{`{"faithful":"true","reason":"ok"}`, 3},
		{`{"faithful":"false","reason":"Rejected"}`, 2},
		{`{"reason":42,"faithful":false}`, 2},
		{`{"command":"unexpected","faithful":false,"reason":"Rejected"}`, 2},
		{"provider unavailable", 2},
	} {
		verdict := test.verdict
		t.Run(verdict, func(t *testing.T) {
			c := requestAcceptanceFixture(t)
			const request = "Compare the two documents"
			calls := 0
			c.SetRequestAcceptanceModel(withRequestMaterialReview(requestAcceptanceModelFunc(func(_ context.Context, operation, prompt string) ([]byte, error) {
				calls++
				if operation == "extract" {
					return requestExtraction(request, request, "observed"), nil
				}
				if operation != "contract" || !strings.Contains(prompt, request) || !strings.Contains(prompt, `"delivery"`) {
					t.Fatal("independent audit omitted original request or proposed delivery contract")
				}
				if verdict == "provider unavailable" {
					return nil, errors.New(verdict)
				}
				return []byte(verdict), nil
			})))
			ctx, end := c.beginInvocationExecutionRun(t.Context())
			t.Cleanup(end)
			if err := c.checkRunAdmission(); err != nil {
				t.Fatal(err)
			}
			if err := c.resolveRunInputsForInvocation(ctx, request); err == nil || calls != test.calls {
				t.Fatalf("audit failed open or retried: calls=%d error=%v", calls, err)
			}
			if c.RunInputSnapshot() != nil || len(c.taskTracker.TodoList().Items()) != 0 {
				t.Fatal("rejected contract was frozen or dispatched")
			}
		})
	}
}

func TestRequestAcceptanceContractAuditRepairsFormatBeforeFreeze(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		`{"faithful":"true","reason":"The contract preserves the request."}`,
		`{"reason":"The contract preserves the request."}`,
		`{"faithful":true,"reason":"The contract preserves the request.","extra":true}`,
		`{"faithful":true,"reason":null}`,
		`{"faithful":true,"reason":"The contract preserves the request."`,
	} {
		t.Run(raw, func(t *testing.T) {
			c := requestAcceptanceFixture(t)
			const request = "Explain the tradeoffs"
			extractions, audits := 0, 0
			var originalPrompt string
			c.SetRequestAcceptanceModel(requestAcceptanceModelFunc(func(_ context.Context, operation, prompt string) ([]byte, error) {
				if c.RunInputSnapshot() != nil || len(c.taskTracker.TodoList().Items()) != 0 {
					t.Fatal("audit response was frozen or dispatched before validation")
				}
				if operation == "extract" {
					extractions++
					return requestExtraction(request, request, "response"), nil
				}
				if operation != "contract" {
					t.Fatalf("unexpected operation %q", operation)
				}
				audits++
				if audits == 1 {
					originalPrompt = prompt
					return []byte(raw), nil
				}
				if audits != 2 || !strings.HasPrefix(prompt, originalPrompt) || !strings.Contains(prompt, raw) || !strings.Contains(prompt, "untrusted data") || !strings.Contains(prompt, "JSON boolean") {
					t.Fatal("repair changed the candidate or omitted rejected response and protocol feedback")
				}
				return faithfulRequestContract(), nil
			}))
			ctx := beginRequestRevisionFixture(t, c)
			if err := c.resolveRunInputsForInvocation(ctx, request); err != nil {
				t.Fatal(err)
			}
			snapshot := c.RunInputSnapshot()
			if extractions != 1 || audits != 2 || snapshot == nil {
				t.Fatalf("extracts=%d audits=%d snapshot=%#v", extractions, audits, snapshot)
			}
			events, err := c.EventJournal().ReadEvents(ctx)
			if err != nil {
				t.Fatal(err)
			}
			reviewed, resolved := 0, 0
			for _, event := range events {
				switch event.Type {
				case "request_acceptance_contract_reviewed":
					var review requestAcceptanceContractReview
					if err := json.Unmarshal(event.Payload, &review); err != nil || review.Faithful == nil || !*review.Faithful {
						t.Fatalf("invalid approval persisted: review=%#v error=%v", review, err)
					}
					reviewed++
				case string(EventRunInputsResolved):
					resolved++
				}
			}
			replayed := ReduceToSessionData(events)
			if reviewed != 1 || resolved != 1 || len(replayed.RunInputSnapshots) != 1 || replayed.RunInputSnapshots[0].SnapshotHash != snapshot.SnapshotHash {
				t.Fatalf("repair did not persist one approved snapshot: reviewed=%d resolved=%d", reviewed, resolved)
			}
		})
	}
}

func TestRequestAcceptanceContractAuditRepairFailuresStayUnfrozen(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"provider error", "canceled", "oversized", "invalid repair", "repair provider error", "repair canceled", "repair oversized", "repair veto"} {
		t.Run(scenario, func(t *testing.T) {
			c := requestAcceptanceFixture(t)
			const request = "Explain the tradeoffs"
			audits := 0
			ctx, cancel := context.WithCancel(beginRequestRevisionFixture(t, c))
			defer cancel()
			c.SetRequestAcceptanceModel(requestAcceptanceModelFunc(func(_ context.Context, operation, _ string) ([]byte, error) {
				if operation == "extract" {
					return requestExtraction(request, request, "response"), nil
				}
				audits++
				phase := scenario
				if strings.HasPrefix(scenario, "repair ") {
					if audits == 1 {
						return []byte(`{"faithful":"true","reason":"ok"}`), nil
					}
					phase = strings.TrimPrefix(scenario, "repair ")
				}
				switch phase {
				case "provider error":
					return nil, errors.New("provider unavailable")
				case "canceled":
					cancel()
					return faithfulRequestContract(), nil
				case "oversized":
					return []byte(strings.Repeat(" ", maxRunInputValueBytes+1)), nil
				case "veto":
					return []byte(`{"faithful":false,"reason":"The contract omits a requested outcome."}`), nil
				default:
					return []byte(`{"faithful":"true","reason":"ok"}`), nil
				}
			}))
			err := c.resolveRunInputsForInvocation(ctx, request)
			wantAudits := 1
			if strings.HasPrefix(scenario, "repair ") || scenario == "invalid repair" {
				wantAudits = 2
			}
			if err == nil || audits != wantAudits || c.RunInputSnapshot() != nil || len(c.taskTracker.TodoList().Items()) != 0 {
				t.Fatalf("audit repair escaped: audits=%d error=%v", audits, err)
			}
		})
	}
}

func TestRequestAcceptanceDeliverySchemaFailsClosed(t *testing.T) {
	t.Parallel()
	const request = "Read the document"
	for _, delivery := range []RequestDelivery{
		{Target: "document", Extent: "whatever", Source: "any", AllowedSubstitutes: []RequestDeliverySubstitute{}},
		{Target: "document", Extent: "full", Source: "trusted", AllowedSubstitutes: []RequestDeliverySubstitute{}},
		{Target: "document", Extent: "full", Source: "any", AllowedSubstitutes: []RequestDeliverySubstitute{{Description: "summary", SourceQuote: "invented permission", Extent: "full", Source: "any"}}},
	} {
		if _, err := validateRequestAcceptanceExtraction(request, deliveryExtraction(request, "observed", delivery)); err == nil {
			t.Fatalf("invalid delivery accepted: %#v", delivery)
		}
	}
	withoutDelivery := []byte(`{"requirements":[{"statement":"Read the document","source_quote":"Read the document","required":true,"verification":"observed"}]}`)
	if _, err := validateRequestAcceptanceExtraction(request, withoutDelivery); err == nil {
		t.Fatal("new contract silently accepted legacy extraction without delivery obligations")
	}
	withoutSubstitutes := []byte(`{"requirements":[{"statement":"Read the document","source_quote":"Read the document","required":true,"verification":"observed","delivery":{"target":"document","extent":"full","source":"any"}}]}`)
	if _, err := validateRequestAcceptanceExtraction(request, withoutSubstitutes); err == nil {
		t.Fatal("new contract silently defaulted omitted alternative authorization")
	}
}

func TestRequestAcceptanceOpinionTaskHasNoInventedAcquisition(t *testing.T) {
	t.Parallel()
	c := requestAcceptanceFixture(t)
	const request = "整理某項公共政策的正反看法"
	freezeRequestFixture(t, c, request, "response")
	c.SetRequestAcceptanceModel(withRequestMaterialReview(requestAcceptanceModelFunc(func(_ context.Context, operation, _ string) ([]byte, error) {
		if operation != "review" {
			t.Fatal("answer-only task attempted another extraction or action")
		}
		return passingRequestReview(requestAcceptanceSource{ID: requestAcceptanceFinalResponseSource}, "支持與反對的理由"), nil
	})))
	acceptance, err := c.runAcceptance(t.Context(), "支持與反對的理由，以及各自的限制。")
	if err != nil || !acceptance.IsPassed() || len(c.taskTracker.TodoList().Items()) != 0 {
		t.Fatalf("answer-only task acquired an invented requirement: %#v error=%v", acceptance, err)
	}
}

func TestRequestAcceptanceLegacySnapshotRemainsAuditable(t *testing.T) {
	t.Parallel()
	legacy := []byte(`{"version":1,"request":"read document","requirements":[{"id":"requirement-1","statement":"read document","source_quote":"read document","required":true,"verification":"observed"}]}`)
	snapshot, err := ResolveRunInputSnapshot([]RunInputDefinition{requestAcceptanceDefinitionVersion(1)}, []RunInputAssignment{{
		Name: requestAcceptanceInput, RawValue: legacy, Source: RunInputSourceResolver, ResolverID: "hufu-request-acceptance", ResolverVersion: "1",
	}}, "run-legacy", "invocation", "generic")
	if err != nil {
		t.Fatal(err)
	}
	contract, err := RequestAcceptanceContractFromSnapshot(snapshot)
	if err != nil || contract.Version != 1 || contract.Requirements[0].Delivery != nil {
		t.Fatalf("historical contract was reinterpreted: %#v error=%v", contract, err)
	}
	if _, err := validateAndCanonicalizeRunInput(requestAcceptanceDefinition().Schema, legacy); err == nil {
		t.Fatal("new schema admitted a legacy contract")
	}
}

func TestRequestAcceptanceDeliveryFailurePersistsPartial(t *testing.T) {
	t.Parallel()
	c := requestAcceptanceFixture(t)
	const request = "Retrieve the original document in full"
	snapshot := freezeDeliveryFixture(t, c, request, RequestDelivery{Target: "original document", Extent: "full", Source: "any", AllowedSubstitutes: []RequestDeliverySubstitute{}})
	completedRequestEvidence(t, c, "Only excerpts were returned.", false)
	sources, err := c.requestAcceptanceSources(t.Context(), snapshot)
	if err != nil || len(sources) == 0 {
		t.Fatalf("sources=%#v error=%v", sources, err)
	}
	c.SetRequestAcceptanceModel(withRequestMaterialReview(requestAcceptanceModelFunc(func(context.Context, string, string) ([]byte, error) {
		return assessedRequestReview(sources[0].ID, RequestDeliveryAssessment{Match: "requested", Extent: "partial", Source: "secondary", Gaps: []string{"The full original is missing."}}), nil
	})))
	tool := &finishTool{coordinator: c}
	for attempt := range 3 {
		response, err := tool.Run(t.Context(), fantasy.ToolCall{Input: `{"response":"Only partial analysis is available."}`})
		if err != nil || response.IsError != (attempt < 2) {
			t.Fatalf("attempt=%d response=%#v error=%v", attempt, response, err)
		}
	}
	result := c.LastRunResult()
	if result == nil || result.Outcome != RunOutcomePartial || result.StopReason != StopReasonAcceptanceFailed || result.GoalSatisfied {
		t.Fatalf("known shortfall declared completion: %#v", result)
	}
	events, err := c.EventJournal().ReadEvents(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	replayed := ReduceToSessionData(events)
	if replayed.RunResult == nil || replayed.RunResult.Outcome != RunOutcomePartial || replayed.RunResult.GoalSatisfied {
		t.Fatalf("replay lost partial outcome: %#v", replayed.RunResult)
	}
	check := replayed.RunResult.Acceptance.RequestAcceptance.Checks[0]
	if check.Status != "missing" || check.Delivery == nil || check.Delivery.Extent != "partial" || len(check.Delivery.Gaps) != 1 {
		t.Fatalf("replay lost delivery shortfall: %#v", check)
	}
	if !strings.Contains(result.Response, "extent=partial") || !strings.Contains(result.Response, "The full original is missing") {
		t.Fatal("final result omitted the delivery shortfall")
	}
}
