package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

func TestTargetedFindingSource(t *testing.T) {
	head, base := strings.Repeat("b", 40), strings.Repeat("a", 40)
	var calls [][]string
	reader := contextReader{
		scope: prScope{Requested: target{Action: operationReview, Repository: "owner/repo", Number: 7}, HeadSHA: head, BaseSHA: base},
		files: map[contextFileKey]contextFile{}, comparisonChecked: true, comparisonBaseSHA: base,
		run: func(_ context.Context, _ string, args []string) ([]byte, error) {
			calls = append(calls, args)
			return []byte(`{"path":"old file.go","type":"file","encoding":"base64","content":"bGluZSAxCmxpbmUgMgo=","size":14}`), nil
		},
	}
	target := codeLocation{Path: "old file.go", Side: "old", Line: "2e0"}
	got := reader.excerpt(t.Context(), target)
	if got.SHA != base || got.First != 1 || got.Last != 2 || got.Gap != "" || got.Text != "line 1\nline 2" {
		t.Fatalf("old-side excerpt: %+v", got)
	}
	target.Line = "3.0"
	if reader.excerpt(t.Context(), target).Gap == "" {
		t.Fatal("out-of-range line was accepted")
	}
	if reader.excerpt(t.Context(), codeLocation{Path: "../outside.go", Side: "new"}).Gap == "" {
		t.Fatal("traversal path was accepted")
	}
	want := [][]string{{"api", "--hostname", "github.com", "--method", "GET", "--include", "repos/owner/repo/contents/old%20file.go?ref=" + base}}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("lookup calls: %v, want %v", calls, want)
	}
	for i := len(reader.files); i < maxContextFiles; i++ {
		reader.files[contextFileKey{path: fmt.Sprint(i), sha: head}] = contextFile{}
	}
	if reader.excerpt(t.Context(), codeLocation{Path: "another.go", Side: "new"}).Gap == "" || len(calls) != 1 {
		t.Fatalf("exhausted request budget allowed a lookup: %v", calls)
	}
}

func TestOldSourceDoesNotUseUnverifiedComparisonBase(t *testing.T) {
	head, base := strings.Repeat("b", 40), strings.Repeat("a", 40)
	calls := 0
	reader := contextReader{
		scope: prScope{Requested: target{Action: operationReview, Repository: "owner/repo", Number: 7}, HeadSHA: head, BaseSHA: base},
		files: map[contextFileKey]contextFile{},
		run: func(_ context.Context, _ string, args []string) ([]byte, error) {
			calls++
			if !strings.Contains(args[len(args)-1], "/compare/"+base+"..."+head) {
				t.Fatalf("unexpected file lookup after comparison mismatch: %v", args)
			}
			return []byte(fmt.Sprintf(`{"base":%q,"merge_base":%q}`, head, base)), nil
		},
	}
	for _, file := range []string{"first.go", "second.go"} {
		excerpt := reader.excerpt(t.Context(), codeLocation{Path: file, Side: "old"})
		if excerpt.Gap == "" || excerpt.SHA != "" {
			t.Fatalf("old excerpt accepted a mismatching comparison: %+v", excerpt)
		}
	}
	if calls != 1 {
		t.Fatalf("attempted %d GitHub comparisons, want 1", calls)
	}
}

func TestFindingDecisionRequiresAssignedEvidence(t *testing.T) {
	for _, test := range []struct {
		name, disposition, ref string
		sourceAvailable, want  bool
	}{
		{"verified single-model claim", "actionable", "assigned", true, true},
		{"direct counterevidence", "refuted", "assigned", true, true},
		{"low consequence", "low_priority", "assigned", true, true},
		{"missing source disclosed", "inconclusive", "assigned", false, true},
		{"claim despite missing source", "actionable", "assigned", false, false},
		{"refutation despite missing source", "refuted", "assigned", false, false},
		{"evidence from a different candidate", "actionable", "other", true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			decision := findingDecision{Disposition: test.disposition, Reason: "Observed source", Title: "Subprocess can hang", Trigger: "Missing timeout", Impact: "Worker hangs", Evidence: []string{test.ref}}
			if got := validFindingDecision(decision, plannedFinding{ArtifactID: "assigned", Complete: test.sourceAvailable}); got != test.want {
				t.Fatalf("decision acceptance = %v, want %v", got, test.want)
			}
		})
	}
}

