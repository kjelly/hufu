package team

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The reviewed file compares a usage total. With a hexadecimal operand the
// comparison is still masked in the evidence, as a comparison was in the review
// that issue #328 reports; with a decimal one it is delivered as written.
const (
	maskedEvidencePath  = "internal/team/token_budget.go"
	maskedEvidenceClaim = "A step that reports no usage passes admitStep"
	maskedOperand       = "0x0"
	readableOperand     = "0"
)

// maskedEvidenceReview is a dual review of that one file. Its integrator and
// verifier submit what their prompts give as the example for masked source,
// with the candidate, the kind and the evidence keys of the running review.
type maskedEvidenceReview struct {
	*condenseWorkflow
	report, impact, reason string
	candidate              string
	read                   map[string]string // what each integration pass read
	contexts               []string          // the verifier's artifacts
	// alterIntegration and alterDecision turn a submission into an unsafe one.
	alterIntegration func(payload map[string]any)
	alterDecision    func(decision map[string]any)
}

// promptExample returns the text in backticks that follows lead in a prompt,
// and what follows that text.
func promptExample(t *testing.T, prompt, lead string) (string, string) {
	t.Helper()
	_, after, found := strings.Cut(strings.Join(strings.Fields(prompt), " "), lead+" `")
	example, rest, closed := strings.Cut(after, "`")
	if !found || !closed || example == "" {
		t.Fatalf("prompt lacks the example after %q", lead)
	}
	return example, rest
}

