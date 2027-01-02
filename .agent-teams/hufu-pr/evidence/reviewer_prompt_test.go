package main

import (
	"encoding/json"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

var promptJSONBlock = regexp.MustCompile("(?s)```json\n(.*?)\n```")

// promptSubmissions returns the submit_result examples in the reviewer prompt.
func promptSubmissions(t *testing.T) []map[string]any {
	t.Helper()
	data, err := os.ReadFile("../reviewer.md")
	if err != nil {
		t.Fatalf("reading reviewer prompt: %v", err)
	}
	var out []map[string]any
	for _, match := range promptJSONBlock.FindAllSubmatch(data, -1) {
		var call map[string]any
		if err := json.Unmarshal(match[1], &call); err != nil {
			t.Fatalf("parsing prompt example: %v", err)
		}
		out = append(out, call)
	}
	return out
}

func reviewScopeFixture(language string, gaps bool) map[string]any {
	hash := "sha256:" + strings.Repeat("a", 64)
	scope := map[string]any{
		"requested":                     map[string]any{"action": "review", "repository": "kjelly/hufu", "number": 119},
		"requested_input_hash":          hash,
		"review_models":                 []any{"ollama/primary"},
		"review_models_input_hash":      hash,
		"requested_language":            language,
		"requested_language_input_hash": hash,
		"response_language":             language,
		"publish_review":                false,
		"publish_review_input_hash":     hash,
		"satisfied":                     true,
		"url":                           "https://github.com/kjelly/hufu/pull/119",
		"base_sha":                      strings.Repeat("a", 40),
		"head_sha":                      strings.Repeat("b", 40),
		"changed_files":                 2,
		"evidence_parts":                1,
		"unavailable_files":             []any{},
		"checks":                        map[string]any{"passed": 1, "failed": 0, "pending": 0, "other": 0},
		"evidence_gaps":                 []any{},
		"evidence_gap_facts":            []any{},
		"readiness":                     "not_assessed",
	}
	if gaps {
		scope["evidence_gaps"] = []any{"Evidence was redacted in 2 of 5 sections."}
		scope["evidence_gap_facts"] = []any{map[string]any{"kind": "evidence_redaction", "counts": []any{2, 5}}}
	}
	return scope
}

func TestReviewerPromptSubmissionExamplesMatchContract(t *testing.T) {
	schema, err := jsonschema.NewCompiler().Compile("../schemas/pr-report-v2.json")
	if err != nil {
		t.Fatal(err)
	}
	finding := map[string]any{
		"path": "source.go", "line": 7, "side": "new", "severity": "warning",
		"summary":  "Nil result is dereferenced",
		"detail":   "A nil result reaches the caller. The caller dereferences it and panics.",
		"evidence": []any{"sha256-" + strings.Repeat("c", 8)},
	}
	longLabel := strings.Repeat("缺", 228)
	examples := promptSubmissions(t)
	if len(examples) != 6 {
		t.Fatalf("reviewer prompt has %d submission examples, want 6", len(examples))
	}
	tests := []struct {
		name         string
		example      map[string]any
		language     string
		gaps         bool
		withFinding  bool
		wantGapLabel bool
		mutate       func(payload map[string]any)
		valid        bool
	}{
		{name: "missing array", example: examples[0], language: "en", mutate: func(p map[string]any) { delete(p, "requests") }},
		{name: "missing decision", example: examples[0], language: "en", mutate: func(p map[string]any) { delete(p, "context_status") }},
		{name: "missing request", example: examples[2], language: "en", mutate: func(p map[string]any) { p["requests"] = []any{} }},
		{name: "unlocatable requires reason", example: examples[0], language: "en", mutate: func(p map[string]any) { p["context_status"] = "unlocatable" }},
		{name: "unlocatable with explanation", example: examples[2], language: "en", valid: true, mutate: func(p map[string]any) { p["context_status"] = "unlocatable"; p["requests"] = []any{} }},
		{name: "contradictory request", example: examples[2], language: "en", mutate: func(p map[string]any) { p["context_status"] = "sufficient" }},
		{name: "english complete", example: examples[0], language: "en", valid: true},
		{name: "english sufficient patch with one local gap", example: examples[1], language: "en", valid: true},
		{name: "english with gap omits gap_labels", example: examples[2], language: "en", gaps: true, valid: true},
		{name: "english gap keeps finding", example: examples[2], language: "en", gaps: true, withFinding: true, valid: true},
		{name: "non-english with gap", example: examples[3], language: "zh-TW", gaps: true, wantGapLabel: true, valid: true},
		// A local missing_context limitation is not a global gap (issue #199).
		{name: "non-english local limitation without gap", example: examples[4], language: "zh-TW", valid: true},
		{name: "non-english local limitation with gap needs gap_labels", example: examples[4], language: "zh-TW", gaps: true},
		{name: "non-english gap keeps finding", example: examples[3], language: "zh-TW", gaps: true, withFinding: true, wantGapLabel: true, valid: true},
		{
			name: "non-english missing gap_labels", example: examples[3], language: "zh-TW", gaps: true,
			mutate: func(p map[string]any) { delete(p, "gap_labels") },
		},
		{
			// A label that exceeded the former 180-character limit (issue #168).
			name: "long gap label", example: examples[3], language: "zh-TW", gaps: true, valid: true,
			mutate: func(p map[string]any) { p["gap_labels"] = map[string]any{"evidence_redaction": longLabel} },
		},
		{
			// A limitation that exceeded the former 500-character limit.
			name: "long limitation", example: examples[0], language: "en", valid: true,
			mutate: func(p map[string]any) {
				p["limitations"] = []any{map[string]any{"kind": "other", "impact": strings.Repeat("缺", 593)}}
			},
		},
		{
			name: "empty limitation", example: examples[0], language: "en",
			mutate: func(p map[string]any) { p["limitations"] = []any{map[string]any{"kind": "other", "impact": ""}} },
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			raw, err := json.Marshal(test.example["structured_payload"])
			if err != nil {
				t.Fatal(err)
			}
			var payload map[string]any
			if err := json.Unmarshal(raw, &payload); err != nil {
				t.Fatal(err)
			}
			_, hasGapLabels := payload["gap_labels"]
			if hasGapLabels != test.wantGapLabel && test.mutate == nil {
				t.Fatalf("example has gap_labels = %t, want %t", hasGapLabels, test.wantGapLabel)
			}
			if test.withFinding {
				payload["findings"] = []any{finding}
			}
			if test.mutate != nil {
				test.mutate(payload)
			}
			payload["scope"] = reviewScopeFixture(test.language, test.gaps)
			if err := schema.Validate(payload); (err == nil) != test.valid {
				t.Fatalf("validation error = %v, want valid = %t", err, test.valid)
			}
			if test.withFinding {
				findings := payload["findings"].([]any)
				if len(findings) != 1 || findings[0].(map[string]any)["path"] != "source.go" {
					t.Fatalf("finding not preserved: %v", findings)
				}
			}
		})
	}
}