func TestFindingReportFitsRuntimeOutput(t *testing.T) {
	scope := prScope{Requested: target{Action: operationReview}, URL: "https://github.com/owner/repo/pull/7",
		HeadSHA: strings.Repeat("b", 40), BaseSHA: strings.Repeat("a", 40)}
	var discovery discoveryResults
	decisions := map[string]findingDecision{}
	for i := range 60 {
		id := fmt.Sprint(i)
		path := "dir/a  b.go"
		if i < maxContextFiles {
			path = fmt.Sprintf("%02d", i) + strings.Repeat("<", 1022)
		}
		discovery.Candidates = append(discovery.Candidates, reviewCandidate{
			ID: id, Model: strings.Repeat("<", 160),
			Item: finding{Path: path, Line: "2147483647", Side: "old", Summary: strings.Repeat("<", 200)},
		})
		discovery.Limitations = append(discovery.Limitations, id+strings.Repeat("<", 497))
		decisions[id] = findingDecision{ID: id, Disposition: "actionable", Reason: strings.Repeat("<", 700),
			Title: id + strings.Repeat("<", 195), Trigger: strings.Repeat("<", 500), Impact: strings.Repeat("<", 500),
			Evidence: []string{"artifact:sha256:" + strings.Repeat("a", 64)}}
	}
	report, err := renderFindingReview(scope, discovery, decisions)
	if err != nil || strings.Count(report, "Verification evidence") != 60 {
		t.Fatalf("truncated whole findings: %v", err)
	}
	if !strings.Contains(report, "` dir/a  b.go `:2147483647 (old)") ||
		!strings.Contains(report, "`[1]`:2147483647 (old)") ||
		!strings.Contains(report, "1. ` 00"+strings.Repeat("%3C", 1022)+" `") {
		t.Fatal("report lost an exact path or its anchor")
	}
	data, err := json.MarshalIndent(map[string]any{"review_completion": map[string]any{"passed": true, "report": report}}, "", "  ")
	if err != nil || len(data) >= 256<<10 {
		t.Fatalf("native outputs are %d bytes: %v", len(data), err)
	}
}

func TestCredentialIsWithheldBeforeClippingSource(t *testing.T) {
	const material = "fixture-private-material"
	file := "-----BEGIN PRIVATE KEY-----\n" + strings.Repeat(material+"\n", 48) + "-----END PRIVATE KEY-----\n"
	clipped, _, _ := boundedSource(file, 25)
	if !strings.Contains(clipped, material) || strings.Contains(clipped, "PRIVATE KEY") {
		t.Fatal("fixture does not isolate key material from its delimiters")
	}
	reader := contextReader{files: map[contextFileKey]contextFile{},
		scope: prScope{HeadSHA: strings.Repeat("b", 40), Requested: target{Repository: "owner/repo"}},
		run: func(_ context.Context, _ string, _ []string) ([]byte, error) {
			return json.Marshal(map[string]any{"type": "file", "path": "key.txt", "encoding": "base64",
				"size": len(file), "content": base64.StdEncoding.EncodeToString([]byte(file))})
		},
	}
	if excerpt := reader.excerpt(t.Context(), codeLocation{Path: "key.txt", Side: "new", Line: "25"}); excerpt.Text != "" || excerpt.Gap == "" {
		t.Fatal("source clipping published credential material or omitted the gap")
	}
}

func TestActionableDecisionRequiresVerifiedClaim(t *testing.T) {
	evidence := plannedFinding{Complete: true, ArtifactID: "assigned"}
	decision := findingDecision{Disposition: "actionable", Reason: "Observed source", Evidence: []string{"assigned"}}
	for _, missing := range []string{"title", "trigger", "impact"} {
		t.Run(missing, func(t *testing.T) {
			partial := decision
			partial.Title, partial.Trigger, partial.Impact = "Missing timeout", "Subprocess never exits", "Review cannot complete"
			switch missing {
			case "title":
				partial.Title = ""
			case "trigger":
				partial.Trigger = ""
			case "impact":
				partial.Impact = ""
			}
			if validFindingDecision(partial, evidence) {
				t.Fatal("actionable decision missing required details passed")
			}
		})
	}
}