func startMaskedEvidenceReview(t *testing.T, masked bool) *maskedEvidenceReview {
	t.Helper()
	operand := readableOperand
	if masked {
		operand = maskedOperand
	}
	lines := []string{"package team", "", "func admitStep(u usage) bool {", "\tif u.TotalTokens == " + operand + " {", "\t\treturn true", "\t}", "\treturn u.TotalTokens <= stepLimit", "}"}
	dir := t.TempDir()
	sourcePath, pagesPath := filepath.Join(dir, "source"), filepath.Join(dir, "files.json")
	pages, err := json.Marshal([][]map[string]any{{{"filename": maskedEvidencePath, "status": "added", "additions": len(lines),
		"patch": fmt.Sprintf("@@ -0,0 +1,%d @@\n+%s", len(lines), strings.Join(lines, "\n+"))}}})
	if err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string][]byte{sourcePath: []byte(strings.Join(lines, "\n") + "\n"), pagesPath: pages} {
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	r := &maskedEvidenceReview{condenseWorkflow: startCondenseWorkflow(t), read: map[string]string{}}
	// The fixture resets its inputs, so the reviewed file is selected after it.
	t.Setenv("PR_LOOKUP_CHANGED_FILES", "1")
	t.Setenv("PR_LOOKUP_FILE_PAGES", pagesPath)
	t.Setenv("PR_LOOKUP_SOURCE_FILE", sourcePath)
	// The examples come from the system prompts that the runtime composes for
	// the two workers, not from the files.
	integrator := r.c.injectWorkerContext(r.ctx, r.c.session.Agents["integrator"]).System
	verifier := r.c.injectWorkerContext(r.ctx, r.c.session.Agents["finding-verifier"]).System
	var rest string
	r.report, rest = promptExample(t, integrator, "For example, in `report`:")
	if !strings.HasPrefix(rest, " In the `impact` of a `patch_redaction` limitation: `") {
		t.Fatal("integrator prompt lacks the limitation example")
	}
	r.impact, rest = promptExample(t, integrator, "In the `impact` of a `patch_redaction` limitation:")
	r.reason, _ = promptExample(t, verifier, "and the behaviour that could not be confirmed. For example:")
	for prompt, rules := range map[string][]string{
		strings.Join(strings.Fields(integrator), " "): {
			"name the affected function, the range of evidence you read and the behaviour that could not be confirmed",
			"Never copy masked text or its `[REDACTED]` marker into any field, write a placeholder for it or guess the original value",
			"Keep the limitation kind, the candidate IDs, the source locations and the evidence keys you read as they are",
			"ask for its surrounding declaration in `requests` on the first pass and keep the limitation on the last pass",
			"Never drop a doubt, contradict a candidate or lower a severity to make a submission pass",
		},
		strings.Join(strings.Fields(verifier), " "): {
			"the affected function, the line range of the excerpt or its `masked_lines`",
			"Never copy a masked line or its `[REDACTED]` marker into any field, write a placeholder for it or guess the original value",
			"Keep the candidate ID, the gap that the artifact reports and the evidence key you read as they are",
			"Request the missing source as described below or stay `inconclusive`",
			"Never change a disposition or drop a doubt to make a submission pass",
		},
	} {
		for _, rule := range rules {
			if !strings.Contains(prompt, rule) {
				t.Fatalf("worker prompt lacks %q", rule)
			}
		}
	}
	if !strings.HasPrefix(rest, " Never copy masked text") {
		t.Fatal("integrator prompt does not forbid copying after its examples")
	}

	r.analyze = func(item *TodoItem, payload map[string]any) string {
		findings := []map[string]any{}
		if item.ExecutionTarget.String() == "ollama/primary" {
			r.candidate = item.ID + "/0"
			findings = append(findings, map[string]any{"path": maskedEvidencePath, "line": 7, "side": "new", "severity": "warning",
				"summary": maskedEvidenceClaim, "detail": maskedEvidenceClaim, "evidence": []string{item.WorksetBinding.Inputs[0].ID}})
			// A part that asks for source makes the review integrate.
			payload["context_status"] = "insufficient"
			payload["requests"] = []map[string]any{{"path": maskedEvidencePath, "side": "new", "match": "func admitStep("}}
		}
		payload["findings"] = findings
		return "success"
	}
	r.integrate = func(item *TodoItem, read string) (map[string]any, string, error) {
		r.read[item.ContractID] = read
		payload := map[string]any{"findings": []any{}, "requests": []any{}, "limitations": []any{}, "report": "The guard in admitStep was read in full."}
		if item.ContractID == "integrate-pr" {
			payload["requests"] = []map[string]any{{"path": maskedEvidencePath, "side": "new", "match": "func admitStep(", "question": "Does a step that reports no usage pass the guard?"}}
		}
		status := "success"
		// The patch that the pass read decides, as it would for a model.
		if strings.Contains(read, "[REDACTED]") {
			payload["report"], status = r.report, "completed_with_gaps"
			payload["limitations"] = []map[string]string{{"kind": "patch_redaction", "impact": r.impact}}
		}
		if r.alterIntegration != nil {
			r.alterIntegration(payload)
		}
		return payload, status, nil
	}
	r.verify = func(ctx context.Context, item *TodoItem) (map[string]any, error) {
		var decisions []map[string]any
		for _, ref := range item.WorksetBinding.Inputs {
			reader, err := r.c.openArtifactRef(ctx, ref.ID)
			if err != nil {
				return nil, err
			}
			raw, err := io.ReadAll(reader)
			_ = reader.Close()
			if err != nil {
				return nil, err
			}
			var evidence struct {
				Candidate struct {
					ID string `json:"id"`
				} `json:"candidate"`
				Excerpts []struct {
					MaskedLines string `json:"masked_lines"`
				} `json:"excerpts"`
			}
			if err := json.Unmarshal(raw, &evidence); err != nil {
				return nil, err
			}
			r.contexts = append(r.contexts, string(raw))
			decision := map[string]any{"id": evidence.Candidate.ID, "evidence": []string{ref.ID}, "disposition": "low_priority",
				"reason": "The guard admits a step that reports no usage.", "trigger": "A step reports no usage", "impact": "The step is admitted"}
			for _, excerpt := range evidence.Excerpts {
				if excerpt.MaskedLines != "" {
					decision = map[string]any{"id": evidence.Candidate.ID, "evidence": []string{ref.ID}, "disposition": "inconclusive", "reason": r.reason}
				}
			}
			if r.alterDecision != nil {
				r.alterDecision(decision)
			}
			decisions = append(decisions, decision)
		}
		return map[string]any{"decisions": decisions}, nil
	}
	return r
}