// The model writes the status before the limitations and copies the closest
// example (issue #345). Each example must show the pairing the runtime accepts,
// including a gap that leaves the patch itself sufficient.
func TestReviewerPromptExamplesPairStatusWithLimitations(t *testing.T) {
	sufficientGap := false
	for i, example := range promptSubmissions(t) {
		payload := example["structured_payload"].(map[string]any)
		limitations := payload["limitations"].([]any)
		want := "success"
		if len(limitations) > 0 {
			want = "completed_with_gaps"
		}
		if example["status"] != want {
			t.Errorf("example %d has status %v with %d limitations, want %s", i, example["status"], len(limitations), want)
		}
		sufficientGap = sufficientGap || payload["context_status"] == "sufficient" && len(limitations) == 1 &&
			limitations[0].(map[string]any)["kind"] == "missing_context" && len(payload["findings"].([]any)) == 0
	}
	if !sufficientGap {
		t.Error("no example shows a sufficient patch with one missing_context")
	}
}

// A review that lacks several files keeps each read location, premise and
// effect in its own field (issue #198). The model once sent a rationale as
// `requests_note`, which the schema rejects; the example and guidance must make
// the three destinations explicit without allowing another key.
func TestReviewerPromptSeparatesRequestsHypothesesAndLimitations(t *testing.T) {
	schema, err := jsonschema.NewCompiler().Compile("../schemas/pr-report-v2.json")
	if err != nil {
		t.Fatal(err)
	}
	examples := promptSubmissions(t)
	if len(examples) != 6 {
		t.Fatalf("reviewer prompt has %d submission examples, want 6", len(examples))
	}
	payload := examples[5]["structured_payload"].(map[string]any)
	requests := payload["requests"].([]any)
	paths := map[string]bool{}
	for i, raw := range requests {
		request := raw.(map[string]any)
		if request["line"] == nil || request["match"] != nil {
			t.Errorf("sensitive lookup example %d must use the assigned line alone", i)
		}
		if request["hypothesis"] == "" || request["hypothesis"] == nil {
			t.Errorf("request lacks its own hypothesis: %v", request)
		}
		paths[request["path"].(string)] = true
	}
	if len(requests) != 2 || len(paths) != 2 {
		t.Fatalf("want one request per distinct missing file, got %v", requests)
	}
	limitations := payload["limitations"].([]any)
	if len(limitations) != 1 || limitations[0].(map[string]any)["kind"] != "missing_context" {
		t.Fatalf("the file beyond the request cap must be a missing_context limitation: %v", limitations)
	}
	for name, mutate := range map[string]func(map[string]any){
		"top-level rationale":  func(p map[string]any) { p["requests_note"] = "read these files" },
		"null placeholder key": func(p map[string]any) { p["requests_note_omitted"] = nil },
		"request rationale":    func(p map[string]any) { p["requests"].([]any)[0].(map[string]any)["note"] = "why" },
		"limitation locator":   func(p map[string]any) { p["limitations"].([]any)[0].(map[string]any)["path"] = "internal/c/x.go" },
	} {
		t.Run("rejects "+name, func(t *testing.T) {
			raw, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			var bad map[string]any
			if err := json.Unmarshal(raw, &bad); err != nil {
				t.Fatal(err)
			}
			bad["scope"] = reviewScopeFixture("en", false)
			if err := schema.Validate(bad); err != nil {
				t.Fatalf("unmutated example invalid: %v", err)
			}
			mutate(bad)
			if schema.Validate(bad) == nil {
				t.Fatal("schema accepted an undeclared key")
			}
		})
	}
	data, err := os.ReadFile("../reviewer.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"`requests[]` says where to read",
		"`requests[].hypothesis` is the unverified\npremise",
		"`limitations[].impact` is how a gap weakens\nthe conclusion",
		"Never add another key, such as `requests_note`",
		"placeholder key such as `requests_note_omitted: null`",
		"leave its key out of the JSON object\ncompletely",
		"omit any field that does not apply instead of sending a `null`\nplaceholder key",
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf("reviewer prompt lacks %q", want)
		}
	}
}

