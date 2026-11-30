package main

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"text/template"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

func contractSchema(t *testing.T, name string) (*jsonschema.Schema, map[string]any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "schemas", name))
	if err != nil {
		t.Fatal(err)
	}
	if !jsontext.Value(data).IsValid() {
		t.Fatalf("%s must be JSON without duplicate object names", name)
	}
	var document map[string]any
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft2020)
	url := "https://hufu.invalid/" + name
	if err := compiler.AddResource(url, document); err != nil {
		t.Fatal(err)
	}
	schema, err := compiler.Compile(url)
	if err != nil {
		t.Fatal(err)
	}
	return schema, document
}

func TestEmbeddedReviewDefinitionsMatchAuthoritativeSchema(t *testing.T) {
	_, authoritative := contractSchema(t, "review-v1.json")
	want := authoritative["$defs"].(map[string]any)["review"]
	// Runtime contracts must be self-contained, so critique and report embed
	// the review definition instead of referencing another schema file.
	for _, filename := range []string{"supplement-review-v1.json", "critique-v1.json", "critique-v2.json", "report-v1.json", "report-v2.json"} {
		t.Run(filename, func(t *testing.T) {
			_, document := contractSchema(t, filename)
			got := document["$defs"].(map[string]any)["review"]
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("%s $defs.review differs from review-v1.json; update all embedded review definitions together", filename)
			}
		})
	}
}

func TestReviewLocationAdmissionMatchesSnapshotAudit(t *testing.T) {
	schema, _ := contractSchema(t, "review-v1.json")
	for _, tc := range []struct {
		name, location    string
		admitted, audited bool
	}{
		{"source_line", "runtime.go:4", true, true},
		{"symbol_annotation", "runtime.go: archiveGitRevision, extractGitArchive", false, false},
		{"multiple_symbols", "runtime.go: createArchivedSymlink; other.go: TestLinks", false, false},
		{"missing_line", "runtime.go", false, false},
		{"zero_line", "runtime.go:0", false, false},
		{"negative_line", "runtime.go:-1", false, false},
		{"line_annotation", "runtime.go:4 functionName", false, false},
		{"newline_annotation", "runtime.go:4\nother.go:5", false, false},
		{"outside_assignment", "other.go:4", true, false},
		{"outside_source_lines", "runtime.go:11", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			review, _, _ := schemaFixture()
			review["findings"].([]any)[0].(map[string]any)["location"] = tc.location
			if err := schema.Validate(map[string]any{"record": review}); (err == nil) != tc.admitted {
				t.Fatalf("producer admission=%t, want %t: %v", err == nil, tc.admitted, err)
			}
			var item sourceTask
			if err := json.Unmarshal(raw(t, map[string]any{
				"ID": "review", "workset_binding": map[string]any{
					"touched_paths": []string{"runtime.go"},
					"inputs":        []map[string]string{{"id": "snapshot-a", "kind": "review_source_snapshot", "sha256": strings.Repeat("a", 64)}},
				}, "typed_result": map[string]any{"files_read": []map[string]string{{"path": "snapshot-a"}}},
			}), &item); err != nil {
				t.Fatal(err)
			}
			var record record
			if err := json.Unmarshal(raw(t, review), &record); err != nil {
				t.Fatal(err)
			}
			files := map[string]snapshotInventoryFile{"runtime.go": {Path: "runtime.go", Lines: 10, Disposition: "selected"}}
			if err := checkSnapshotReviewFiles(item, record, files, map[string]bool{}, map[string]bool{}); (err == nil) != tc.audited {
				t.Fatalf("snapshot audit=%t, want %t: %v", err == nil, tc.audited, err)
			}
		})
	}
}