func (r *maskedEvidenceReview) dispatchAll(t *testing.T, steps ...string) {
	t.Helper()
	for _, step := range steps {
		if err := r.dispatch(step); err != nil {
			t.Fatal(err)
		}
	}
}

// storedPayload decodes the accepted payload of a contract's task and checks
// it against its receipt.
func (r *maskedEvidenceReview) storedPayload(t *testing.T, contract string, into any) {
	t.Helper()
	item := r.item(contract)
	if item == nil || item.Status != TaskDone || !isVerifySuccess(item.VerifyResult) || item.TypedResult == nil || item.TypedResult.StructuredPayload == nil || item.ExecutionReceipt == nil {
		t.Fatalf("%s has no accepted result", contract)
	}
	value := item.TypedResult.StructuredPayload.Value
	if got := sha256HexBytes(value); got != item.ExecutionReceipt.ResultPayloadSHA256 {
		t.Fatalf("%s receipt hash %s does not match the stored payload %s", contract, item.ExecutionReceipt.ResultPayloadSHA256, got)
	}
	if err := json.Unmarshal(value, into); err != nil {
		t.Fatal(err)
	}
}

// Issue #328: the integrator and the verifier describe source that the runtime
// masked by its function, the range that was read and the behaviour left
// unconfirmed. Those descriptions are the examples of the two prompts. With a
// masked comparison they are stored as written on the first pass and on the
// follow-up, keep the gap kind, the candidate and the evidence key, and reach
// the delivered report. The same file without a masked line needs none of it.
func TestHufuPRMaskedEvidenceDescriptionsReachTheReport(t *testing.T) {
	for _, tc := range []struct {
		name   string
		masked bool
	}{
		{"masked comparison is described and kept as a gap", true},
		{"readable comparison needs no description", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := startMaskedEvidenceReview(t, tc.masked)
			r.dispatchAll(t, "fetch-pr", "analyze-pr", "prepare-discovery", "integrate-pr", "prepare-followup", "integrate-followup")
			parts := r.acceptedParts(t)
			r.finishAfter(t, "collect-finding-context", "verify-findings")
			if got, want := r.counts(), [4]int32{2, 2, 0, 0}; got != want || !maps.Equal(r.acceptedParts(t), parts) {
				t.Fatalf("parts, integration passes, repairs, reviews = %v, want %v with unchanged parts", got, want)
			}
			final := r.c.LastRunResult().Response
			completion, _ := r.item("finish-finding-review").TypedResult.RuntimeOutputs["review_completion"].(map[string]any)
			detail, _ := completion["detail_report"].(string)

			// Both passes read the patch, and the follow-up read the source it asked for.
			first, followup := r.read["integrate-pr"], r.read["integrate-followup"]
			if !strings.Contains(first, fmt.Sprintf(`"id":%q`, r.candidate)) || !strings.Contains(followup, `"followup":true`) ||
				!strings.Contains(followup, "Does a step that reports no usage pass the guard?") || len(r.contexts) != 1 {
				t.Fatalf("handoff lost the candidate, the follow-up or the verifier context (%d contexts)", len(r.contexts))
			}
			evidence := strings.Join([]string{first, followup, r.contexts[0]}, "\n")
			type integration struct {
				Report      string `json:"report"`
				Limitations []struct{ Kind, Impact string }
			}
			var decisions struct {
				Decisions []struct {
					ID, Disposition, Reason string
					Evidence                []string
				}
			}
			r.storedPayload(t, "verify-findings", &decisions)
			verification := r.item("verify-findings")
			if len(decisions.Decisions) != 1 || decisions.Decisions[0].ID != r.candidate ||
				!slices.Equal(decisions.Decisions[0].Evidence, []string{verification.WorksetBinding.Inputs[0].ID}) {
				t.Fatalf("stored decision lost its candidate or evidence key: %+v", decisions.Decisions)
			}
			decision := decisions.Decisions[0]
			if !tc.masked {
				if strings.Contains(evidence, "[REDACTED]") || strings.Contains(evidence, "masked_lines") || !strings.Contains(first, "u.TotalTokens == "+readableOperand+" {") {
					t.Fatal("the readable comparison was not delivered as written")
				}
				for _, contract := range []string{"integrate-pr", "integrate-followup"} {
					var stored integration
					r.storedPayload(t, contract, &stored)
					if len(stored.Limitations) != 0 {
						t.Fatalf("%s recorded a gap without masked source: %+v", contract, stored.Limitations)
					}
				}
				if decision.Disposition != "low_priority" || strings.Contains(final, r.impact) || strings.Contains(detail, r.reason) {
					t.Fatalf("readable source was reported as a gap: %+v", decision)
				}
				return
			}
			if strings.Contains(evidence, maskedOperand) || !strings.Contains(first, "u.TotalTokens == [REDACTED] {") || !strings.Contains(followup, "// [REDACTED]") ||
				!strings.Contains(r.contexts[0], `"masked_lines":"4"`) {
				t.Fatal("the masked comparison reached a worker, or its mask is missing from an artifact")
			}
			for _, contract := range []string{"integrate-pr", "integrate-followup"} {
				var stored integration
				r.storedPayload(t, contract, &stored)
				if stored.Report != r.report || len(stored.Limitations) != 1 || stored.Limitations[0].Kind != "patch_redaction" || stored.Limitations[0].Impact != r.impact {
					t.Fatalf("%s stored %+v, want the prompt examples", contract, stored)
				}
			}
			if decision.Disposition != "inconclusive" || decision.Reason != r.reason {
				t.Fatalf("stored decision = %+v, want the prompt example as an inconclusive reason", decision)
			}
			// The gap, the open candidate and its key are in what the operator reads.
			for _, want := range []string{r.impact, "Inconclusive candidates: 1"} {
				if !strings.Contains(strings.ReplaceAll(final, `\_`, "_"), want) {
					t.Errorf("delivered report lost %q: %s", want, final)
				}
			}
			for _, want := range []string{r.reason, maskedEvidenceClaim, decision.Evidence[0], "### Inconclusive candidates (1)"} {
				if !strings.Contains(strings.ReplaceAll(detail, `\_`, "_"), want) {
					t.Errorf("detail report lost %q: %s", want, detail)
				}
			}
			// The model's impact stays under the masking fact that the runtime
			// verified, once, although both integration passes submitted it.
			if plain := strings.ReplaceAll(final, `\_`, "_"); !strings.Contains(plain, "masked in 1 patches") || strings.Count(plain, " · "+r.impact) != 1 {
				t.Errorf("delivered report does not list the impact once under the masked patch: %s", final)
			}
			if strings.Contains(final+detail, maskedOperand) {
				t.Fatal("the report restores the masked operand")
			}
			assertPRPublicationCalls(t, r.logPath, false)
		})
	}
}