func TestBlankLineAndEmptySourceExcerpts(t *testing.T) {
	head, base := strings.Repeat("b", 40), strings.Repeat("a", 40)
	makeReader := func(files map[string]string) contextReader {
		return contextReader{
			scope: prScope{Requested: target{Action: operationReview, Repository: "owner/repo", Number: 7}, HeadSHA: head, BaseSHA: base},
			files: map[contextFileKey]contextFile{}, comparisonChecked: true, comparisonBaseSHA: base,
			run: func(_ context.Context, _ string, args []string) ([]byte, error) {
				endpoint := args[len(args)-1]
				path := strings.TrimPrefix(strings.Split(endpoint, "?")[0], "repos/owner/repo/contents/")
				content, ok := files[path]
				if !ok {
					return nil, fmt.Errorf("missing fixture %s", path)
				}
				return json.Marshal(map[string]any{
					"path": path, "type": "file", "encoding": "base64",
					"content": base64.StdEncoding.EncodeToString([]byte(content)),
					"size":    len(content),
				})
			},
		}
	}

	t.Run("changed single blank line succeeds", func(t *testing.T) {
		reader := makeReader(map[string]string{"blank.txt": "\n"})
		excerpt := reader.excerpt(t.Context(), codeLocation{Path: "blank.txt", Side: "new", Line: "1"})
		if excerpt.Gap != "" || excerpt.First != 1 || excerpt.Last != 1 || excerpt.Text != "" || excerpt.SHA != head {
			t.Fatalf("single blank line excerpt = %+v, want valid 1..1 empty text without gap", excerpt)
		}
		change := relevantChange([]changedFile{{Path: "blank.txt", Status: "added", Patch: "@@ -0,0 +1 @@\n+"}}, excerpt)
		if change.Gap != "" || change.Line != 1 || change.Status != "added" {
			t.Fatalf("single blank line change = %+v, want matched line 1", change)
		}
	})

	t.Run("truly empty file fails at line 0 and line 1", func(t *testing.T) {
		reader := makeReader(map[string]string{"empty.txt": ""})
		for _, line := range []json.Number{"", "1"} {
			excerpt := reader.excerpt(t.Context(), codeLocation{Path: "empty.txt", Side: "new", Line: line})
			if excerpt.Gap == "" || excerpt.First != 0 || excerpt.Last != 0 {
				t.Fatalf("empty file (line=%q) excerpt = %+v, want gap and 0..0", line, excerpt)
			}
		}
	})

	t.Run("out of range line on blank file fails", func(t *testing.T) {
		reader := makeReader(map[string]string{"blank.txt": "\n"})
		excerpt := reader.excerpt(t.Context(), codeLocation{Path: "blank.txt", Side: "new", Line: "2"})
		if excerpt.Gap == "" || excerpt.First != 0 || excerpt.Last != 0 {
			t.Fatalf("out-of-range blank line excerpt = %+v, want gap and 0..0", excerpt)
		}
	})
}