func normalizePromptWhitespace(text string) string {
	return strings.Join(strings.Fields(text), " ")
}

func missingReviewerPromptGapLabelGuidance(prompt string) []string {
	normalized := normalizePromptWhitespace(prompt)
	var missing []string
	for _, want := range []string{
		"omit `structured_payload.labels` and `structured_payload.gap_labels` entirely",
		"Keep each translated value short.",
		"exactly one entry per listed key and no other key",
		"When it says `none`, omit `gap_labels`",
		"never a `gap_labels` key",
		"single label that covers all of them",
	} {
		if !strings.Contains(normalized, normalizePromptWhitespace(want)) {
			missing = append(missing, want)
		}
	}
	return missing
}

func TestReviewerPromptGapLabelGuidance(t *testing.T) {
	data, err := os.ReadFile("../reviewer.md")
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(data)
	if missing := missingReviewerPromptGapLabelGuidance(prompt); len(missing) > 0 {
		t.Fatalf("reviewer prompt lacks %q", missing)
	}

	base := normalizePromptWhitespace(prompt)
	tests := []struct {
		name        string
		mutate      func(string) string
		wantMissing []string
	}{
		{
			name: "pure markdown rewrap single line",
			mutate: func(s string) string {
				return s
			},
		},
		{
			name: "pure markdown rewrap every word wrapped",
			mutate: func(s string) string {
				return strings.ReplaceAll(s, " ", "\n")
			},
		},
		{
			name: "missing one entry per listed key guidance",
			mutate: func(s string) string {
				return strings.ReplaceAll(s, "exactly one entry per listed key and no other key", "")
			},
			wantMissing: []string{"exactly one entry per listed key and no other key"},
		},
		{
			name: "missing omit gap_labels for english guidance",
			mutate: func(s string) string {
				return strings.ReplaceAll(s, "omit `structured_payload.labels` and `structured_payload.gap_labels` entirely", "")
			},
			wantMissing: []string{"omit `structured_payload.labels` and `structured_payload.gap_labels` entirely"},
		},
		{
			name: "missing omit gap_labels when none guidance",
			mutate: func(s string) string {
				return strings.ReplaceAll(s, "When it says `none`, omit `gap_labels`", "")
			},
			wantMissing: []string{"When it says `none`, omit `gap_labels`"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mutated := tc.mutate(base)
			if len(tc.wantMissing) > 0 && mutated == base {
				t.Fatal("test mutation did not change prompt")
			}
			got := missingReviewerPromptGapLabelGuidance(mutated)
			if !slices.Equal(got, tc.wantMissing) {
				t.Fatalf("missing guidance = %q, want %q", got, tc.wantMissing)
			}
		})
	}
}

