package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFindingFunctionContext(t *testing.T) {
	source := "package team\n//line other.go:200\nfunc (c *Coordinator) recordDirectRepairSuccess() {\n" + strings.Repeat("// check\n", 40) + "}\nfunc unrelated() {}\n"
	text, first, last := (contextFile{text: source, functions: sourceFunctions("repair.go", source, nil)}).targetedSource(39)
	if first != 3 || last != 44 || !strings.HasPrefix(text, "func (c *Coordinator)") || !strings.HasSuffix(text, "}") {
		t.Fatalf("function lines %d-%d: %q", first, last, text)
	}
	for _, path := range []string{"repair.go", "other.txt"} {
		large := strings.ReplaceAll(source, "// check", strings.Repeat(" ", maxExcerptBytes/40+1))
		text, first, last = (contextFile{text: large, functions: sourceFunctions(path, large, nil)}).targetedSource(39)
		if first <= 3 || first > 39 || last < 39 || len(text) > maxExcerptBytes {
			t.Fatalf("invalid fallback %s: %d-%d", path, first, last)
		}
	}
}

func TestFollowupPreservesAnchorAndBoundsSource(t *testing.T) {
	scope := prScope{URL: "https://github.com/owner/repo/pull/175", HeadSHA: fixtureHead, BaseSHA: fixtureBase}
	for _, tc := range []struct {
		name, path, match string
		exhausted         bool
	}{
		{"misplaced anchor", "direct_result_repair.go", "func recordDirectRepairSuccess(", false},
		{"check producer", "resumecmd.go", "func previewDirectRepair(", false},
		{"budget", "resumecmd.go", "func previewDirectRepair(", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			candidate := reviewCandidate{ID: "2/0", Item: finding{Path: tc.path, Side: "new", Line: "103"}}
			previous := findingContext{Candidate: candidate, PRURL: scope.URL, HeadSHA: fixtureHead, BaseSHA: fixtureBase,
				Change: findingChange{Line: 103, Patch: "+return g"}, Excerpts: []sourceExcerpt{{First: 87, Last: 119, Text: "return g", SHA: fixtureHead}}}
			raw, err := json.Marshal(previous)
			if err != nil {
				t.Fatal(err)
			}
			ref, err := writeArtifact(dir, "prior.json", "github_pr_finding_context", "previous", raw)
			if err != nil {
				t.Fatal(err)
			}
			name := filepath.Join(dir, ref.ID)
			if err := os.Rename(filepath.Join(dir, ref.Path), name); err != nil {
				t.Fatal(err)
			}
			decision := findingDecision{ID: candidate.ID, Disposition: "inconclusive", Reason: "missing producer", Evidence: []string{ref.ID},
				Requests: []codeLocation{{Path: "direct_result_repair.go", Side: "new", Match: tc.match}}}
			state := followupState{decisions: map[string]findingDecision{candidate.ID: decision}, plan: findingPlan{Budget: lookupBudget{Remaining: sourceTimeBudget}}}
			if tc.exhausted {
				state.plan.Budget.Requests = maxSourceRequests
			}
			selected := []reviewCandidate{candidate}
			if _, err := state.advance(t.Context(), reviewSourceView{}, reviewSource{ContractID: "finish-finding-review"}, scope, discoveryResults{Candidates: selected}, dir, nil); err == nil {
				t.Fatal("skipped required lookups")
			}
			run := func(_ context.Context, _ string, args []string) ([]byte, error) {
				if tc.exhausted || !strings.HasSuffix(args[len(args)-1], "?ref="+fixtureHead) {
					t.Fatal(args)
				}
				return fixtureFileResponse("direct_result_repair.go", "package team\nfunc recordDirectRepairSuccess() {}\nfunc previewDirectRepair() {}\n"), nil
			}
			output, err := state.collect(t.Context(), dir, scope, selected, dir, 1, run)
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(dir, output.Artifacts[0].Path))
			if err != nil {
				t.Fatal(err)
			}
			var got findingContext
			if json.Unmarshal(data, &got) != nil || got.Round != 1 || got.Change != previous.Change || len(got.Excerpts) != 2 || got.Excerpts[0] != previous.Excerpts[0] {
				t.Fatalf("changed prior evidence: %s", data)
			}
			if tc.exhausted {
				if got.Excerpts[1].Gap == "" || output.Outputs["finding_plan"].(findingPlan).Batches["finding-batch-1"][candidate.ID].Complete {
					t.Fatal("budget gap accepted")
				}
			} else if got.Excerpts[1].Text != tc.match+") {}" {
				t.Fatal(got.Excerpts[1])
			}
			if _, err := priorContext(dir, ref.ID, scope, candidate.ID, 1); err == nil {
				t.Fatal("wrong round accepted")
			}
			if err := os.WriteFile(name, append(raw, ' '), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := state.collect(t.Context(), dir, scope, selected, dir, 1, run); err == nil {
				t.Fatal("modified artifact accepted")
			}
		})
	}
}

func emptyFollowups(t *testing.T, view *reviewSourceView, initial []string) []string {
	t.Helper()
	sources := initial
	all := append([]string{}, initial...)
	for _, id := range []string{"collect-more-1", "collect-more-2"} {
		var task reviewSource
		if err := json.Unmarshal([]byte(`{"verified_outputs":true,"typed_result":{"runtime_outputs":{"finding_count":0}}}`), &task); err != nil {
			t.Fatal(err)
		}
		task.ID, task.ContractID, task.EvidenceFrom = id, id, sources
		view.Tasks = append(view.Tasks, task)
		all = append(all, id)
		sources = []string{id}
	}
	return all
}
