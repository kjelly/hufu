package main

import (
	"strings"
	"testing"
)

// TestValidFindingDecision keeps the evidence checks that remain after the
// field length limits were removed (issue #168): the reason must carry text,
// the evidence must be the artifact that was read, and an actionable decision
// needs a title, trigger and impact however long they are.
func TestValidFindingDecision(t *testing.T) {
	t.Parallel()
	const artifact = "artifact:sha256:read"
	long := func(n int) string { return strings.Repeat("字", n) }
	complete := plannedFinding{ArtifactID: artifact, Complete: true}
	tests := []struct {
		name     string
		decision findingDecision
		planned  plannedFinding
		want     bool
	}{
		{"704-character inconclusive reason", findingDecision{Disposition: "inconclusive", Reason: long(704), Evidence: []string{artifact}}, plannedFinding{ArtifactID: artifact}, true},
		{"blank reason", findingDecision{Disposition: "inconclusive", Reason: " \n\t", Evidence: []string{artifact}}, complete, false},
		{"evidence that was not read", findingDecision{Disposition: "inconclusive", Reason: "r", Evidence: []string{"artifact:sha256:other"}}, complete, false},
		{"no evidence", findingDecision{Disposition: "inconclusive", Reason: "r"}, complete, false},
		{"long actionable fields", findingDecision{Disposition: "actionable", Reason: long(900), Title: long(300), Trigger: long(800), Impact: long(800), Evidence: []string{artifact}}, complete, true},
		{"actionable without title", findingDecision{Disposition: "actionable", Reason: "r", Title: " ", Trigger: "t", Impact: "i", Evidence: []string{artifact}}, complete, false},
		{"hypothetical checkpoint without an observed impact", findingDecision{Disposition: "low_priority", Reason: "if a checkpoint existed", Evidence: []string{artifact}}, complete, false},
		{"unresolved source request", findingDecision{Disposition: "low_priority", Reason: "unknown caller", Trigger: "t", Impact: "i", Requests: []codeLocation{{Path: "caller.go", Side: "new", Line: "1"}}, Evidence: []string{artifact}}, complete, false},
		{"actionable without trigger", findingDecision{Disposition: "actionable", Reason: "r", Title: "t", Impact: "i", Evidence: []string{artifact}}, complete, false},
		{"actionable without impact", findingDecision{Disposition: "actionable", Reason: "r", Title: "t", Trigger: "g", Evidence: []string{artifact}}, complete, false},
		{"actionable on incomplete evidence", findingDecision{Disposition: "actionable", Reason: "r", Title: "t", Trigger: "g", Impact: "i", Evidence: []string{artifact}}, plannedFinding{ArtifactID: artifact}, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := validFindingDecision(test.decision, test.planned); got != test.want {
				t.Fatalf("validFindingDecision = %t, want %t", got, test.want)
			}
		})
	}
}

func TestRefutationWithSecondaryGap(t *testing.T) {
	d := findingDecision{Disposition: "refuted", RefutesAnchor: true, Reason: "the changed guard rejects nil before use", Evidence: []string{"read"}}
	e := plannedFinding{ArtifactID: "read", AnchorVerified: true}
	if !validFindingDecision(d, e) {
		t.Fatal("direct contradiction rejected")
	}
	e.AnchorVerified = false
	if validFindingDecision(d, e) {
		t.Fatal("unverified anchor accepted")
	}
	e.AnchorVerified = true
	d.RefutesAnchor = false
	if validFindingDecision(d, e) {
		t.Fatal("unexplained secondary gap accepted")
	}
	d.Title, d.Trigger, d.Impact = "title", "trigger", "impact"
	for _, disposition := range []string{"actionable", "low_priority"} {
		d.Disposition = disposition
		if validFindingDecision(d, e) {
			t.Fatal("incomplete evidence promoted")
		}
	}
}
