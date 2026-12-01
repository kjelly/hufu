package main

import (
	"encoding/json/v2"
	"strings"
	"testing"
)

func TestReviewGateRequiresHonestTestOutcomeCoverage(t *testing.T) {
	for _, test := range []struct {
		name       string
		completed  bool
		passed     bool
		exitCode   int
		timedOut   bool
		truncated  bool
		diagnostic string
		limited    bool
		valid      bool
	}{
		{name: "passed", completed: true, passed: true, valid: true},
		{name: "failed_with_gap", completed: true, exitCode: 1, diagnostic: "FAIL: target or environment", limited: true, valid: true},
		{name: "failed_concealed", completed: true, exitCode: 1, diagnostic: "FAIL: target or environment"},
		{name: "truncated_with_gap", completed: true, passed: true, truncated: true, limited: true, valid: true},
		{name: "truncated_concealed", completed: true, passed: true, truncated: true},
		{name: "not_completed", passed: true},
		{name: "timed_out", completed: true, passed: true, timedOut: true},
		{name: "contradictory_outcome", completed: true, passed: true, exitCode: 1},
		{name: "invocation_error", completed: true, exitCode: 2, diagnostic: "bad invocation", limited: true},
		{name: "missing_failure_diagnostic", completed: true, exitCode: 1, limited: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := completeReviewFixture(t)
			evidence := raw(t, map[string]any{
				"completed": test.completed, "passed": test.passed, "exit_code": test.exitCode,
				"timed_out": test.timedOut, "output_truncated": test.truncated, "diagnostic": test.diagnostic,
			})
			for i := range fixture.Tasks {
				item := &fixture.Tasks[i]
				if item.ContractID == "verify-targeted-go-tests" {
					item.Result.RuntimeOutputs["targeted_go_tests"] = evidence
					sealFixtureOutputs(t, item)
				}
				if item.ContractID == "synthesize-review" {
					replacePayload(t, item, func(p *payload) {
						p.Tests = evidence
						if test.limited {
							p.Coverage = "completed_with_gaps"
						}
					})
					if test.limited {
						item.Result.Status = "completed_with_gaps"
					}
				}
			}
			_, _, err := fixtureVerify(fixture, "run-1")
			if (err == nil) != test.valid {
				t.Fatalf("valid=%v error=%v", test.valid, err)
			}
		})
	}
}

func TestReviewGateChecksSealedTimeoutAndEmptyScopeGaps(t *testing.T) {
	schema, _ := contractSchema(t, "report-v3.json")
	for _, tc := range []struct {
		name, timeoutKind, gap string
		exitCode               int
		command, packages      []string
		timedOut               bool
		omitArtifactID         bool
		wantGap, schemaValid   bool
	}{
		{name: "package deadline", timeoutKind: "test", gap: "test_timeout_gap", exitCode: 1, command: []string{"go", "test"}, packages: []string{"./target"}, timedOut: true, wantGap: true, schemaValid: true},
		{name: "command deadline", timeoutKind: "command", gap: "test_timeout_gap", exitCode: -1, command: []string{"go", "test"}, packages: []string{"./target"}, timedOut: true, wantGap: true, schemaValid: true},
		{name: "preflight deadline", timeoutKind: "preflight", gap: "test_timeout_gap", exitCode: -1, command: []string{}, packages: []string{"./target"}, timedOut: true, wantGap: true, schemaValid: true},
		{name: "preflight cannot claim executed command", timeoutKind: "preflight", gap: "test_timeout_gap", exitCode: -1, command: []string{"go", "test"}, packages: []string{"./target"}, timedOut: true},
		{name: "canceled caller", timeoutKind: "caller_deadline", gap: "test_timeout_gap", exitCode: -1, command: []string{"go", "test"}, packages: []string{"./target"}, timedOut: true},
		{name: "external dependency", timeoutKind: "none", gap: "test_dependency_outside_snapshot", exitCode: -1, command: []string{}, packages: []string{"./target"}, wantGap: true, schemaValid: true},
		{name: "empty workset", timeoutKind: "none", gap: "test_scope_empty", exitCode: -1, command: []string{}, packages: []string{}, wantGap: true, schemaValid: true},
		{name: "unclassified skip", timeoutKind: "none", exitCode: -1, command: []string{}, packages: []string{}},
		{name: "missing artifact ID", timeoutKind: "none", gap: "test_scope_empty", exitCode: -1, command: []string{}, packages: []string{}, omitArtifactID: true, wantGap: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fields := map[string]any{
				"completed": false, "passed": false, "output_truncated": false,
				"reviewed_revision": "frozen-head", "base_revision": "frozen-base",
				"artifact_id": "tests-artifact", "artifact_sha256": strings.Repeat("a", 64),
				"requested_input_hash": "sha256:" + strings.Repeat("b", 64),
				"exit_code":            tc.exitCode, "timed_out": tc.timedOut, "timeout_kind": tc.timeoutKind,
				"command": tc.command, "packages": tc.packages, "diagnostic": tc.name,
			}
			if tc.gap != "" {
				fields["gap"] = tc.gap
			}
			if tc.omitArtifactID {
				delete(fields, "artifact_id")
			}
			wire := raw(t, fields)

			gap, err := verifyTestEvidence(wire)
			if gap != tc.wantGap || (err == nil) != tc.wantGap {
				t.Fatalf("gate gap = %v, error = %v, want gap = %v", gap, err, tc.wantGap)
			}
			var value any
			if err := json.Unmarshal(wire, &value); err != nil {
				t.Fatal(err)
			}
			if err := schema.Properties["test_verification"].Validate(value); (err == nil) != tc.schemaValid {
				t.Fatalf("schema error = %v, want valid = %v", err, tc.schemaValid)
			}
		})
	}
}