func TestReviewWorksetKeysMatchSchemaAndHandoffIdentity(t *testing.T) {
	schema, _ := contractSchema(t, "review-v1.json")
	for _, tc := range []struct {
		name, assigned, submitted string
		schemaValid, handoffValid bool
	}{
		{"primary", "unit-0000", "unit-0000", true, true},
		{"supplement", "supplement-0000", "supplement-0000", true, true},
		{"last_supplement", "supplement-0007", "supplement-0007", true, true},
		{"beyond_supplement_bound", "supplement-0008", "supplement-0008", false, true},
		{"substituted_primary", "supplement-0000", "unit-0000", true, false},
		{"substituted_supplement", "supplement-0000", "supplement-0001", true, false},
		{"workset_id", "supplement-0000", "workset-deadbeef", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value, _, _ := schemaFixture()
			value["workset_key"] = tc.submitted
			value["findings"].([]any)[0].(map[string]any)["location"] = "runtime.go:4"
			candidate := map[string]any{"record": value}
			if err := schema.Validate(candidate); (err == nil) != tc.schemaValid {
				t.Fatalf("schema valid=%t, want %t: %v", err == nil, tc.schemaValid, err)
			}
			var review record
			if err := json.Unmarshal(raw(t, value), &review); err != nil {
				t.Fatal(err)
			}
			item := fixtureTask(t, "10", "review-supplement-workset", "completed_with_gaps", payload{Record: raw(t, value)}, review, nil)
			item.Binding.Bindings["key"] = tc.assigned
			// Schema fixture evidence is a real opaque-ID shape. Authorize the
			// same observation so the handoff tests identity, not missing reads.
			if err := json.Unmarshal(raw(t, map[string]any{"typed_result": map[string]any{"files_read": []map[string]string{{"path": review.Findings[0].Evidence[0]}}}}), &item); err != nil {
				t.Fatal(err)
			}
			if err := fixtureVerifyReview(item, review); (err == nil) != tc.handoffValid {
				t.Fatalf("handoff valid=%t, want %t: %v", err == nil, tc.handoffValid, err)
			}
		})
	}
}

func schemaFixture() (map[string]any, map[string]any, map[string]any) {
	review := map[string]any{"kind": "review", "review_revision": "frozen-head", "workset_key": "unit-0001", "lens": "general",
		"reference_assessments": []any{}, "invariant_assessments": []any{}, "findings": []any{map[string]any{"summary": "Prompt-only URL protection", "detail": "A private URL can pass the configured tool restriction", "severity": "info", "location": "team.yaml:20", "evidence": []any{"sha256-" + strings.Repeat("b", 64)}, "requires_critique": true}},
		"gaps": []any{map[string]any{"description": "Only this snapshot lacks the registry", "missing_evidence": "AllTools body", "kind": "semantic_uncertainty", "requested_evidence": []any{}, "limitations": []any{}}},
	}
	input := map[string]any{"task_id": "4", "payload_sha256": strings.Repeat("a", 64), "record": review}
	critique := map[string]any{"kind": "critique", "input_review": []any{input}, "decisions": []any{map[string]any{
		"finding_index": 0, "verdict": "unverified", "severity": "info", "rationale": "Intended egress evidence is unavailable", "evidence": []any{}, "missing_evidence": "URL validator behavior",
	}}}
	report := map[string]any{"scope": map[string]any{"requested": map[string]any{"kind": "last_n", "count": 10, "history": "first_parent", "head": "HEAD"}, "resolved": map[string]any{"base": "base", "head": "frozen-head", "selected_commit_count": 10}, "satisfied": true}, "test_verification": map[string]any{"passed": true, "reviewed_revision": "frozen-head", "command": []any{"go", "test"}, "artifact_id": "tests-artifact"}, "audit_complete": true, "coverage": "completed_with_gaps", "input_review": []any{input, map[string]any{"task_id": "6", "payload_sha256": strings.Repeat("b", 64), "record": critique}},
		"gap_resolutions": []any{map[string]any{"source_task_id": "4", "gap_index": 0, "status": "resolved_cross_workset", "resolving_task_id": "3", "evidence": []any{"sha256-" + strings.Repeat("a", 64)}, "explanation": "Sibling task 3 read AllTools; original local limitation retained"}},
	}
	scope := report["scope"].(map[string]any)
	scope["requested_input_hash"] = "sha256:" + strings.Repeat("a", 64)
	scope["observed_budget"] = map[string]any{"changed_paths": 1, "total_diff_bytes": 1, "total_diff_lines": 1, "workset_items": 1}
	resolved := scope["resolved"].(map[string]any)
	resolved["available_commit_count"], resolved["history_exhausted"], resolved["repository_shallow"] = 10, false, false
	tests := report["test_verification"].(map[string]any)
	tests["artifact_sha256"], tests["requested_input_hash"] = strings.Repeat("a", 64), "sha256:"+strings.Repeat("a", 64)
	tests["base_revision"], tests["packages"], tests["exit_code"] = "frozen-head", []any{"./internal/example"}, 0
	tests["completed"], tests["timed_out"], tests["output_truncated"] = true, false, false
	return review, critique, report
}