// Two impacts of one masked patch share a line of the delivered report. When
// the first fills that line, the reply says so and the report read back from
// storage still has both in full. The accepted integration is not rewritten.
func TestHufuPRMergedImpactsReachTheSavedReport(t *testing.T) {
	r := startMaskedEvidenceReview(t, true)
	first := "The masked test values cannot be checked: " + strings.Repeat("the expected usage is not readable, ", 15) + "so the assertions stay unverified."
	second := "The masked fields in PrepareStep leave it open whether admission and settlement use the same estimate."
	r.alterIntegration = func(payload map[string]any) {
		payload["limitations"] = []map[string]string{{"kind": "patch_redaction", "impact": first}, {"kind": "patch_redaction", "impact": second}}
	}
	r.dispatchAll(t, "fetch-pr", "analyze-pr", "prepare-discovery", "integrate-pr", "prepare-followup", "integrate-followup")
	r.finishAfter(t, "collect-finding-context", "verify-findings")

	for _, contract := range []string{"integrate-pr", "integrate-followup"} {
		var stored struct {
			Limitations []struct{ Kind, Impact string }
		}
		r.storedPayload(t, contract, &stored)
		if len(stored.Limitations) != 2 || stored.Limitations[0].Impact != first || stored.Limitations[1].Impact != second {
			t.Fatalf("%s stored %+v, want both impacts as submitted", contract, stored.Limitations)
		}
	}
	run := r.c.LastRunResult()
	if !strings.Contains(run.Response, "Impacts not shown in full: 2 of 2 · `hufu results report --team hufu-pr") {
		t.Errorf("delivered report does not say that it shortened the impacts: %s", run.Response)
	}
	if !strings.Contains(run.Response, "Inconclusive candidates: 1") {
		t.Errorf("delivered report changed the review conclusion: %s", run.Response)
	}
	saved := savedReviewDetailSection(t, r.c.session.Workspace, run.RunID)
	for _, impact := range []string{first, second} {
		if strings.Count(saved, "\n  - "+impact+"\n") != 1 {
			t.Errorf("saved report does not list %q once in full: %s", impact, saved)
		}
	}
	if strings.Contains(run.Response+saved, maskedOperand) {
		t.Fatal("the report restores the masked operand")
	}
}

