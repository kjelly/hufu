package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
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
	want := [][]string{{"api", "--hostname", "github.com", "--method", "GET", "repos/owner/repo/contents/old%20file.go?ref=" + base}}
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

func TestFindingContextLocationSchema(t *testing.T) {
	location := "../schemas/pr-report-v1.json#/properties/findings/items/properties/context/items"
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