func TestReviewSchemasPreserveBoundedSupplementIdentities(t *testing.T) {
	for _, tc := range []struct {
		filename     string
		largeWorkset bool
	}{
		{"review-v1.json", false}, {"documentation-review-v1.json", false}, {"critique-v1.json", false},
		{"critique-v2.json", false}, {"report-v1.json", false}, {"report-v2.json", false},
		{"review-v2.json", true}, {"documentation-review-v2.json", true}, {"critique-v3.json", true}, {"supplement-review-v2.json", true},
	} {
		t.Run(tc.filename, func(t *testing.T) {
			_, document := contractSchema(t, tc.filename)
			definition := document["$defs"].(map[string]any)["review"]
			compiler := jsonschema.NewCompiler()
			if err := compiler.AddResource("https://hufu.invalid/review", definition); err != nil {
				t.Fatal(err)
			}
			schema, err := compiler.Compile("https://hufu.invalid/review")
			if err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"unit-0000", "unit-0031", "supplement-0000", "supplement-0007", "unit-0032", "unit-1999", "unit-2000", "supplement-0008", "supplement-00000", "workset-0000"} {
				review, _, _ := schemaFixture()
				review["workset_key"] = key
				if strings.HasPrefix(tc.filename, "documentation-review-") {
					review["lens"] = "documentation"
				}
				if tc.filename == "supplement-review-v2.json" {
					review["supplement_origin_task_id"] = "4"
					review["supplement_origin_gap_index"] = "0"
				}
				valid := key == "unit-0000" || key == "unit-0031" || key == "supplement-0000" || key == "supplement-0007" ||
					tc.largeWorkset && (key == "unit-0032" || key == "unit-1999")
				if err := schema.Validate(review); (err == nil) != valid {
					t.Fatalf("key %s valid=%v: %v", key, valid, err)
				}
			}
		})
	}
}