// A description that masking would rewrite is refused at its field even though
// the runtime bound the task's sources, without its value in a diagnostic or
// an event. A safe description that cites evidence the task never read is
// refused too. Neither repeats an accepted part or an accepted integration.
func TestHufuPRMaskedEvidenceDescriptionsStayGuarded(t *testing.T) {
	const secret = "maskedEvidenceLeak328"
	for _, tc := range []struct {
		name, stage string
		pointers    []string
		integration func(r *maskedEvidenceReview, payload map[string]any)
		decision    func(r *maskedEvidenceReview, decision map[string]any)
	}{
		{name: "integrator description beside a credential", stage: "integrate-pr", pointers: []string{"/report", "/limitations/0/impact"},
			integration: func(r *maskedEvidenceReview, payload map[string]any) {
				payload["report"] = r.report + " api_token=" + secret
				payload["limitations"] = []map[string]string{{"kind": "patch_redaction", "impact": r.impact + " api_token=" + secret}}
			}},
		{name: "integrator description with an unread evidence key", stage: "integrate-pr",
			integration: func(_ *maskedEvidenceReview, payload map[string]any) {
				payload["findings"] = []map[string]any{{"path": maskedEvidencePath, "line": 7, "side": "new", "severity": "warning",
					"summary": maskedEvidenceClaim, "detail": maskedEvidenceClaim, "evidence": []string{evidenceKeyPrefix + "000000000000"}}}
			}},
		{name: "verifier reason beside a credential", stage: "verify-findings", pointers: []string{"/decisions/0/reason"},
			decision: func(r *maskedEvidenceReview, decision map[string]any) {
				decision["reason"] = r.reason + " api_token=" + secret
			}},
		{name: "verifier reason with an unread evidence key", stage: "verify-findings",
			decision: func(_ *maskedEvidenceReview, decision map[string]any) {
				decision["evidence"] = []string{"sha256-" + strings.Repeat("0", 64)}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := startMaskedEvidenceReview(t, true)
			r.dispatchAll(t, "fetch-pr", "analyze-pr", "prepare-discovery")
			wantWork := int32(1)
			if tc.stage == "verify-findings" {
				r.dispatchAll(t, "integrate-pr", "prepare-followup", "integrate-followup", "collect-finding-context")
				wantWork = 2
			}
			parts := r.acceptedParts(t)
			var accepted []string
			for _, item := range r.c.taskTracker.TodoList().Items() {
				if strings.HasPrefix(item.ContractID, "integrate-") {
					accepted = append(accepted, item.TypedResult.StructuredPayload.SHA256)
				}
			}
			if tc.integration != nil {
				r.alterIntegration = func(payload map[string]any) { tc.integration(r, payload) }
			}
			if tc.decision != nil {
				r.alterDecision = func(decision map[string]any) { tc.decision(r, decision) }
			}
			err := r.dispatch(tc.stage)
			stopped := r.item(tc.stage)
			if err == nil || stopped == nil || stopped.Status == TaskDone || stopped.TypedResult != nil && stopped.TypedResult.StructuredPayload != nil {
				t.Fatalf("unsafe submission was stored: %v", err)
			}
			diagnostic := err.Error() + "\n" + stopped.Detail
			if len(tc.pointers) > 0 && !strings.Contains(diagnostic, structuredPayloadInvalidCode) {
				t.Errorf("rejection is not a payload rejection: %s", diagnostic)
			}
			for _, pointer := range tc.pointers {
				if !strings.Contains(diagnostic, pointer) {
					t.Errorf("rejection does not name %s: %s", pointer, diagnostic)
				}
			}
			events, readErr := r.c.EventStore().ReadEvents()
			if readErr != nil {
				t.Fatal(readErr)
			}
			for _, event := range events {
				if strings.Contains(string(event.Payload), secret) {
					t.Fatalf("event %s stores the synthetic credential", event.Type)
				}
			}
			if strings.Contains(diagnostic, secret) {
				t.Fatalf("rejection repeats the synthetic credential: %s", diagnostic)
			}
			// Nothing accepted is repeated, and nothing is reported from the stop.
			if got, want := r.counts(), [4]int32{2, wantWork, 0, 0}; got != want || !maps.Equal(r.acceptedParts(t), parts) {
				t.Fatalf("parts, integration passes, repairs, reviews = %v, want %v with unchanged parts", got, want)
			}
			var kept []string
			for _, item := range r.c.taskTracker.TodoList().Items() {
				if strings.HasPrefix(item.ContractID, "integrate-") && item.Status == TaskDone {
					kept = append(kept, item.TypedResult.StructuredPayload.SHA256)
				}
			}
			if !slices.Equal(kept, accepted) {
				t.Fatalf("accepted integrations changed: %v, want %v", kept, accepted)
			}
			if tc.stage == "integrate-pr" {
				r.assertNoDownstream(t)
			} else if err := r.dispatch("finish-finding-review"); err == nil {
				t.Error("the report was assembled after the verification stopped")
			}
			assertPRPublicationCalls(t, r.logPath, false)
		})
	}
}

