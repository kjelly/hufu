package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

func copyArtifactsToStore(t *testing.T, workspace, store string, artifacts []artifact) {
	t.Helper()
	for _, art := range artifacts {
		data, err := os.ReadFile(filepath.Join(workspace, art.Path))
		if err != nil {
			t.Fatalf("read %s: %v", art.Path, err)
		}
		if err := os.WriteFile(filepath.Join(store, art.ID), data, 0o600); err != nil {
			t.Fatalf("store %s: %v", art.ID, err)
		}
	}
}

func testIntegrationView(t *testing.T, store string, scope prScope, plan discoveryPlan, payload integrationReport, discoverySourceIDs []string) reviewSourceView {
	t.Helper()
	planJSON, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	tasksJSON, err := json.Marshal([]map[string]any{
		{
			"ID":               "prepare-discovery-1",
			"contract_id":      "prepare-discovery",
			"verified_outputs": true,
			"evidence_from":    discoverySourceIDs,
			"typed_result": map[string]any{
				"runtime_outputs": map[string]any{
					"integration_required": true,
					"discovery_plan":       json.RawMessage(planJSON),
				},
			},
		},
		{
			"ID":              "integrate-pr-1",
			"contract_id":     "integrate-pr",
			"verified_result": true,
			"evidence_from":   []string{"prepare-discovery-1"},
			"workset_binding": map[string]any{
				"item_key":           "integration",
				"source_artifact_id": plan.Manifest,
				"source_artifact":    map[string]string{"task_id": "prepare-discovery-1"},
				"bindings":           map[string]string{"pr_url": scope.URL, "report_language": effectiveResponseLanguage(scope)},
			},
			"typed_result": map[string]any{
				"structured_payload": map[string]any{"value": json.RawMessage(payloadJSON)},
			},
		},
		{
			"ID":               "prepare-followup-1",
			"contract_id":      "prepare-followup",
			"verified_outputs": true,
			"evidence_from":    append(append([]string(nil), discoverySourceIDs...), "prepare-discovery-1", "integrate-pr-1"),
			"typed_result": map[string]any{
				"runtime_outputs": map[string]any{"integration_required": false},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var view reviewSourceView
	view.ArtifactDirectory = store
	if err := json.Unmarshal(tasksJSON, &view.Tasks); err != nil {
		t.Fatal(err)
	}
	return view
}

func readFindingContextArtifact(t *testing.T, workspace string, res result, artifactID string) findingContext {
	t.Helper()
	for _, art := range res.Artifacts {
		if art.ID != artifactID {
			continue
		}
		data, err := os.ReadFile(filepath.Join(workspace, art.Path))
		if err != nil {
			t.Fatal(err)
		}
		var fc findingContext
		if err := json.Unmarshal(data, &fc); err != nil {
			t.Fatal(err)
		}
		return fc
	}
	t.Fatalf("missing finding context artifact %s", artifactID)
	return findingContext{}
}

func numberedLines(prefix string, start, end int, overrides map[int]string) string {
	var b strings.Builder
	for i := start; i <= end; i++ {
		if line, ok := overrides[i]; ok {
			b.WriteString(line)
		} else {
			fmt.Fprintf(&b, "\t// %s line %d\n", prefix, i)
		}
	}
	return b.String()
}

func TestPR197CounterEvidenceCasesDeliveredToVerifier(t *testing.T) {
	const (
		candidateFile = "internal/team/result_candidate.go"
		framingFile   = "internal/team/result_payload_framing.go"
	)

	candidateSource := "package team\n" +
		numberedLines("cand", 2, 139, nil) +
		"func storeResultCandidate(base *ResultCandidate, raw []byte, redacted []byte, issues []string, truncated bool) {\n" +
		"\tif base != nil || len(issues) == 0 && !truncated {\n" +
		"\t\tbefore, _ := decodeResultContractJSON(raw)\n" +
		"\t\tafter, _ := decodeResultContractJSON(redacted)\n" +
		"\t\t_ = before\n" +
		"\t\t_ = after\n" +
		"\t}\n" +
		"}\n"

	framingSource := "package team\n" +
		numberedLines("fram", 2, 98, nil) +
		"func truncatedPayloadObject(compiled *CompiledResultContract, payload []byte) bool {\n" +
		"\tif compiled == nil || compiled.claimsProjection != nil {\n" +
		"\t\treturn false\n" +
		"\t}\n" +
		"\treturn len(payload) > 0\n" +
		"}\n" +
		numberedLines("fram", 105, 118, nil) +
		"func handleTruncatedInput() bool {\n" +
		"\treturn checkTruncated()\n" +
		"}\n" +
		"func handleSplitRepair() bool {\n" +
		"\treturn checkSplit()\n" +
		"}\n" +
		numberedLines("fram", 125, 242, nil) +
		"func splitSubmissionTarget(item *TodoItem) bool {\n" +
		"\treturn item != nil && item.ExecutionReceipt != nil\n" +
		"}\n" +
		"func (c *Coordinator) splitSubmissionArguments(ctx context.Context, item *TodoItem) (string, error) {\n" +
		"\treturn \"\", nil\n" +
		"}\n"

	changes := []changedFile{
		{
			Path:   candidateFile,
			Status: "modified",
			Patch: "@@ -140,3 +140,3 @@ func storeResultCandidate(base *ResultCandidate, raw []byte, redacted []byte, issues []string, truncated bool) {\n" +
				"-\tif base != nil || len(issues) == 0 {\n" +
				"+\tif base != nil || len(issues) == 0 && !truncated {\n" +
				" \t\tbefore, _ := decodeResultContractJSON(raw)",
		},
		{
			Path:   framingFile,
			Status: "modified",
			Patch: "@@ -100,4 +100,4 @@ func truncatedPayloadObject(compiled *CompiledResultContract, payload []byte) bool {\n" +
				"-\tif compiled == nil {\n" +
				"+\tif compiled == nil || compiled.claimsProjection != nil {\n" +
				" \t\treturn false\n" +
				"@@ -119,6 +119,6 @@\n" +
				" func handleTruncatedInput() bool {\n" +
				"-\treturn false\n" +
				"+\treturn checkTruncated()\n" +
				" }\n" +
				" func handleSplitRepair() bool {\n" +
				"-\treturn false\n" +
				"+\treturn checkSplit()",
		},
	}

	scope := prScope{
		Requested:        target{Action: operationReview, Repository: "kjelly/hufu", Number: 197},
		URL:              "https://github.com/kjelly/hufu/pull/197",
		HeadSHA:          fixtureHead,
		BaseSHA:          fixtureBase,
		EvidenceParts:    2,
		ResponseLanguage: "en",
	}

	makeRun := func(counts map[string]int) githubCommand {
		return func(_ context.Context, _ string, args []string) ([]byte, error) {
			ep := args[len(args)-1]
			switch {
			case strings.Contains(ep, candidateFile):
				counts[candidateFile]++
				return fixtureFileResponse(candidateFile, candidateSource), nil
			case strings.Contains(ep, framingFile):
				counts[framingFile]++
				return fixtureFileResponse(framingFile, framingSource), nil
			default:
				return nil, fmt.Errorf("unexpected endpoint %s", ep)
			}
		}
	}

	discoveryCounts := map[string]int{}
	d := discoveryResults{
		SourceIDs: []string{"fetch-1", "analyze-1", "analyze-2"},
		Changes:   changes,
		Parts: []discoveryPart{
			{
				Part:   "1 of 2",
				Report: "Raised three concerns in shard 1.",
				Requests: []codeLocation{
					{Path: framingFile, Side: "new", Match: "func truncatedPayloadObject(", Hypothesis: "Does truncatedPayloadObject skip claimsProjection?"},
				},
			},
			{
				Part:   "2 of 2",
				Report: "Reviewed framing helpers in shard 2.",
			},
		},
		Candidates: []reviewCandidate{
			{
				ID:    "analyze-1/0",
				Model: "ollama/minimax",
				Item: finding{
					Path:     candidateFile,
					Side:     "new",
					Line:     "142",
					Severity: "warning",
					Summary:  "Nil base dereference when decoding redacted payload",
					Detail:   "Line 142 runs without checking base != nil.",
				},
			},
			{
				ID:    "analyze-1/1",
				Model: "ollama/minimax",
				Item: finding{
					Path:     framingFile,
					Side:     "new",
					Line:     "120",
					Severity: "warning",
					Summary:  "Truncated input bypasses claims projection validation",
					Detail:   "truncatedPayloadObject omits claimsProjection.",
				},
			},
			{
				ID:    "analyze-1/2",
				Model: "ollama/minimax",
				Item: finding{
					Path:     framingFile,
					Side:     "new",
					Line:     "123",
					Severity: "error",
					Summary:  "Split repair bypasses receipt check",
					Detail:   "Split repair path skips receipt verification.",
				},
			},
		},
	}

	discoveryDir := t.TempDir()
	storeDir := t.TempDir()
	prepRes, err := prepareDiscovery(t.Context(), discoveryDir, scope, d, makeRun(discoveryCounts))
	if err != nil {
		t.Fatal(err)
	}
	copyArtifactsToStore(t, discoveryDir, storeDir, prepRes.Artifacts)
	plan := prepRes.Outputs["discovery_plan"].(discoveryPlan)

	intReport := integrationReport{
		Report: "Cross-shard inspection contradicts all three claims with exact source guards.",
		CounterEvidence: []integrationCounterEvidence{
			{
				Candidate: "analyze-1/0",
				Summary:   "Line 141 guards with `if base != nil || len(issues) == 0 && !truncated`, and lines 142-143 only decode raw vs redacted JSON for equality.",
				Locations: []codeLocation{{Path: candidateFile, Side: "new", Line: "141"}},
				Evidence:  []string{plan.Evidence},
			},
			{
				Candidate: "analyze-1/1",
				Summary:   "truncatedPayloadObject explicitly returns false when compiled.claimsProjection != nil.",
				Locations: []codeLocation{{Path: framingFile, Side: "new", Match: "func truncatedPayloadObject("}},
				Evidence:  []string{plan.Evidence},
			},
			{
				Candidate: "analyze-1/2",
				Summary:   "splitSubmissionTarget and splitSubmissionArguments enforce receipt provenance before granting local repair.",
				Locations: []codeLocation{
					{Path: framingFile, Side: "new", Match: "func splitSubmissionTarget("},
					{Path: framingFile, Side: "new", Match: "func (c *Coordinator) splitSubmissionArguments("},
				},
				Evidence: []string{plan.Evidence},
			},
		},
	}
	view := testIntegrationView(t, storeDir, scope, plan, intReport, d.SourceIDs)
	if err := bindDiscovery(view, scope, &d); err != nil {
		t.Fatalf("bindDiscovery: %v", err)
	}

	verifyDir := t.TempDir()
	verifyCounts := map[string]int{}
	ctxRes, err := prepareFindingContext(t.Context(), verifyDir, scope, d.Changes, d.Candidates, "ollama/glm", makeRun(verifyCounts), d.Budget, d.Sources)
	if err != nil {
		t.Fatalf("prepareFindingContext: %v", err)
	}

	// Case 2's truncatedPayloadObject was already verified in discovery.Sources;
	// Case 3 adds splitSubmissionTarget & splitSubmissionArguments from framingFile,
	// so framingFile is fetched at most once during verification and candidateFile once.
	if verifyCounts[candidateFile] != 1 || verifyCounts[framingFile] != 1 {
		t.Fatalf("unexpected verification fetch counts = %+v, want 1 per file", verifyCounts)
	}

	fPlan := ctxRes.Outputs["finding_plan"].(findingPlan)
	plannedByID := map[string]plannedFinding{}
	for _, batch := range fPlan.Batches {
		for id, planned := range batch {
			plannedByID[id] = planned
		}
	}

	// Case 1: nil base anchored at line 142 (no_matching_changed_line), refuted via line 141 counter-evidence.
	p0 := plannedByID["analyze-1/0"]
	if p0.Complete || !p0.CounterEvidenceVerified {
		t.Fatalf("case 1 planned = %+v, want Complete=false CounterEvidenceVerified=true", p0)
	}
	fc0 := readFindingContextArtifact(t, verifyDir, ctxRes, p0.ArtifactID)
	if fc0.Change.GapKind != gapNoMatchingLine || len(fc0.CounterEvidence) != 1 || len(fc0.CounterEvidence[0].Excerpts) != 1 {
		t.Fatalf("case 1 context = %+v", fc0)
	}
	ce0 := fc0.CounterEvidence[0]
	if ce0.Opinion == "" || len(ce0.Evidence) != 1 || ce0.Evidence[0] != plan.Evidence || ce0.Excerpts[0].SHA != fixtureHead || !strings.Contains(ce0.Excerpts[0].Text, "if base != nil") {
		t.Fatalf("case 1 counter_evidence = %+v", ce0)
	}

	// Case 2: truncatedPayloadObject reused from discovery.Sources and not duplicated in Inherited.
	p1 := plannedByID["analyze-1/1"]
	if !p1.Complete || !p1.CounterEvidenceVerified {
		t.Fatalf("case 2 planned = %+v, want Complete=true CounterEvidenceVerified=true", p1)
	}
	fc1 := readFindingContextArtifact(t, verifyDir, ctxRes, p1.ArtifactID)
	if len(fc1.CounterEvidence) != 1 || !strings.Contains(fc1.CounterEvidence[0].Excerpts[0].Text, "func truncatedPayloadObject(") {
		t.Fatalf("case 2 missing truncatedPayloadObject excerpt: %+v", fc1.CounterEvidence)
	}
	for _, inh := range fc1.Inherited {
		if strings.Contains(inh.Text, "func truncatedPayloadObject(") {
			t.Fatalf("case 2 duplicated truncatedPayloadObject in Inherited: %+v", inh)
		}
	}

	// Case 3: splitSubmissionTarget and splitSubmissionArguments both delivered in CounterEvidence.
	p2 := plannedByID["analyze-1/2"]
	if !p2.Complete || !p2.CounterEvidenceVerified {
		t.Fatalf("case 3 planned = %+v, want Complete=true CounterEvidenceVerified=true", p2)
	}
	fc2 := readFindingContextArtifact(t, verifyDir, ctxRes, p2.ArtifactID)
	if len(fc2.CounterEvidence) != 1 || len(fc2.CounterEvidence[0].Excerpts) != 2 ||
		!strings.Contains(fc2.CounterEvidence[0].Excerpts[0].Text, "func splitSubmissionTarget(") ||
		!strings.Contains(fc2.CounterEvidence[0].Excerpts[1].Text, "func (c *Coordinator) splitSubmissionArguments(") {
		t.Fatalf("case 3 missing splitSubmission excerpts: %+v", fc2.CounterEvidence)
	}

	// Verify that Candidate JSON omits CounterEvidence so initial claim and integration opinion stay distinct.
	raw0, err := json.Marshal(fc0)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw0, &decoded); err != nil {
		t.Fatal(err)
	}
	if _, leaked := decoded["candidate"].(map[string]any)["counter_evidence"]; leaked {
		t.Fatal("candidate leaked integration counter_evidence")
	}
	if _, ok := decoded["counter_evidence"]; !ok {
		t.Fatal("findingContext omitted top-level counter_evidence")
	}

	// Independent verifier decisions: Case 1 cannot become actionable on incomplete anchor,
	// and all three cases can be refuted and rendered under Refuted candidates.
	if validFindingDecision(findingDecision{
		ID: "analyze-1/0", Disposition: "actionable", Title: "t", Trigger: "g", Impact: "i", Reason: "r", Evidence: []string{p0.ArtifactID},
	}, p0) {
		t.Fatal("accepted actionable decision on incomplete anchor")
	}
	decisions := map[string]findingDecision{
		"analyze-1/0": {ID: "analyze-1/0", Disposition: "refuted", Reason: "Line 141 checks base != nil before deep-equal comparison.", Evidence: []string{p0.ArtifactID}},
		"analyze-1/1": {ID: "analyze-1/1", Disposition: "refuted", Reason: "truncatedPayloadObject excludes compiled.claimsProjection != nil.", Evidence: []string{p1.ArtifactID}},
		"analyze-1/2": {ID: "analyze-1/2", Disposition: "refuted", Reason: "splitSubmissionTarget and splitSubmissionArguments verify receipt provenance.", Evidence: []string{p2.ArtifactID}},
	}
	for id, dec := range decisions {
		if !validFindingDecision(dec, plannedByID[id]) {
			t.Fatalf("rejected valid refuted decision for %s", id)
		}
	}
	finished, err := finishDecisions(scope, d, decisions)
	if err != nil {
		t.Fatalf("finishDecisions: %v", err)
	}
	outputs := finished.Outputs["review_completion"].(map[string]any)
	report := outputs["report"].(string)
	detail := outputs["detail_report"].(string)
	if !strings.Contains(report, "No actionable findings confirmed.") ||
		!strings.Contains(report, "Refuted candidates: 3") ||
		strings.Contains(report, "Nil base dereference") ||
		strings.Contains(report, "Truncated input bypasses") ||
		strings.Contains(report, "Split repair bypasses") {
		t.Fatalf("unexpected default rendered report:\n%s", report)
	}
	if !strings.Contains(detail, "### Refuted candidates (3)") ||
		!strings.Contains(detail, "Nil base dereference") ||
		!strings.Contains(detail, "Truncated input bypasses") ||
		!strings.Contains(detail, "Split repair bypasses") ||
		!strings.Contains(detail, p0.ArtifactID) ||
		!strings.Contains(detail, p1.ArtifactID) ||
		!strings.Contains(detail, p2.ArtifactID) {
		t.Fatalf("unexpected detail rendered report:\n%s", detail)
	}
}

func TestCounterEvidenceAssociationAndStaleControls(t *testing.T) {
	scope := prScope{
		Requested:        target{Action: operationReview, Repository: "kjelly/hufu", Number: 197},
		URL:              "https://github.com/kjelly/hufu/pull/197",
		HeadSHA:          fixtureHead,
		BaseSHA:          fixtureBase,
		EvidenceParts:    2,
		ResponseLanguage: "en",
	}

	t.Run("ignores unknown or new candidate ids and rejects unassigned evidence", func(t *testing.T) {
		plan := discoveryPlan{Head: fixtureHead, Base: fixtureBase, Manifest: "manifest", Evidence: "ev-1"}
		d := discoveryResults{
			Candidates: []reviewCandidate{
				{ID: "a/0", Model: "m1", Item: finding{Path: "a.go", Side: "new", Line: "10", Severity: "warning", Summary: "claim a"}},
			},
		}
		if err := bindCounterEvidence(d.Candidates, plan, "int-1", []integrationCounterEvidence{
			{Candidate: "a/0", Summary: "bad evidence", Locations: []codeLocation{{Path: "a.go", Side: "new", Line: "10"}}, Evidence: []string{"other-ev"}},
		}); err == nil {
			t.Fatal("accepted unassigned evidence key")
		}
		if err := bindCounterEvidence(d.Candidates, plan, "int-1", []integrationCounterEvidence{
			{Candidate: "missing/9", Summary: "wrong id", Locations: []codeLocation{{Path: "a.go", Side: "new", Line: "10"}}, Evidence: []string{"ev-1"}},
			{Candidate: "new/0", Summary: "new finding id", Locations: []codeLocation{{Path: "a.go", Side: "new", Line: "10"}}, Evidence: []string{"ev-1"}},
		}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(d.Candidates[0].CounterEvidence) != 0 {
			t.Fatalf("attached counter-evidence to wrong candidate: %+v", d.Candidates[0].CounterEvidence)
		}
	})

	t.Run("misassociated counter-evidence stays separate from claim and does not auto-refute", func(t *testing.T) {
		changes := []changedFile{
			{Path: "a.go", Status: "modified", Patch: "@@ -1,2 +1,4 @@\n package main\n+func bugA(x *int) int {\n+\treturn *x\n+}"},
			{Path: "b.go", Status: "modified", Patch: "@@ -1,2 +1,4 @@\n package main\n+func safeB(x *int) int {\n+\tif x == nil { return 0 }\n+\treturn *x\n+}"},
		}
		candidates := []reviewCandidate{
			{
				ID:    "a/0",
				Model: "ollama/minimax",
				Item:  finding{Path: "a.go", Side: "new", Line: "3", Severity: "error", Summary: "Nil dereference in bugA"},
				CounterEvidence: []candidateCounterEvidence{{
					SourceTaskID: "int-1",
					Summary:      "Claims safeB checks x == nil (actually describes b.go, not a.go).",
					Locations:    []codeLocation{{Path: "b.go", Side: "new", Match: "func safeB("}},
					Evidence:     []string{"sha256-ev"},
				}},
			},
		}
		verifyDir := t.TempDir()
		res, err := prepareFindingContext(t.Context(), verifyDir, scope, changes, candidates, "ollama/glm",
			func(_ context.Context, _ string, args []string) ([]byte, error) {
				if strings.Contains(args[len(args)-1], "b.go") {
					return fixtureFileResponse("b.go", "package main\nfunc safeB(x *int) int {\n\tif x == nil { return 0 }\n\treturn *x\n}\n"), nil
				}
				return fixtureFileResponse("a.go", "package main\nfunc bugA(x *int) int {\n\treturn *x\n}\n"), nil
			}, lookupBudget{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		planned := res.Outputs["finding_plan"].(findingPlan).Batches["finding-batch-1"]["a/0"]
		fc := readFindingContextArtifact(t, verifyDir, res, planned.ArtifactID)
		if fc.Candidate.Item.Path != "a.go" || len(fc.CounterEvidence) != 1 || fc.CounterEvidence[0].Excerpts[0].Location.Path != "b.go" ||
			!strings.Contains(fc.CounterEvidence[0].Opinion, "safeB") {
			t.Fatalf("unexpected separated context: %+v", fc)
		}
		dec := findingDecision{
			ID: "a/0", Disposition: "actionable",
			Title: "Nil dereference in bugA", Trigger: "bugA(nil)", Impact: "Panics in a.go:3",
			Reason: "Counter-evidence targets b.go:safeB, whereas raw a.go:2-4 still dereferences x without a guard.", Evidence: []string{planned.ArtifactID},
		}
		if !validFindingDecision(dec, planned) {
			t.Fatal("verifier could not override misassociated counter-evidence with actionable")
		}
	})

	t.Run("stale inherited SHA rejected and stale match fails counter-evidence check", func(t *testing.T) {
		dir := t.TempDir()
		store := t.TempDir()
		stale := integrationEvidence{
			URL: scope.URL, Head: fixtureHead, Base: fixtureBase,
			Excerpts: []sourceExcerpt{{
				Location: codeLocation{Path: "a.go", Side: "new", Line: "1"},
				SHA:      fixtureBase, // stale: new side must match HeadSHA
				First:    1, Last: 1, Text: "func guard() {}\n",
			}},
		}
		raw, _ := json.Marshal(stale)
		art, err := writeArtifact(dir, "discovery.json", "github_pr_discovery", "stale", raw)
		if err != nil {
			t.Fatal(err)
		}
		copyArtifactsToStore(t, dir, store, []artifact{art})
		if _, err := verifiedDiscoverySources(store, discoveryPlan{SourceCount: 1, Evidence: art.ID}, scope, false); err == nil {
			t.Fatal("accepted stale SHA in discovery source")
		}

		// Missing match at pinned HeadSHA yields a gapped excerpt and CounterEvidenceVerified=false.
		changes := []changedFile{{Path: "a.go", Status: "modified", Patch: "@@ -1,1 +1,2 @@\n+func anchor() {}\n func keep() {}"}}
		candidates := []reviewCandidate{{
			ID:    "a/0",
			Model: "m1",
			Item:  finding{Path: "a.go", Side: "new", Line: "2", Severity: "warning", Summary: "claim"},
			CounterEvidence: []candidateCounterEvidence{{
				SourceTaskID: "int-1",
				Summary:      "Claims nonexistentGuard protects line 2",
				Locations:    []codeLocation{{Path: "a.go", Side: "new", Match: "func nonexistentGuard("}},
				Evidence:     []string{art.ID},
			}},
		}}
		verifyDir := t.TempDir()
		res, err := prepareFindingContext(t.Context(), verifyDir, scope, changes, candidates, "ollama/glm",
			func(_ context.Context, _ string, _ []string) ([]byte, error) {
				return fixtureFileResponse("a.go", "func anchor() {}\nfunc keep() {}\n"), nil
			}, lookupBudget{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		planned := res.Outputs["finding_plan"].(findingPlan).Batches["finding-batch-1"]["a/0"]
		if planned.CounterEvidenceVerified {
			t.Fatal("marked missing counter-evidence match as verified")
		}
		fc := readFindingContextArtifact(t, verifyDir, res, planned.ArtifactID)
		if fc.CounterEvidence[0].Excerpts[0].Gap == "" {
			t.Fatal("expected gap on missing counter-evidence match")
		}
		if validFindingDecision(findingDecision{
			ID: "a/0", Disposition: "refuted", Reason: "claims guard", Evidence: []string{planned.ArtifactID},
		}, planned) {
			t.Fatal("accepted refuted decision without verified counter-evidence")
		}
	})

	t.Run("redacted counter-evidence is withheld without leaking secret", func(t *testing.T) {
		const token = "gho_" + "abcdefghijklmnopqrstuvwx0123456789ABCDEF"
		changes := []changedFile{{Path: "a.go", Status: "modified", Patch: "@@ -1,1 +1,2 @@\n+func anchor() {}\n func keep() {}"}}
		candidates := []reviewCandidate{{
			ID:    "a/0",
			Model: "m1",
			Item:  finding{Path: "a.go", Side: "new", Line: "2", Severity: "warning", Summary: "claim"},
			CounterEvidence: []candidateCounterEvidence{{
				SourceTaskID: "int-1",
				Summary:      "Claims secret.txt refutes claim",
				Locations:    []codeLocation{{Path: "secret.txt", Side: "new", Line: "1"}},
				Evidence:     []string{"sha256-ev"},
			}},
		}}
		verifyDir := t.TempDir()
		res, err := prepareFindingContext(t.Context(), verifyDir, scope, changes, candidates, "ollama/glm",
			func(_ context.Context, _ string, args []string) ([]byte, error) {
				if strings.Contains(args[len(args)-1], "secret.txt") {
					return fixtureFileResponse("secret.txt", "token="+token+"\n"), nil
				}
				return fixtureFileResponse("a.go", "func anchor() {}\nfunc keep() {}\n"), nil
			}, lookupBudget{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		planned := res.Outputs["finding_plan"].(findingPlan).Batches["finding-batch-1"]["a/0"]
		if planned.CounterEvidenceVerified {
			t.Fatal("withheld counter-evidence marked verified")
		}
		fc := readFindingContextArtifact(t, verifyDir, res, planned.ArtifactID)
		raw, _ := json.Marshal(fc)
		if strings.Contains(string(raw), token) || fc.CounterEvidence[0].Excerpts[0].Gap == "" {
			t.Fatalf("leaked credential or missed gap: %s", raw)
		}
	})

	t.Run("integrator misjudgment keeps real defect actionable", func(t *testing.T) {
		changes := []changedFile{{Path: "handler.go", Status: "modified", Patch: "@@ -1,2 +1,4 @@\n package main\n+func handle(x *int) int {\n+\treturn *x\n+}"}}
		for _, tc := range []struct {
			name string
			loc  codeLocation
		}{
			{name: "unrelated resolved helper", loc: codeLocation{Path: "handler.go", Side: "new", Line: "4"}},
			{name: "missing counter-evidence target", loc: codeLocation{Path: "handler.go", Side: "new", Match: "func missingGuard("}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				candidates := []reviewCandidate{{
					ID:    "a/0",
					Model: "ollama/minimax",
					Item:  finding{Path: "handler.go", Side: "new", Line: "3", Severity: "error", Summary: "Unchecked nil dereference in handle"},
					CounterEvidence: []candidateCounterEvidence{{
						SourceTaskID: "int-1",
						Summary:      "Integrator mistakenly claims x is always non-nil",
						Locations:    []codeLocation{tc.loc},
						Evidence:     []string{"sha256-ev"},
					}},
				}}
				d := discoveryResults{Changes: changes, Candidates: candidates}
				verifyDir := t.TempDir()
				res, err := prepareFindingContext(t.Context(), verifyDir, scope, changes, candidates, "ollama/glm",
					func(_ context.Context, _ string, _ []string) ([]byte, error) {
						return fixtureFileResponse("handler.go", "package main\nfunc handle(x *int) int {\n\treturn *x\n}\nfunc helper() {}\n"), nil
					}, lookupBudget{}, nil)
				if err != nil {
					t.Fatal(err)
				}
				planned := res.Outputs["finding_plan"].(findingPlan).Batches["finding-batch-1"]["a/0"]
				if !planned.Complete {
					t.Fatalf("counter-evidence affected Complete=%t on complete anchor", planned.Complete)
				}
				dec := findingDecision{
					ID: "a/0", Disposition: "actionable",
					Title: "Unchecked nil pointer dereference in handle", Trigger: "handle(nil) is called", Impact: "Process panics at handler.go:3",
					Reason: "Raw source at handler.go:2-4 shows no nil guard; integration opinion is incorrect.", Evidence: []string{planned.ArtifactID},
				}
				if !validFindingDecision(dec, planned) {
					t.Fatal("rejected actionable decision despite complete anchor")
				}
				finished, err := finishDecisions(scope, d, map[string]findingDecision{"a/0": dec})
				if err != nil {
					t.Fatal(err)
				}
				report := finished.Outputs["review_completion"].(map[string]any)["report"].(string)
				if !strings.Contains(report, "## Actionable findings") || !strings.Contains(report, "Unchecked nil pointer dereference in handle") {
					t.Fatalf("unexpected report:\n%s", report)
				}
			})
		}
	})
}

func TestIntegrationCounterEvidenceSchemaAndPrompts(t *testing.T) {
	schema, err := jsonschema.NewCompiler().Compile("../schemas/integration-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	valid := map[string]any{
		"report":      "Checked cross-shard guard.",
		"findings":    []any{},
		"limitations": []any{},
		"counter_evidence": []any{
			map[string]any{
				"candidate": "analyze-1/0",
				"summary":   "Line 141 checks base != nil before deep comparison.",
				"locations": []any{map[string]any{"path": "internal/team/result_candidate.go", "side": "new", "line": 141}},
				"evidence":  []any{"ev_123"},
			},
		},
	}
	if err := schema.Validate(valid); err != nil {
		t.Fatalf("valid payload rejected: %v", err)
	}
	for name, bad := range map[string]map[string]any{
		"missing candidate": {"summary": "s", "locations": []any{map[string]any{"path": "a.go", "side": "new", "line": 1}}, "evidence": []any{"e"}},
		"empty locations":   {"candidate": "a/0", "summary": "s", "locations": []any{}, "evidence": []any{"e"}},
		"missing evidence":  {"candidate": "a/0", "summary": "s", "locations": []any{map[string]any{"path": "a.go", "side": "new", "line": 1}}},
		"extra field":       {"candidate": "a/0", "summary": "s", "locations": []any{map[string]any{"path": "a.go", "side": "new", "line": 1}}, "evidence": []any{"e"}, "extra": true},
	} {
		t.Run(name, func(t *testing.T) {
			doc := map[string]any{"report": "ok", "findings": []any{}, "limitations": []any{}, "counter_evidence": []any{bad}}
			if schema.Validate(doc) == nil {
				t.Fatalf("invalid counter_evidence accepted: %s", name)
			}
		})
	}

	intPrompt, err := os.ReadFile("../integrator.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(intPrompt), "structured_payload.counter_evidence") {
		t.Fatal("integrator prompt missing counter_evidence guidance")
	}
	verPrompt, err := os.ReadFile("../finding-verifier.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"counter_evidence[].integration_opinion", "counter_evidence[].excerpts", "no_matching_changed_line"} {
		if !strings.Contains(string(verPrompt), want) {
			t.Fatalf("finding-verifier prompt missing %q", want)
		}
	}
}