func TestTeamResultSchemasRejectFalseCompletion(t *testing.T) {
	tests := []struct {
		name, file string
		value      func() any
		valid      bool
	}{
		{"report_failed_tests_with_gap", "report-v1.json", func() any {
			_, _, r := schemaFixture()
			tests := r["test_verification"].(map[string]any)
			tests["passed"], tests["exit_code"], tests["diagnostic"] = false, 1, "FAIL: target test"
			return r
		}, true},
		{"report_failed_tests_claims_complete", "report-v1.json", func() any {
			_, _, r := schemaFixture()
			tests := r["test_verification"].(map[string]any)
			tests["passed"], tests["exit_code"], tests["diagnostic"] = false, 1, "FAIL: target test"
			r["coverage"] = "complete"
			return r
		}, false},
		{"report_failed_tests_missing_diagnostic", "report-v1.json", func() any {
			_, _, r := schemaFixture()
			tests := r["test_verification"].(map[string]any)
			tests["passed"], tests["exit_code"] = false, 1
			return r
		}, false},
		{"report_tests_incomplete", "report-v1.json", func() any {
			_, _, r := schemaFixture()
			r["test_verification"].(map[string]any)["completed"] = false
			return r
		}, false},
		{"review", "review-v1.json", func() any { r, _, _ := schemaFixture(); return map[string]any{"record": r} }, true},
		{"review_annotated_artifact_reference", "review-v1.json", func() any {
			r, _, _ := schemaFixture()
			f := r["findings"].([]any)[0].(map[string]any)
			f["evidence"] = []any{"sha256-" + strings.Repeat("a", 64) + " (source snapshot)"}
			return map[string]any{"record": r}
		}, false},
		{"review_uses_workset_id_as_item_key", "review-v1.json", func() any {
			r, _, _ := schemaFixture()
			r["workset_key"] = "workset-d37c2a42e8aa4d3c3d8df19b"
			return map[string]any{"record": r}
		}, false},
		{"warning_without_critique", "review-v1.json", func() any {
			r, _, _ := schemaFixture()
			f := r["findings"].([]any)[0].(map[string]any)
			f["severity"] = "warning"
			f["requires_critique"] = false
			return map[string]any{"record": r}
		}, false},
		{"critic_unverified", "critique-v1.json", func() any { _, c, _ := schemaFixture(); return map[string]any{"audit_complete": true, "record": c} }, true},
		{"critic_claims_partial_audit_complete", "critique-v1.json", func() any { _, c, _ := schemaFixture(); return map[string]any{"audit_complete": false, "record": c} }, false},
		{"critic_wrong_source_count", "critique-v1.json", func() any {
			_, c, _ := schemaFixture()
			c["input_review"] = []any{}
			return map[string]any{"audit_complete": true, "record": c}
		}, false},
		{"critic_unverified_without_reason", "critique-v1.json", func() any {
			_, c, _ := schemaFixture()
			c["decisions"].([]any)[0].(map[string]any)["missing_evidence"] = ""
			return map[string]any{"audit_complete": true, "record": c}
		}, false},
		{"critic_confirmed_without_evidence", "critique-v1.json", func() any {
			_, c, _ := schemaFixture()
			d := c["decisions"].([]any)[0].(map[string]any)
			d["verdict"] = "confirmed"
			d["missing_evidence"] = ""
			return map[string]any{"audit_complete": true, "record": c}
		}, false},
		{"critic_annotated_artifact_reference", "critique-v1.json", func() any {
			_, c, _ := schemaFixture()
			d := c["decisions"].([]any)[0].(map[string]any)
			d["verdict"], d["missing_evidence"] = "confirmed", ""
			d["evidence"] = []any{"sha256-" + strings.Repeat("b", 64) + " (read in chunks)"}
			return map[string]any{"audit_complete": true, "record": c}
		}, false},
		{"report_with_original_gaps", "report-v1.json", func() any { _, _, r := schemaFixture(); return r }, true},
		{"report_combines_artifacts_under_one_resolver", "report-v1.json", func() any {
			_, _, r := schemaFixture()
			g := r["gap_resolutions"].([]any)[0].(map[string]any)
			g["evidence"] = []any{"sha256-" + strings.Repeat("a", 64), "sha256-" + strings.Repeat("b", 64)}
			return r
		}, false},
		{"report_retains_combined_proof_gap", "report-v1.json", func() any {
			_, _, r := schemaFixture()
			g := r["gap_resolutions"].([]any)[0].(map[string]any)
			g["status"], g["resolving_task_id"], g["evidence"] = "retained", "", []any{}
			g["explanation"] = "Sibling reviews cover different parts; the bounded synthesis did not establish a single observed artifact answering the whole gap."
			return r
		}, true},
		{"report_no_inputs", "report-v1.json", func() any { _, _, r := schemaFixture(); r["input_review"] = []any{}; return r }, false},
		{"report_annotated_gap_reference", "report-v1.json", func() any {
			_, _, r := schemaFixture()
			r["gap_resolutions"].([]any)[0].(map[string]any)["evidence"] = []any{"sha256-" + strings.Repeat("a", 64) + " (sibling snapshot)"}
			return r
		}, false},
		{"resolved_gap_without_proof", "report-v1.json", func() any {
			_, _, r := schemaFixture()
			r["gap_resolutions"].([]any)[0].(map[string]any)["evidence"] = []any{}
			return r
		}, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			schema, _ := contractSchema(t, test.file)
			if err := schema.Validate(test.value()); (err == nil) != test.valid {
				t.Fatalf("valid=%v error=%v", test.valid, err)
			}
		})
	}
}

