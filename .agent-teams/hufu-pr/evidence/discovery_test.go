package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestDiscoveryWithNoCandidate(t *testing.T) {
	reader, calls := fixtureReader(nil, []sourceStep{{raw: fixtureFileResponse("caller.go", "invoke()\n")}}, sourceLimits{})
	scope := reader.scope
	scope.EvidenceParts = 1
	d := discoveryResults{Parts: []discoveryPart{{Report: "trace caller"}}}
	dir := t.TempDir()
	result, err := prepareDiscovery(t.Context(), dir, scope, d, reader.run)
	if err != nil || len(result.Artifacts) != 0 || result.Outputs["integration_required"] != false {
		t.Fatalf("empty review: %+v %v", result, err)
	}
	a := codeLocation{Path: "caller.go", Side: "new", Line: "1.0"}
	b := a
	b.Line = "1e0"
	d.Parts[0].Requests = []codeLocation{a, b}
	result, err = prepareDiscovery(t.Context(), dir, scope, d, reader.run)
	if err != nil {
		t.Fatal(err)
	}
	plan := result.Outputs["discovery_plan"].(discoveryPlan)
	if calls[1] != 1 || plan.Budget.Requests != 1 || plan.Budget.Files != 1 || plan.Budget.Remaining > sourceTimeBudget || plan.Budget.Remaining < sourceTimeBudget/2 {
		t.Fatalf("shared budget: %+v, calls %v", plan, *calls)
	}
	data, err := os.ReadFile(filepath.Join(dir, "discovery.json"))
	var input integrationEvidence
	if err != nil || json.Unmarshal(data, &input) != nil || len(input.Excerpts) != 1 || !strings.Contains(input.Excerpts[0].Text, "invoke()") {
		t.Fatalf("missing caller: %s %v", data, err)
	}
	scope.Requested.Action = "summarize"
	if needsIntegration(scope, d) {
		t.Error("summary triggered integration")
	}
}

func TestDiscoveryBoundedAcrossParts(t *testing.T) {
	reader, calls := fixtureReader(nil, nil, sourceLimits{})
	scope := reader.scope
	scope.EvidenceParts = maxReviewParts
	d := discoveryResults{}
	if !needsIntegration(scope, d) {
		t.Fatal("split review skipped integration")
	}
	for i := 0; i < 2*maxReviewParts; i++ {
		d.Parts = append(d.Parts, discoveryPart{Part: fmt.Sprint(i), Report: strings.Repeat("字<&", 1000), Requests: []codeLocation{
			{Path: fmt.Sprintf("../%d", i), Side: "new", Line: "1"}, {Path: "../last", Side: "new", Line: "2"},
		}})
	}
	dir := t.TempDir()
	_, err := prepareDiscovery(t.Context(), dir, scope, d, reader.run)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "discovery.json"))
	var input integrationEvidence
	if err != nil || json.Unmarshal(data, &input) != nil || len(data) > maxReviewPartBytes || input.Clipped != len(d.Parts) || len(input.Parts) != len(d.Parts) || input.Missing != len(d.Parts)+1 || len(input.Excerpts) != discoveryLookupLimit || input.Excerpts[1].Location.Path != "../1" || *calls != [2]int{} {
		t.Fatalf("bad handoff: %d bytes, clipped=%d missing=%d reads=%v %v", len(data), input.Clipped, input.Missing, *calls, err)
	}
}

func TestDiscoveryKeepsDistinctLimitations(t *testing.T) {
	scope := prScope{Requested: target{Action: operationReview}, ChangedFiles: 1, ResponseLanguage: "en"}
	const token = "gho_" + "abcdefghijklmnopqrstuvwx0123456789ABCDEF"
	_, _, _, err := prepareReviewEvidence(&scope, pullRequest{}, [][]changedFile{{{Path: "sample.txt", Status: "added", Additions: 1, Patch: "@@ -0,0 +1 @@\n+" + token}}})
	if err != nil || len(scope.Gaps) != 1 || scope.GapFacts[0].Kind != gapPatchRedaction {
		t.Fatalf("patch-only masking: %+v %v", scope.Gaps, err)
	}
	d := discoveryResults{Limitations: []string{"Same masking", "Another wording", "Different path", "Different   path", strings.Repeat("x", 6000)}}
	err = mergeNotes(scope, &d, []duplicateNote{{"2.0", "1"}, {"3", "1e0"}, {"4", "2"}, {"6", "1"}})
	if err != nil {
		t.Fatal(err)
	}
	limits, err := boundedReportLimitations(scope, d, 0, 0)
	if err != nil || len(limits) != 3 || limits[0] != scope.Gaps[0] || limits[1] != "Different path" || len(limits[2]) != 6000 {
		t.Fatalf("lost distinct or invisible limitation: %d %v", len(limits), err)
	}
}