func TestFindingReviewAt60CandidateLimit(t *testing.T) {
	head, base := strings.Repeat("b", 40), strings.Repeat("a", 40)
	repo, prNumber := "kjelly/hufu", 62
	requested := target{Action: operationReview, Repository: repo, Number: prNumber}
	scope := prScope{
		Requested: requested, Satisfied: true,
		URL: fmt.Sprintf("https://github.com/%s/pull/%d", repo, prNumber),
		HeadSHA: head, BaseSHA: base, EvidenceParts: 1,
		ReviewModels: []string{"ollama/primary", "ollama/secondary"},
		ResponseLanguage: "en",
	}
	changes := []changedFile{{Path: "source.go", Status: "modified", Additions: 1, Patch: "@@ -1 +1,2 @@\n+subprocess()\n preserve()"}}
	var candidates []reviewCandidate
	var analyzeTasks []reviewSource
	fetchID := "1"
	for modelIndex, model := range scope.ReviewModels {
		taskID := fmt.Sprint(modelIndex + 2)
		var findings []finding
		for i := range 30 {
			f := finding{
				Path: "source.go", Line: "1", Side: "new", Severity: "warning",
				Summary: fmt.Sprintf("Subprocess can run without a timeout (%d)", i+1),
				Detail:  "Missing timeout",
			}
			findings = append(findings, f)
			candidates = append(candidates, reviewCandidate{ID: fmt.Sprintf("%s/%d", taskID, i), Model: model, Item: f})
		}
		rawPayload, err := json.Marshal(map[string]any{"report": model + " report", "findings": findings, "limitations": []string{}})
		if err != nil {
			t.Fatal(err)
		}
		analyzeTasks = append(analyzeTasks, reviewSource{
			ID: taskID, ContractID: "analyze-pr", VerifiedResult: true,
			Binding: &struct {
				SourceArtifactID string            `json:"source_artifact_id"`
				ItemKey          string            `json:"item_key"`
				Bindings         map[string]string `json:"bindings"`
				SourceArtifact   struct {
					TaskID string `json:"task_id"`
				} `json:"source_artifact"`
			}{
				ItemKey: fmt.Sprintf("%s#%d/model-%d", repo, prNumber, modelIndex+1),
				Bindings: map[string]string{
					"pr_url": scope.URL, "pr_action": operationReview,
					"review_model": model, "evidence_part": "1 of 1",
				},
				SourceArtifact: struct {
					TaskID string `json:"task_id"`
				}{TaskID: fetchID},
			},
			Result: &struct {
				Outputs map[string]json.RawMessage `json:"runtime_outputs"`
				Payload *struct {
					Value json.RawMessage `json:"value"`
				} `json:"structured_payload"`
			}{Payload: &struct {
				Value json.RawMessage `json:"value"`
			}{Value: rawPayload}},
		})
	}
	lookups := 0
	ctxOut, err := prepareFindingContext(t.Context(), t.TempDir(), scope, changes, candidates, "ollama/verifier",
		func(_ context.Context, _ string, args []string) ([]byte, error) {
			lookups++
			return []byte(`{"path":"source.go","type":"file","encoding":"base64","size":24,"content":"c3VicHJvY2VzcygpCnByZXNlcnZlKCkK"}`), nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if got := ctxOut.Outputs["finding_count"]; got != 60 {
		t.Fatalf("finding_count = %v, want 60", got)
	}
	if lookups != 1 {
		t.Fatalf("context file lookups = %d, want 1 cached lookup", lookups)
	}
	plan := ctxOut.Outputs["finding_plan"].(findingPlan)
	if len(plan.Batches) != 15 {
		t.Fatalf("verification batches = %d, want 15", len(plan.Batches))
	}
	rawScope, _ := json.Marshal(scope)
	rawCount, _ := json.Marshal(60)
	rawPlan, _ := json.Marshal(plan)
	collectorID := "4"
	view := reviewSourceView{
		Version: 1,
		Tasks: append([]reviewSource{
			{ID: fetchID, ContractID: "fetch-pr", VerifiedOutputs: true, Result: &struct {
				Outputs map[string]json.RawMessage `json:"runtime_outputs"`
				Payload *struct {
					Value json.RawMessage `json:"value"`
				} `json:"structured_payload"`
			}{Outputs: map[string]json.RawMessage{"scope": rawScope}}},
		}, analyzeTasks...),
	}
	view.Tasks = append(view.Tasks, reviewSource{
		ID: collectorID, ContractID: "collect-finding-context", VerifiedOutputs: true,
		EvidenceFrom: []string{fetchID, "2", "3"},
		Result: &struct {
			Outputs map[string]json.RawMessage `json:"runtime_outputs"`
			Payload *struct {
				Value json.RawMessage `json:"value"`
			} `json:"structured_payload"`
		}{Outputs: map[string]json.RawMessage{"finding_count": rawCount, "finding_plan": rawPlan}},
	})
	var finishEvidence []string
	finishEvidence = append(finishEvidence, collectorID)
	for b := 1; b <= 15; b++ {
		key := fmt.Sprintf("finding-batch-%d", b)
		batch := plan.Batches[key]
		var decisions []findingDecision
		for id, planned := range batch {
			num := strings.TrimPrefix(candidates[0].Item.Summary, "Subprocess can run without a timeout ")
			for _, cand := range candidates {
				if cand.ID == id {
					num = strings.TrimPrefix(cand.Item.Summary, "Subprocess can run without a timeout ")
					break
				}
			}
			decisions = append(decisions, findingDecision{
				ID: id, Disposition: "actionable",
				Title:   "Subprocess lacks a timeout " + num,
				Trigger: "The child process never exits",
				Impact:  "The review worker waits indefinitely",
				Reason:  "The subprocess invocation has no timeout",
				Evidence: []string{planned.ArtifactID},
			})
		}
		rawDecisions, _ := json.Marshal(map[string]any{"decisions": decisions})
		verifyID := fmt.Sprint(4 + b)
		finishEvidence = append(finishEvidence, verifyID)
		view.Tasks = append(view.Tasks, reviewSource{
			ID: verifyID, ContractID: "verify-findings", VerifiedResult: true,
			EvidenceFrom: []string{collectorID},
			Binding: &struct {
				SourceArtifactID string            `json:"source_artifact_id"`
				ItemKey          string            `json:"item_key"`
				Bindings         map[string]string `json:"bindings"`
				SourceArtifact   struct {
					TaskID string `json:"task_id"`
				} `json:"source_artifact"`
			}{
				SourceArtifactID: plan.ManifestID, ItemKey: key,
				Bindings: map[string]string{"verifier_model": "ollama/verifier", "report_language": "en"},
				SourceArtifact: struct {
					TaskID string `json:"task_id"`
				}{TaskID: collectorID},
			},
			Result: &struct {
				Outputs map[string]json.RawMessage `json:"runtime_outputs"`
				Payload *struct {
					Value json.RawMessage `json:"value"`
				} `json:"structured_payload"`
			}{Payload: &struct {
				Value json.RawMessage `json:"value"`
			}{Value: rawDecisions}},
		})
	}
	finishID := "20"
	current := reviewSource{ID: finishID, ContractID: "finish-finding-review", EvidenceFrom: finishEvidence}
	view.Tasks = append(view.Tasks, current)
	gotScope, discovery, err := reviewCandidates(view, requested)
	if err != nil {
		t.Fatal(err)
	}
	res, err := completeFindingReview(view, current, gotScope, discovery)
	if err != nil {
		t.Fatal(err)
	}
	assertFinishSourceSelection(t, view, gotScope, discovery, finishEvidence)
	completion := res.Outputs["review_completion"].(map[string]any)
	report := completion["report"].(string)
	if completion["passed"] != true || strings.Count(report, "Verification evidence") != 30 || strings.Count(report, "`sha256-") != 60 {
		t.Fatalf("60-candidate review completion unexpected: passed=%v, findings=%d, evidence=%d",
			completion["passed"], strings.Count(report, "Verification evidence"), strings.Count(report, "`sha256-"))
	}
}

func TestFindingContextLocationSchema(t *testing.T) {
	location := "../schemas/pr-report-v2.json#/properties/findings/items/properties/context/items"
	schema, err := jsonschema.NewCompiler().Compile(location)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name    string
		locator map[string]any
		valid   bool
	}{
		{name: "line", locator: map[string]any{"line": 2}, valid: true},
		{name: "match", locator: map[string]any{"match": "return nil"}, valid: true},
		{name: "both", locator: map[string]any{"line": 2, "match": "return nil"}},
		{name: "missing"},
	} {
		t.Run(test.name, func(t *testing.T) {
			value := map[string]any{"path": "source.go", "side": "new"}
			maps.Copy(value, test.locator)
			if err := schema.Validate(value); (err == nil) != test.valid {
				t.Fatalf("validation error = %v, want valid = %t", err, test.valid)
			}
		})
	}
}

func TestFindingReviewCapsMultiPartCandidatesAboveBatchLimit(t *testing.T) {
	head, base := strings.Repeat("b", 40), strings.Repeat("a", 40)
	repo, prNumber := "kjelly/hufu", 91
	requested := target{Action: operationReview, Repository: repo, Number: prNumber}
	scope := prScope{
		Requested: requested, Satisfied: true,
		URL: fmt.Sprintf("https://github.com/%s/pull/%d", repo, prNumber),
		HeadSHA: head, BaseSHA: base, EvidenceParts: 5,
		ReviewModels:     []string{"ollama/primary", "ollama/secondary"},
		ResponseLanguage: "en",
	}
	changes := []changedFile{{Path: "source.go", Status: "modified", Additions: 1, Patch: "@@ -1 +1,2 @@\n+subprocess()\n preserve()"}}
	fetchID := "1"

	makePayload := func(value any) *struct {
		Value json.RawMessage `json:"value"`
	} {
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return &struct {
			Value json.RawMessage `json:"value"`
		}{Value: raw}
	}

	var analyzeTasks []reviewSource
	var expectedErrorIDs []string
	var collectorEvidence []string
	collectorEvidence = append(collectorEvidence, fetchID)
	nextID := 2
	for part := 1; part <= scope.EvidenceParts; part++ {
		partLabel := evidencePartBinding(part, scope.EvidenceParts)
		for modelIndex, model := range scope.ReviewModels {
			taskID := fmt.Sprint(nextID)
			nextID++
			collectorEvidence = append(collectorEvidence, taskID)
			var findings []finding
			for i := range 30 {
				severity := "info"
				if part == 5 {
					if i < 15 {
						severity = "error"
						expectedErrorIDs = append(expectedErrorIDs, fmt.Sprintf("%s/%d", taskID, i))
					} else {
						severity = "warning"
					}
				}
				findings = append(findings, finding{
					Path: "source.go", Line: "1", Side: "new", Severity: severity,
					Summary: fmt.Sprintf("Part %d %s finding %d", part, severity, i+1),
					Detail:  "Candidate detail",
				})
			}
			analyzeTasks = append(analyzeTasks, reviewSource{
				ID: taskID, ContractID: "analyze-pr", VerifiedResult: true,
				Binding: &struct {
					SourceArtifactID string            `json:"source_artifact_id"`
					ItemKey          string            `json:"item_key"`
					Bindings         map[string]string `json:"bindings"`
					SourceArtifact   struct {
						TaskID string `json:"task_id"`
					} `json:"source_artifact"`
				}{
					ItemKey: fmt.Sprintf("%s#%d/part-%d/model-%d", repo, prNumber, part, modelIndex+1),
					Bindings: map[string]string{
						"pr_url": scope.URL, "pr_action": operationReview,
						"review_model": model, "evidence_part": partLabel,
					},
					SourceArtifact: struct {
						TaskID string `json:"task_id"`
					}{TaskID: fetchID},
				},
				Result: &struct {
					Outputs map[string]json.RawMessage `json:"runtime_outputs"`
					Payload *struct {
						Value json.RawMessage `json:"value"`
					} `json:"structured_payload"`
				}{Payload: makePayload(map[string]any{"report": model + " report", "findings": findings, "limitations": []string{}})},
			})
		}
	}

	rawScope, _ := json.Marshal(scope)
	baseView := reviewSourceView{
		Version: 1,
		Tasks: append([]reviewSource{
			{ID: fetchID, ContractID: "fetch-pr", VerifiedOutputs: true, Result: &struct {
				Outputs map[string]json.RawMessage `json:"runtime_outputs"`
				Payload *struct {
					Value json.RawMessage `json:"value"`
				} `json:"structured_payload"`
			}{Outputs: map[string]json.RawMessage{"scope": rawScope}}},
		}, analyzeTasks...),
	}
	gotScope, discovery, err := reviewCandidates(baseView, requested)
	if err != nil {
		t.Fatal(err)
	}
	if len(discovery.Candidates) != 300 {
		t.Fatalf("discovery candidates = %d, want 300", len(discovery.Candidates))
	}

	ctxOut, err := prepareFindingContext(t.Context(), t.TempDir(), gotScope, changes, discovery.Candidates, "ollama/verifier",
		func(_ context.Context, _ string, args []string) ([]byte, error) {
			return []byte(`{"path":"source.go","type":"file","encoding":"base64","size":24,"content":"c3VicHJvY2VzcygpCnByZXNlcnZlKCkK"}`), nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if got := ctxOut.Outputs["finding_count"]; got != 300 {
		t.Fatalf("finding_count = %v, want 300", got)
	}
	plan := ctxOut.Outputs["finding_plan"].(findingPlan)
	if plan.OmittedCount != 240 {
		t.Fatalf("plan.OmittedCount = %d, want 240", plan.OmittedCount)
	}
	if len(plan.Batches) != 15 || len(plan.Batches) > 63 {
		t.Fatalf("verification batches = %d, want 15 (<= 63)", len(plan.Batches))
	}
	batchedIDs := map[string]bool{}
	for _, batch := range plan.Batches {
		for id := range batch {
			batchedIDs[id] = true
		}
	}
	if len(batchedIDs) != 60 {
		t.Fatalf("batched candidates = %d, want 60", len(batchedIDs))
	}
	for _, errorID := range expectedErrorIDs {
		if !batchedIDs[errorID] {
			t.Fatalf("part-5 error candidate %s was omitted by verification cap", errorID)
		}
	}

	buildCompletionView := func(planOverride findingPlan) (reviewSourceView, reviewSource) {
		rawCount, _ := json.Marshal(300)
		rawPlan, _ := json.Marshal(planOverride)
		collectorID := fmt.Sprint(nextID)
		view := reviewSourceView{Version: 1, Tasks: append([]reviewSource(nil), baseView.Tasks...)}
		view.Tasks = append(view.Tasks, reviewSource{
			ID: collectorID, ContractID: "collect-finding-context", VerifiedOutputs: true,
			EvidenceFrom: collectorEvidence,
			Result: &struct {
				Outputs map[string]json.RawMessage `json:"runtime_outputs"`
				Payload *struct {
					Value json.RawMessage `json:"value"`
				} `json:"structured_payload"`
			}{Outputs: map[string]json.RawMessage{"finding_count": rawCount, "finding_plan": rawPlan}},
		})
		finishEvidence := []string{collectorID}
		for b := 1; b <= len(planOverride.Batches); b++ {
			key := fmt.Sprintf("finding-batch-%d", b)
			batch := planOverride.Batches[key]
			var decisions []findingDecision
			for id, planned := range batch {
				decisions = append(decisions, findingDecision{
					ID: id, Disposition: "actionable",
					Title:   "Verified defect " + id,
					Trigger: "Multi-part review reaches candidate budget",
					Impact:  "Verification completes within max-evidence-sources",
					Reason:  "Verified against frozen source",
					Evidence: []string{planned.ArtifactID},
				})
			}
			verifyID := fmt.Sprint(nextID + b)
			finishEvidence = append(finishEvidence, verifyID)
			view.Tasks = append(view.Tasks, reviewSource{
				ID: verifyID, ContractID: "verify-findings", VerifiedResult: true,
				EvidenceFrom: []string{collectorID},
				Binding: &struct {
					SourceArtifactID string            `json:"source_artifact_id"`
					ItemKey          string            `json:"item_key"`
					Bindings         map[string]string `json:"bindings"`
					SourceArtifact   struct {
						TaskID string `json:"task_id"`
					} `json:"source_artifact"`
				}{
					SourceArtifactID: planOverride.ManifestID, ItemKey: key,
					Bindings: map[string]string{"verifier_model": "ollama/verifier", "report_language": "en"},
					SourceArtifact: struct {
						TaskID string `json:"task_id"`
					}{TaskID: collectorID},
				},
				Result: &struct {
					Outputs map[string]json.RawMessage `json:"runtime_outputs"`
					Payload *struct {
						Value json.RawMessage `json:"value"`
					} `json:"structured_payload"`
				}{Payload: makePayload(map[string]any{"decisions": decisions})},
			})
		}
		current := reviewSource{ID: fmt.Sprint(nextID + len(planOverride.Batches) + 1), ContractID: "finish-finding-review", EvidenceFrom: finishEvidence}
		view.Tasks = append(view.Tasks, current)
		return view, current
	}

	view, current := buildCompletionView(plan)
	if len(current.EvidenceFrom) != 16 {
		t.Fatalf("finish EvidenceFrom = %d, want 16", len(current.EvidenceFrom))
	}
	res, err := completeFindingReview(view, current, gotScope, discovery)
	if err != nil {
		t.Fatal(err)
	}
	completion := res.Outputs["review_completion"].(map[string]any)
	report := completion["report"].(string)
	if completion["passed"] != true || strings.Count(report, "Verification evidence") != 60 ||
		!strings.Contains(report, "verified 60 of 300 discovery candidates (240 unverified)") {
		t.Fatalf("capped completion unexpected: passed=%v, findings=%d, report=%s",
			completion["passed"], strings.Count(report, "Verification evidence"), report)
	}

	tamperedPlan := plan
	tamperedPlan.OmittedCount = 0
	tamperedView, tamperedCurrent := buildCompletionView(tamperedPlan)
	if _, err := completeFindingReview(tamperedView, tamperedCurrent, gotScope, discovery); err == nil {
		t.Fatal("completeFindingReview accepted tampered plan.OmittedCount")
	}

	unselectedPlan := plan
	unselectedBatches := make(map[string]map[string]plannedFinding, len(plan.Batches))
	for k, v := range plan.Batches {
		copied := make(map[string]plannedFinding, len(v))
		maps.Copy(copied, v)
		unselectedBatches[k] = copied
	}
	for id, planned := range unselectedBatches["finding-batch-1"] {
		delete(unselectedBatches["finding-batch-1"], id)
		unselectedBatches["finding-batch-1"]["2/0"] = planned
		break
	}
	unselectedPlan.Batches = unselectedBatches
	unselectedView, unselectedCurrent := buildCompletionView(unselectedPlan)
	if _, err := completeFindingReview(unselectedView, unselectedCurrent, gotScope, discovery); err == nil {
		t.Fatal("completeFindingReview accepted decisions missing a selected candidate")
	}

	t.Run("worst-case 16-part 2-model report fits runtime output limit", func(t *testing.T) {
		worstScope := prScope{
			Requested: target{Action: operationReview}, URL: "https://github.com/owner/repo/pull/91",
			HeadSHA: head, BaseSHA: base, EvidenceParts: 16,
		}
		var worstDiscovery discoveryResults
		worstDecisions := map[string]findingDecision{}
		for i := range 960 {
			id := fmt.Sprintf("task/%d", i)
			path := "dir/a  b.go"
			if i < maxContextFiles {
				path = fmt.Sprintf("%02d", i) + strings.Repeat("<", 1022)
			}
			worstDiscovery.Candidates = append(worstDiscovery.Candidates, reviewCandidate{
				ID: id, Model: strings.Repeat("<", 160),
				Item: finding{Path: path, Line: "2147483647", Side: "old", Severity: "error", Summary: strings.Repeat("<", 200)},
			})
			worstDiscovery.Limitations = append(worstDiscovery.Limitations, fmt.Sprintf("%03d", i)+strings.Repeat("<", 497))
			if i < maxVerificationCandidates {
				worstDecisions[id] = findingDecision{
					ID: id, Disposition: "actionable", Reason: strings.Repeat("<", 700),
					Title: id + strings.Repeat("<", 190), Trigger: strings.Repeat("<", 500), Impact: strings.Repeat("<", 500),
					Evidence: []string{"artifact:sha256:" + strings.Repeat("a", 64)},
				}
			}
		}
		worstReport, err := renderFindingReview(worstScope, worstDiscovery, worstDecisions)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(worstReport, "Additional discovery limitations omitted from report: 900.") ||
			!strings.Contains(worstReport, "verified 60 of 960 discovery candidates (900 unverified)") {
			t.Fatalf("worst-case report missing bounded limitation summary: %s", worstReport)
		}
		data, err := json.MarshalIndent(map[string]any{"review_completion": map[string]any{"passed": true, "report": worstReport}}, "", "  ")
		if err != nil || len(data) >= 256<<10 {
			t.Fatalf("worst-case native outputs are %d bytes (limit %d): %v", len(data), 256<<10, err)
		}
	})
}

// assertFinishSourceSelection checks that the runtime-bound finish sources are
// exactly the context collection plus every verification batch, with the hash
// each source is pinned by, and that an incomplete or repeated batch is refused.
func assertFinishSourceSelection(t *testing.T, view reviewSourceView, scope prScope, discovery discoveryResults, want []string) {
	t.Helper()
	sourceView := func(tasks []reviewSource) (reviewSourceView, []byte) {
		next := view
		next.Tasks = tasks
		raw, err := json.Marshal(next)
		if err != nil {
			t.Fatal(err)
		}
		var generic map[string]any
		if err := json.Unmarshal(raw, &generic); err != nil {
			t.Fatal(err)
		}
		for _, task := range generic["tasks"].([]any) {
			entry := task.(map[string]any)
			id, _ := entry["ID"].(string)
			result, ok := entry["typed_result"].(map[string]any)
			if !ok {
				continue
			}
			if result["structured_payload"] != nil {
				result["structured_payload"].(map[string]any)["sha256"] = "payload-" + id
			} else {
				result["runtime_outputs_hash"] = "sha256:outputs-" + id
			}
		}
		raw, err = json.Marshal(generic)
		if err != nil {
			t.Fatal(err)
		}
		return next, raw
	}
	var tasks []reviewSource
	for _, task := range view.Tasks {
		if task.ContractID != "finish-finding-review" {
			tasks = append(tasks, task)
		}
	}
	selected, raw := sourceView(tasks)
	got, err := selectFinishReviewSources(selected, raw, scope, discovery)
	if err != nil {
		t.Fatal(err)
	}
	output := got.Outputs["finish_sources"].(map[string]any)
	ids := output["source_task_ids"].([]string)
	if output["passed"] != true || !sameReviewSources(ids, want) || ids[0] != "4" {
		t.Fatalf("selected sources = %v, want collector first and %v", ids, want)
	}
	for _, source := range output["sources"].([]finishSource) {
		wantHash := "payload-" + source.TaskID
		if source.TaskID == "4" {
			wantHash = "sha256:outputs-4"
		}
		if source.Hash != wantHash {
			t.Fatalf("source %s hash = %q, want %q", source.TaskID, source.Hash, wantHash)
		}
	}
	for name, mutate := range map[string]func([]reviewSource) []reviewSource{
		"missing batch": func(tasks []reviewSource) []reviewSource {
			for i, task := range tasks {
				if task.ContractID == "verify-findings" {
					return append(slices.Clone(tasks[:i]), tasks[i+1:]...)
				}
			}
			return tasks
		},
		"repeated batch": func(tasks []reviewSource) []reviewSource {
			for _, task := range tasks {
				if task.ContractID == "verify-findings" {
					task.ID = "99"
					return append(slices.Clone(tasks), task)
				}
			}
			return tasks
		},
		"unaccepted batch": func(tasks []reviewSource) []reviewSource {
			tasks = slices.Clone(tasks)
			for i, task := range tasks {
				if task.ContractID == "verify-findings" {
					tasks[i].VerifiedResult = false
					break
				}
			}
			return tasks
		},
	} {
		next, raw := sourceView(mutate(slices.Clone(tasks)))
		if _, err := selectFinishReviewSources(next, raw, scope, discovery); err == nil {
			t.Fatalf("%s was selected", name)
		}
	}
}