func TestFinalReportPreservesSourceFindingAndOriginalGap(t *testing.T) {
	_, document := contractSchema(t, "report-v1.json")
	reportTemplate, err := template.New("report").Option("missingkey=error").Parse(document["x-hufu-final-report"].(string))
	if err != nil {
		t.Fatal(err)
	}
	_, _, report := schemaFixture()
	var output bytes.Buffer
	if err := reportTemplate.Execute(&output, report); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"completed_with_gaps", "Prompt-only URL protection", "Only this snapshot lacks the registry", "原始審查 task 4 → 獨立複核 task 6", "unverified", "URL validator behavior", "resolved_cross_workset", "Sibling task 3 read AllTools"} {
		if !strings.Contains(output.String(), expected) {
			t.Fatalf("render omitted %q: %s", expected, output.String())
		}
	}
	text := output.String()
	if strings.Index(text, "## 審查結論") > strings.Index(text, "## Findings 摘要") ||
		strings.Index(text, "## Findings 摘要") > strings.Index(text, "## Critic 判定") ||
		strings.Index(text, "## Critic 判定") > strings.Index(text, "## 完整審查證據") {
		t.Fatal("report does not lead with conclusions and findings")
	}
	if !strings.Contains(text, "不能據此判定程式沒有問題") || !strings.Contains(text, "目前不得宣稱此 finding 已確認或已排除") {
		t.Fatal("report promoted missing evidence into a clean or confirmed verdict")
	}
}

func TestFinalReportPreservesFailedTestDiagnostic(t *testing.T) {
	_, document := contractSchema(t, "report-v1.json")
	reportTemplate, err := template.New("report").Option("missingkey=error").Parse(document["x-hufu-final-report"].(string))
	if err != nil {
		t.Fatal(err)
	}
	_, _, report := schemaFixture()
	tests := report["test_verification"].(map[string]any)
	tests["passed"], tests["exit_code"] = false, 1
	tests["diagnostic"] = "FAIL: TestTerminalBroker: bind: invalid argument"
	var output bytes.Buffer
	if err := reportTemplate.Execute(&output, report); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"passed=false", tests["diagnostic"].(string), "尚未判定為程式缺陷"} {
		if !strings.Contains(output.String(), expected) {
			t.Fatalf("report lost negative test evidence %q", expected)
		}
	}
}

func TestFinalReportNextStepsFollowCriticVerdict(t *testing.T) {
	schema, document := contractSchema(t, "report-v1.json")
	renderer, err := template.New("report").Option("missingkey=error").Parse(document["x-hufu-final-report"].(string))
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ verdict, expected string }{
		{"confirmed", "處理已確認 finding"},
		{"downgraded", "按 Critic 調整後的嚴重度評估與處理"},
		{"rejected", "不列為已確認缺陷"},
		{"unverified", "先補齊證據再判定"},
	} {
		_, critique, report := schemaFixture()
		decision := critique["decisions"].([]any)[0].(map[string]any)
		decision["verdict"] = test.verdict
		if test.verdict != "unverified" {
			decision["evidence"] = []any{"sha256-" + strings.Repeat("b", 64)}
			decision["missing_evidence"] = ""
		}
		if err := schema.Validate(report); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := renderer.Execute(&out, report); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), test.expected) || !strings.Contains(out.String(), "（"+test.verdict+"）") {
			t.Fatalf("wrong next step: %s", out.String())
		}
	}
}

func critiqueCoverageFixture(count int) (map[string]any, map[string]any) {
	review, critique, report := schemaFixture()
	finding := review["findings"].([]any)[0].(map[string]any)
	decision := critique["decisions"].([]any)[0].(map[string]any)
	findings, decisions := []any{}, []any{}
	for index := range count {
		findings = append(findings, maps.Clone(finding))
		decisionCopy := maps.Clone(decision)
		decisionCopy["finding_index"] = index
		decisions = append(decisions, decisionCopy)
	}
	review["findings"], critique["decisions"] = findings, decisions
	return map[string]any{"audit_complete": true, "record": critique}, report
}