func TestDiscoveryRequiresBothCollectorReceiptsWithoutIntegration(t *testing.T) {
	scope := prScope{Requested: target{Action: operationReview}, EvidenceParts: 1}
	var view reviewSourceView
	if err := json.Unmarshal([]byte(`{"tasks":[
 {"ID":"first","contract_id":"prepare-discovery","verified_outputs":true,"evidence_from":["part"],"typed_result":{"runtime_outputs":{"integration_required":false}}},
 {"ID":"second","contract_id":"prepare-followup","verified_outputs":true,"evidence_from":["part","first"],"typed_result":{"runtime_outputs":{"integration_required":false}}}
 ]}`), &view); err != nil {
		t.Fatal(err)
	}
	d := discoveryResults{SourceIDs: []string{"part"}}
	if err := bindDiscovery(view, scope, &d); err != nil || !sameReviewSources(d.SourceIDs, []string{"part", "first", "second"}) {
		t.Fatalf("collector chain: %v, %v", d.SourceIDs, err)
	}
	view.Tasks[1].EvidenceFrom = []string{"part"}
	if bindDiscovery(view, scope, &discoveryResults{SourceIDs: []string{"part"}}) == nil {
		t.Fatal("accepted a second collector that omitted its predecessor")
	}
}

func TestDiscoveryBindsFrozenIntegration(t *testing.T) {
	scope := prScope{Requested: target{Action: operationReview}, URL: "pr", HeadSHA: fixtureHead, BaseSHA: fixtureBase, EvidenceParts: 2, ResponseLanguage: "en"}
	var view reviewSourceView
	err := json.Unmarshal([]byte(fmt.Sprintf(`{"tasks":[
 {"ID":"prepare","contract_id":"prepare-discovery","verified_outputs":true,"evidence_from":["part"],"typed_result":{"runtime_outputs":{"integration_required":true,"discovery_plan":{"head":%q,"base":%q,"manifest":"manifest","evidence":"input","missing":1}}}},
 {"ID":"integrate","contract_id":"integrate-pr","verified_result":true,"evidence_from":["prepare"],"workset_binding":{"item_key":"integration","source_artifact_id":"manifest","source_artifact":{"task_id":"prepare"},"bindings":{"pr_url":"pr","report_language":"en"}},"typed_result":{"structured_payload":{"value":{"report":"review","findings":[{"summary":"cross-file","evidence":["input"]}]}}}}
 ]}`, fixtureHead, fixtureBase)), &view)
	if err != nil {
		t.Fatal(err)
	}
	d := discoveryResults{SourceIDs: []string{"part"}}
	if err := bindIntegration(view, scope, &d, false); err != nil || len(d.Candidates) != 1 || len(d.CollectionGaps) != 1 {
		t.Fatalf("valid integration: %+v %v", d, err)
	}
	view.Tasks[1].Binding.SourceArtifactID = "unrelated"
	if bindDiscovery(view, scope, &discoveryResults{SourceIDs: []string{"part"}}) == nil {
		t.Fatal("accepted a different workset")
	}
}