// The first lookup is independent of the sensitive guard. A deletion cannot
// locate the guard at head, nor can a hunk heading outside the visible rows.
func TestHufuPRReviewerSensitiveSecondRequest(t *testing.T) {
	const impact = "The guard at head cannot be located, so its error handling is unchecked."
	const declaration = "func guard() {"
	const masked = "api_token = \"" + prMaskedSecret + "\""
	for _, tc := range []struct {
		name, patch, position string
		added, removed        int
		visible               bool
	}{
		{"visible declaration", "@@ -2,0 +3,2 @@\n+" + declaration + "\n+" + masked, "[new 3] +", 2, 0, true},
		{"opposite side", "@@ -3 +4 @@\n-" + declaration + "\n+" + masked, "[old 3] -", 1, 1, false},
		{"outside hunk", "@@ -3,0 +4 @@ " + declaration + "\n+" + masked, "@@ -3,0 +4 @@ ", 1, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			notes := []map[string]any{}
			if !tc.visible {
				notes = append(notes, gap("missing_context", impact))
			}
			s := startStatusReview(t, "", notes, []map[string]any{}, "")
			pages, err := json.Marshal([][]map[string]any{{
				{"filename": "source.go", "status": "modified", "additions": 1, "patch": "@@ -0,0 +1 @@\n+subprocess()"},
				{"filename": maskedEvidencePath, "status": "modified", "additions": tc.added, "deletions": tc.removed, "patch": tc.patch},
			}})
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			source := "package team\n\n" + declaration + "\n" + masked + "\n}\n"
			for name, data := range map[string][]byte{"PR_LOOKUP_FILE_PAGES": pages, "PR_LOOKUP_SOURCE_FILE": []byte(source)} {
				path := filepath.Join(dir, name)
				if err := os.WriteFile(path, data, 0o600); err != nil {
					t.Fatal(err)
				}
				t.Setenv(name, path)
			}
			t.Setenv("PR_LOOKUP_CHANGED_FILES", "2")
			s.payload["context_status"] = "insufficient"
			s.beforeSubmit = func(_ *TodoItem, request reviewerTurn) {
				messages := string(request.Messages)
				items := request.Tools[0].Function.Parameters.Properties["structured_payload"].Properties["requests"].Items
				if !strings.Contains(string(items), "both requests") || !strings.Contains(string(items), "apparently unmasked signature") ||
					!strings.Contains(messages, "Never fill the second slot") {
					t.Error("missing sensitive lookup rule before first submission")
				}
				_, part, ok := strings.Cut(messages, "Changed files and unified patches")
				visible := strings.Contains(part, "[new 3] +"+declaration)
				if !ok || !strings.Contains(part, maskedEvidencePath) || !strings.Contains(part, tc.position+declaration) ||
					visible != tc.visible || !strings.Contains(part, "[REDACTED]") ||
					strings.Contains(part, "[new 4]") || strings.Contains(messages, prMaskedSecret) {
					t.Error("unexpected line availability or masking in provider evidence")
				}
				requests := []map[string]any{{"path": "source.go", "side": "new", "line": 1}}
				if visible {
					requests = append(requests, map[string]any{"path": maskedEvidencePath, "side": "new", "line": 3})
				}
				s.payload["requests"] = requests
			}
			for _, step := range []string{"fetch-pr", "analyze-pr"} {
				if err := s.dispatch(step); err != nil {
					t.Fatal(err)
				}
			}
			s.assertPayloadKept(t, s.c.GetTaskResult(s.item("analyze-pr").ID))
			if s.repairs != 0 || s.submissions != 1 || s.parts.Load() != 1 {
				t.Fatal("unexpected repeat submission or read")
			}
			if !tc.visible {
				s.checkDiscoveryGap(t, impact)
			} else {
				s.integrate = func(_ *TodoItem, evidence string) (map[string]any, string, error) {
					if !strings.Contains(evidence, "preserve()") || !strings.Contains(evidence, "func guard()") ||
						!strings.Contains(evidence, `"masked_lines":"4"`) || strings.Contains(evidence, prMaskedSecret) {
						t.Error("integration lost the verified sources or their masking boundary")
					}
					return map[string]any{"report": "Compared both functions.", "requests": []any{}, "findings": []any{}, "limitations": []any{}}, TaskResultStatusSuccess, nil
				}
				s.c.workerAgentOverride = s.worker()
				for _, step := range []string{"prepare-discovery", "integrate-pr"} {
					if err := s.dispatch(step); err != nil {
						t.Fatal(err)
					}
				}
			}
			calls := githubCalls(t, s.logPath)
			if strings.Count(calls, "contents/source.go?ref=") != 1 || strings.Count(calls, "contents/"+maskedEvidencePath+"?ref=") != len(s.payload["requests"].([]map[string]any))-1 {
				t.Fatal("discovery read outside the verified requests or repeated a read")
			}
		})
	}
}