func TestCriticAndReportSchemasRequireCompleteOrderedSourceCoverage(t *testing.T) {
	for _, filename := range []string{"critique-v1.json", "report-v1.json"} {
		t.Run(filename, func(t *testing.T) {
			schema, _ := contractSchema(t, filename)
			for _, count := range []int{0, 1, 2, 32, 33} {
				t.Run(fmt.Sprint(count), func(t *testing.T) {
					critique, report := critiqueCoverageFixture(count)
					var value any = critique
					if filename == "report-v1.json" {
						value = report
					}
					if err := schema.Validate(value); (err == nil) != (count >= 1 && count <= 32) {
						t.Fatalf("source count %d: %v", count, err)
					}
				})
			}
			for _, scenario := range []string{"missing", "duplicate", "reordered", "out_of_range"} {
				t.Run(scenario, func(t *testing.T) {
					critique, report := critiqueCoverageFixture(2)
					record := critique["record"].(map[string]any)
					decisions := record["decisions"].([]any)
					switch scenario {
					case "missing":
						record["decisions"] = decisions[:1]
					case "duplicate":
						decisions[1].(map[string]any)["finding_index"] = 0
					case "reordered":
						decisions[0], decisions[1] = decisions[1], decisions[0]
					case "out_of_range":
						decisions[1].(map[string]any)["finding_index"] = 2
					}
					var value any = critique
					if filename == "report-v1.json" {
						value = report
					}
					if err := schema.Validate(value); err == nil {
						t.Fatalf("accepted %s finding coverage", scenario)
					}
				})
			}
		})
	}
}

func TestReportRequiresCompleteRuntimeAttestations(t *testing.T) {
	schema, document := contractSchema(t, "report-v1.json")
	properties := document["properties"].(map[string]any)
	for _, name := range []string{"scope", "test_verification"} {
		required := properties[name].(map[string]any)["required"].([]any)
		for _, field := range required {
			t.Run(name+"/"+field.(string), func(t *testing.T) {
				_, _, report := schemaFixture()
				delete(report[name].(map[string]any), field.(string))
				if err := schema.Validate(report); err == nil {
					t.Fatal("accepted incomplete runtime attestation")
				}
			})
		}
	}
}

func TestCompleteContractsFitRuntimePromptBudget(t *testing.T) {
	// Report-v2 has a separate runtime prompt test. Its receipt-bound scope
	// and other runtime-owned fields are omitted from the submission schema.
	for _, name := range []string{"review-v1.json", "documentation-review-v1.json", "critique-v1.json", "critique-v2.json", "report-v1.json"} {
		_, document := contractSchema(t, name)
		canonical, err := json.Marshal(document)
		if err != nil {
			t.Fatal(err)
		}
		if len(canonical) > 32<<10 {
			t.Fatalf("%s: %d canonical bytes exceed runtime full-schema prompt limit", name, len(canonical))
		}
	}
}

func TestCritiqueV2CanonicalCollectionsAndEvidence(t *testing.T) {
	schema, _ := contractSchema(t, "critique-v2.json")
	for _, count := range []int{0, 1, 32} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			review, critique, _ := schemaFixture()
			finding := review["findings"].([]any)[0]
			decision := critique["decisions"].([]any)[0].(map[string]any)
			findings, decisions := []any{}, []any{}
			for i := range count {
				findings = append(findings, finding)
				row := maps.Clone(decision)
				row["finding_index"] = i
				decisions = append(decisions, row)
			}
			review["findings"], critique["decisions"] = findings, decisions
			payload := map[string]any{"audit_complete": true, "record": critique}
			raw, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			var value any
			if err := json.Unmarshal(raw, &value); err != nil {
				t.Fatal(err)
			}
			if err := schema.Validate(value); err != nil {
				t.Fatal(err)
			}
			if count > 0 {
				row := value.(map[string]any)["record"].(map[string]any)["decisions"].([]any)[0].(map[string]any)
				row["verdict"] = "confirmed"
				row["severity"] = "warning"
				row["missing_evidence"] = ""
				if err := schema.Validate(value); err == nil {
					t.Fatal("confirmed without evidence accepted")
				}
			}
		})
	}
}