// A missing caller is a reviewer observation. Only the frozen scope supplies
// global gap kinds and counts, even when both appear in the same report.
func TestLocalizedReviewGapOwnership(t *testing.T) {
	schema, err := jsonschema.NewCompiler().Compile("../schemas/pr-report-v2.json")
	if err != nil {
		t.Fatal(err)
	}
	examples := promptSubmissions(t)
	if len(examples) != 6 {
		t.Fatalf("got %d examples, want 6", len(examples))
	}
	const local = "缺少呼叫端。"
	const translated = "修補內容已遮蔽"
	for _, withGap := range []bool{false, true} {
		name := "local only"
		if withGap {
			name = "local and verified"
		}
		t.Run(name, func(t *testing.T) {
			payload := maps.Clone(examples[3]["structured_payload"].(map[string]any))
			payload["limitations"] = []any{map[string]any{"kind": "missing_context", "impact": local}}
			payload["context_status"] = "unlocatable"
			scope := reviewScopeFixture("zh-TW", false)
			scope["review_models"] = []any{}
			payload["scope"] = scope
			delete(payload, "gap_labels")
			labels := map[string]any{}
			if withGap {
				scope["evidence_gaps"] = []any{"Masked patch"}
				scope["evidence_gap_facts"] = []any{map[string]any{"kind": "patch_redaction", "counts": []any{1, 0}}}
				if schema.Validate(payload) == nil {
					t.Fatal("accepted missing translation")
				}
				labels["patch_redaction"] = translated
				payload["gap_labels"] = labels
			}
			if err := schema.Validate(payload); err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"requests_note", "gap_labels"} {
				bad := maps.Clone(payload)
				bad[field] = local
				if field == "gap_labels" {
					wrong := maps.Clone(labels)
					wrong["missing_context"] = local
					bad[field] = wrong
				}
				if schema.Validate(bad) == nil {
					t.Fatalf("accepted invalid %s", field)
				}
			}

			// Exercise the actual evidence consumer with the accepted neighbor.
			tasks := []map[string]any{
				{"ID": "1", "contract_id": "fetch-pr", "verified_outputs": true,
					"typed_result": map[string]any{"runtime_outputs": map[string]any{"scope": scope}}},
				{"ID": "2", "contract_id": "analyze-pr", "verified_result": true, "evidence_from": []string{"1"},
					"workset_binding": map[string]any{"source_artifact": map[string]string{"task_id": "1"}, "item_key": "kjelly/hufu#119",
						"bindings": map[string]any{"pr_action": operationReview, "pr_url": scope["url"], "evidence_part": "1 of 1"}},
					"typed_result": map[string]any{"structured_payload": map[string]any{"value": payload}}},
			}
			raw, err := json.Marshal(tasks)
			if err != nil {
				t.Fatal(err)
			}
			var view reviewSourceView
			if err := json.Unmarshal(raw, &view.Tasks); err != nil {
				t.Fatal(err)
			}
			frozen, discovery, err := reviewCandidates(view, target{Action: operationReview, Repository: "kjelly/hufu", Number: 119})
			if err != nil {
				t.Fatal(err)
			}
			got, err := reviewLimitations(frozen, discovery)
			want := []string{local}
			if withGap {
				want = []string{translated + " · 1 · 0", local}
			}
			if err != nil || !slices.Equal(got, want) {
				t.Fatalf("limitations = %q, %v, want %q", got, err, want)
			}
		})
	}
}

func TestReviewerRequestHypothesisLengthContract(t *testing.T) {
	schema, err := jsonschema.NewCompiler().Compile("../schemas/pr-report-v2.json")
	if err != nil {
		t.Fatal(err)
	}
	examples := promptSubmissions(t)
	if len(examples) != 6 {
		t.Fatalf("got %d examples, want 6", len(examples))
	}
	for _, tc := range []struct {
		name       string
		hypothesis *string
		valid      bool
	}{
		{name: "omitted", valid: true},
		{name: "180 chars", hypothesis: new(strings.Repeat("a", 180)), valid: true},
		{name: "181 chars", hypothesis: new(strings.Repeat("a", 181)), valid: false},
		{name: "189 chars", hypothesis: new(strings.Repeat("a", 189)), valid: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(examples[5]["structured_payload"])
			if err != nil {
				t.Fatal(err)
			}
			var payload map[string]any
			if err := json.Unmarshal(raw, &payload); err != nil {
				t.Fatal(err)
			}
			requests := payload["requests"].([]any)
			first := requests[0].(map[string]any)
			if tc.hypothesis == nil {
				delete(first, "hypothesis")
			} else {
				first["hypothesis"] = *tc.hypothesis
			}
			payload["scope"] = reviewScopeFixture("en", false)
			if err := schema.Validate(payload); (err == nil) != tc.valid {
				t.Fatalf("validation error = %v, want valid = %t", err, tc.valid)
			}
		})
	}

	prompt, err := os.ReadFile("../reviewer.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"premise to test at that location.",
		"concise hypothesis. Omit `hypothesis` when not needed.",
	} {
		if !strings.Contains(string(prompt), want) {
			t.Errorf("reviewer prompt lacks %q", want)
		}
	}
}