func TestIntegrationIncludesFrozenDiffAndTypedImpacts(t *testing.T) {
	scope := prScope{Requested: target{Action: operationReview}, EvidenceParts: 2, HeadSHA: fixtureHead, BaseSHA: fixtureBase, ChangedFiles: 2}
	const token = "gho_" + "abcdefghijklmnopqrstuvwx0123456789ABCDEF"
	_, _, changes, err := prepareReviewEvidence(&scope, pullRequest{}, [][]changedFile{{
		{Path: "a.go", Status: "added", Additions: 1, Patch: "@@ -0,0 +1 @@\n+call(" + token + ")"},
		{Path: "b.go", Status: "added", Additions: 1, Patch: "@@ -0,0 +1 @@\n+func call() {}"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	d := discoveryResults{Changes: changes, Parts: []discoveryPart{{Report: "producer"}, {Report: "consumer"}}}
	d.addLimitations(scope, []reviewLimitation{{gapPatchRedaction, "cannot compare literal"}, {gapPatchRedaction, "cannot   compare literal"}, {gapPatchRedaction, "fixture input unknown"}, {"other", "separate concern"}})
	dir := t.TempDir()
	result, err := prepareDiscovery(t.Context(), dir, scope, d, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, result.Artifacts[0].Path))
	var input integrationEvidence
	if err != nil || json.Unmarshal(raw, &input) != nil || len(input.Diff) != 2 || strings.Contains(string(raw), token) || !strings.Contains(string(raw), "func call()") || !strings.Contains(string(raw), "[REDACTED]") {
		t.Fatalf("expected both masked diffs: %v", err)
	}
	limits, err := boundedReportLimitations(scope, d, 0, 0)
	if err != nil || len(limits) != 2 || limits[0] != scope.Gaps[0]+" · cannot compare literal · fixture input unknown" || limits[1] != "separate concern" {
		t.Fatalf("limits %v %v", limits, err)
	}
}

func TestIntegrationDiffSamplingKeepsWholeLines(t *testing.T) {
	var changes []changedFile
	for i := 0; i < 40; i++ {
		changes = append(changes, changedFile{Path: fmt.Sprint(i), Patch: "@@ -0,0 +1,500 @@\n" + strings.Repeat("+跨檔案<&\n", 500)})
	}
	diff, missing := diffExcerpts(changes)
	encoded, err := json.Marshal(diff)
	if err != nil || len(encoded) > maxIntegrationDiffBytes || missing != 40 || len(diff) != 32 || diff[0].Path != "0" || diff[len(diff)-1].Path != "39" {
		t.Fatalf("diff=%d missing=%d bytes=%d", len(diff), missing, len(encoded))
	}
	for _, item := range diff {
		if !item.Clipped || !strings.HasSuffix(item.Patch, "\n") {
			t.Fatal(item)
		}
	}
}

func TestCrossFileIndexUsesActualGoDeclarations(t *testing.T) {
	index := crossFileIndex([]changedFile{{Path: "consumer.go", Patch: "+  c.handle()\n-func legacy() {}"}, {Path: "producer.go", Patch: "@@ -1 +1 @@ func (c *Coordinator) handle(value string) {\n+func helper() {}\n+func TestHelper(t *testing.T) {}"}})
	lines := strings.Split(strings.TrimSpace(index), "\n")
	if len(lines) != 3 || strings.Contains(index, "legacy") || strings.Contains(index, "consumer.go") {
		t.Fatalf("index %q", index)
	}
	for i, want := range []string{"func (c *Coordinator) handle(", "func helper("} {
		var loc codeLocation
		if json.Unmarshal([]byte(lines[i+1]), &loc) != nil || loc.Match != want || loc.Path != "producer.go" || loc.Side != "new" {
			t.Fatalf("locator %+v", loc)
		}
	}
}

func TestIntegrationFollowupKeepsQuestionsAndPriorCandidates(t *testing.T) {
	reader, _ := fixtureReader(nil, []sourceStep{{raw: fixtureFileResponse("caller.go", "invoke()\n")}}, sourceLimits{})
	dir := t.TempDir()
	d := discoveryResults{Followup: true, Budget: lookupBudget{Requests: 1, Files: 1, Remaining: sourceTimeBudget},
		Integration:   strings.Repeat("x", 2600) + "What does invoke do?",
		Supplemental:  []integrationRequest{{Path: "caller.go", Line: "1", Side: "new", Question: "What does invoke do?"}},
		PriorFindings: []finding{{Path: "caller.go", Side: "new", Line: "1", Summary: "Prior claim", Detail: strings.Repeat("a", 1000)}}}
	result, err := prepareDiscovery(t.Context(), dir, reader.scope, d, reader.run)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, result.Artifacts[0].Path))
	var input integrationEvidence
	plan := result.Outputs["discovery_plan"].(discoveryPlan)
	if err != nil || json.Unmarshal(raw, &input) != nil || plan.Clipped != 1 || input.Clipped != 1 || len(input.Questions) != 1 || input.Questions[0] != "What does invoke do?" || len(input.PriorFindings) != 1 || input.PriorFindings[0].Summary != "Prior claim" || plan.Budget.Requests != 2 || plan.Budget.Files != 2 {
		t.Fatalf("followup handoff: %+v %v", plan, err)
	}
}

func TestIntegrationPreservesUnevenPatches(t *testing.T) {
	changes := []changedFile{{Path: "main.go", Patch: strings.Repeat("+code\n", 6000)}}
	for i := range 20 {
		changes = append(changes, changedFile{Path: fmt.Sprint(i), Patch: "+short\n"})
	}
	diff, missing := diffExcerpts(changes)
	if missing != 0 || len(diff) != len(changes) || diff[0].Patch != changes[0].Patch {
		t.Fatal("clipped patches that fit in aggregate")
	}
}

func TestHypothesesShareLookupWithoutBecomingFindings(t *testing.T) {
	a := codeLocation{Path: "stream.go", Side: "new", Line: "12", Hypothesis: "Can the key be absent?"}
	b := a
	b.Hypothesis = "Who initializes it?"
	parts := []discoveryPart{{Requests: []codeLocation{a}}, {Requests: []codeLocation{b}}}
	loc := discoveryLocations(parts)
	briefs, clipped := integrationBriefs(parts, 2048)
	if len(loc) != 1 || loc[0].Hypothesis != "" || clipped != 0 || !strings.Contains(briefs[0].Summary, a.Hypothesis) || !strings.Contains(briefs[1].Summary, b.Hypothesis) {
		t.Fatal("lost questions or charged a duplicate lookup")
	}
}

func TestDiscoveryFragmentsPreserveEvidence(t *testing.T) {
	data := []byte(strings.Repeat("審查", 16000))
	var joined []byte
	seen := map[string]bool{}
	for i, b := range discoveryFragments(data) {
		header, content, ok := strings.Cut(string(b), "\n")
		if !ok || header != fmt.Sprintf("Discovery fragment %d", i+1) || len(b) > maxReviewPartBytes || !utf8.Valid(b) || seen[string(b)] {
			t.Fatalf("invalid fragment %d", i)
		}
		seen[string(b)] = true
		joined = append(joined, content...)
	}
	if string(joined) != string(data) {
		t.Fatal("lost integration source")
	}
	plan := discoveryPlan{Evidence: "first", Continuations: []string{"second"}}
	if !includesEvidence(plan, "second") || includesEvidence(plan, "unassigned") {
		t.Fatal("wrong discovery evidence membership")
	}
}

func TestDiscoveryKeepsExactRequestBesideOldSideLocator(t *testing.T) {
	first := codeLocation{Path: "caller.go", Side: "new", Match: "func caller("}
	for _, tc := range []struct {
		name    string
		second  codeLocation
		missing int
	}{
		{"verified line", codeLocation{Path: "original.go", Side: "old", Line: "2"}, 0},
		{"ambiguous literal", codeLocation{Path: "original.go", Side: "old", Match: "check()"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader, _ := fixtureReader([]sourceStep{{raw: fixtureComparison(fixtureBase, fixtureMergeBase)}}, []sourceStep{
				{raw: fixtureFileResponse("caller.go", "func caller() {}\n")},
				{raw: fixtureFileResponse("original.go", "check()\nif ok { check() }\n")},
			}, sourceLimits{})
			reader.scope.EvidenceParts = 2
			d := discoveryResults{Parts: []discoveryPart{{Part: "1 of 2", Report: "Other part."}, {Part: "2 of 2", Report: "Trace both checks.", Requests: []codeLocation{first, tc.second}}}}
			dir := t.TempDir()
			if _, err := prepareDiscovery(t.Context(), dir, reader.scope, d, reader.run); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(dir, "discovery.json"))
			var input integrationEvidence
			if err != nil || json.Unmarshal(data, &input) != nil || len(input.Excerpts) != 2 || input.Missing != tc.missing {
				t.Fatalf("unexpected discovery evidence: %s (%v)", data, err)
			}
			a, b := input.Excerpts[0], input.Excerpts[1]
			if a.Location != first || a.SHA != fixtureHead || !strings.Contains(a.Text, "func caller()") || b.Location != tc.second || b.SHA != fixtureMergeBase {
				t.Fatalf("wrong source identity: %+v", input.Excerpts)
			}
			if tc.missing == 0 {
				if b.Gap != "" || !strings.Contains(b.Text, "if ok") {
					t.Fatalf("missing old source: %+v", b)
				}
			} else if b.Gap == "" || b.Text != "" {
				t.Fatalf("ambiguous source silently selected: %+v", b)
			}
		})
	}
}