func TestReportV2AcceptsEmptyCritiqueAndPreservesCoverage(t *testing.T) {
	schema, _ := contractSchema(t, "report-v2.json")
	for _, count := range []int{0, 1, 32} {
		_, report := reportV2CoverageFixture(count)
		raw, err := json.Marshal(report)
		if err != nil {
			t.Fatal(err)
		}
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			t.Fatal(err)
		}
		if err := schema.Validate(value); err != nil {
			t.Fatalf("count %d: %v", count, err)
		}
	}
	_, report := reportV2CoverageFixture(2)
	critique := report["input_review"].([]any)[1].(map[string]any)["record"].(map[string]any)
	critique["decisions"] = critique["decisions"].([]any)[:1]
	raw, _ := json.Marshal(report)
	var value any
	_ = json.Unmarshal(raw, &value)
	if err := schema.Validate(value); err == nil {
		t.Fatal("missing coverage accepted")
	}
}

func TestReportV2PreservesFailedTests(t *testing.T) {
	schema, document := contractSchema(t, "report-v2.json")
	for _, scenario := range []string{"failed", "short_summary", "claims_pass", "missing_diagnostic", "launch_error", "timeout", "truncated"} {
		t.Run(scenario, func(t *testing.T) {
			_, report := reportV2CoverageFixture(0)
			tests := report["test_verification"].(map[string]any)
			tests["passed"], tests["exit_code"], tests["diagnostic"] = false, 1, "--- FAIL: TestSocketPath: bind: invalid argument"
			switch scenario {
			case "short_summary":
				tests["summary_truncated"] = true
				tests["timeout_kind"] = "none"
				tests["output_artifact_id"] = "sha256-" + strings.Repeat("c", 64)
				tests["output_artifact_sha256"] = strings.Repeat("c", 64)
			case "claims_pass":
				tests["passed"] = true
			case "missing_diagnostic":
				delete(tests, "diagnostic")
			case "launch_error":
				tests["exit_code"] = -1
			case "timeout":
				tests["timed_out"] = true
			case "truncated":
				tests["output_truncated"] = true
			}
			data, err := json.Marshal(report)
			if err != nil {
				t.Fatal(err)
			}
			var value any
			if err := json.Unmarshal(data, &value); err != nil {
				t.Fatal(err)
			}
			err = schema.Validate(value)
			if scenario != "failed" && scenario != "short_summary" {
				if err == nil {
					t.Fatal("accepted invalid test evidence")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			renderer, err := template.New("report").Option("missingkey=error").Parse(document["x-hufu-final-report"].(string))
			if err != nil {
				t.Fatal(err)
			}
			var output bytes.Buffer
			if err := renderer.Execute(&output, value); err != nil {
				t.Fatal(err)
			}
			for _, required := range []string{"passed=false", "測試未通過", "TestSocketPath: bind: invalid argument"} {
				if !strings.Contains(output.String(), required) {
					t.Fatalf("report concealed failed tests: %s", output.String())
				}
			}
		})
	}
}

func TestReviewSchemaInvariantStateEvidence(t *testing.T) {
	for _, filename := range []string{"review-v1.json", "documentation-review-v1.json", "critique-v1.json", "critique-v2.json", "report-v1.json", "report-v2.json"} {
		t.Run(filename, func(t *testing.T) {
			_, document := contractSchema(t, filename)
			item := document["$defs"].(map[string]any)["review"].(map[string]any)["properties"].(map[string]any)["invariant_assessments"].(map[string]any)["items"]
			compiler := jsonschema.NewCompiler()
			if err := compiler.AddResource("https://hufu.invalid/invariant", item); err != nil {
				t.Fatal(err)
			}
			schema, err := compiler.Compile("https://hufu.invalid/invariant")
			if err != nil {
				t.Fatal(err)
			}
			for _, scenario := range []struct {
				status  string
				index   bool
				missing []any
				valid   bool
			}{
				{"preserved", false, nil, true}, {"preserved", true, nil, false}, {"preserved", false, []any{"source"}, false},
				{"violated", true, nil, true}, {"violated", false, nil, false}, {"violated", true, []any{"source"}, false},
				{"unknown", false, []any{"source"}, true}, {"unknown", true, []any{"source"}, false}, {"unknown", false, nil, false},
			} {
				value := map[string]any{"invariant_id": "i", "status": scenario.status, "summary": "observed"}
				if scenario.index {
					value["finding_index"] = 0
				}
				if scenario.missing != nil {
					value["missing_evidence"] = scenario.missing
				}
				if err := schema.Validate(value); (err == nil) != scenario.valid {
					t.Fatalf("%+v: %v", scenario, err)
				}
			}
		})
	}
}

func TestDocumentationReviewContract(t *testing.T) {
	schema, document := contractSchema(t, "documentation-review-v1.json")
	_, base := contractSchema(t, "review-v1.json")
	// Documentation projects findings only; it cannot attest invariants.
	if !reflect.DeepEqual(document["x-hufu-result-projections"], map[string]any{"findings": "/record/findings"}) {
		t.Fatal("documentation advertised invariant projection")
	}
	document["x-hufu-result-projections"] = base["x-hufu-result-projections"]
	// All other constraints and runtime extensions must stay identical.
	definition := document["$defs"].(map[string]any)["review"].(map[string]any)["properties"].(map[string]any)
	baseProperties := base["$defs"].(map[string]any)["review"].(map[string]any)["properties"].(map[string]any)
	for _, lens := range []string{"documentation", "documentation-risk", "noop"} {
		t.Run(lens, func(t *testing.T) {
			review, _, _ := schemaFixture()
			review["lens"] = lens
			if lens == "noop" {
				review["findings"], review["gaps"] = []any{}, []any{}
			}
			if err := schema.Validate(map[string]any{"record": review}); err != nil {
				t.Fatal(err)
			}
			review["invariant_assessments"] = []any{map[string]any{"invariant_id": "invented", "status": "preserved", "summary": "unsupported"}}
			if err := schema.Validate(map[string]any{"record": review}); err == nil {
				t.Fatal("accepted unverified invariant")
			}
		})
	}
	definition["lens"] = baseProperties["lens"]
	definition["invariant_assessments"] = baseProperties["invariant_assessments"]
	if !reflect.DeepEqual(document, base) {
		t.Fatal("documentation contract drifted from base review")
	}
}

// Report-v1 remains a separate historical wire contract.
func reportV2CoverageFixture(count int) (map[string]any, map[string]any) {
	critique, report := critiqueCoverageFixture(count)
	report["supplement_outcomes"] = []any{}
	return critique, report
}

func TestReportSupplementOutcomesPreserveFlatLimitations(t *testing.T) {
	schema, _ := contractSchema(t, "report-v2.json")
	limitation := map[string]any{"kind": "unavailable_path", "detail": "Requested source is absent from the frozen revision"}
	for _, test := range []struct {
		name        string
		limitations any
		valid       bool
	}{
		{"empty", []any{}, true},
		{"flat", []any{limitation}, true},
		{"nested", []any{[]any{limitation}}, false},
		{"unknown_kind", []any{map[string]any{"kind": "invented", "detail": "invalid"}}, false},
		{"missing_detail", []any{map[string]any{"kind": "unavailable_path"}}, false},
		{"null", nil, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			value := []any{map[string]any{"source_task_id": "3", "gap_index": 0, "kind": "missing_dependency", "workset_key": "", "limitations": test.limitations}}
			if err := schema.Properties["supplement_outcomes"].Validate(value); (err == nil) != test.valid {
				t.Fatalf("valid=%t: %v", test.valid, err)
			}
		})
	}
}
