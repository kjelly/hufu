package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestBatchedReviewReportLinksVerifiedBytesAndRetainsVerdicts(t *testing.T) {
	directory := t.TempDir()
	appendix := filepath.Join(directory, "appendix")
	findings := []canonicalFinding{{Location: "review.go:42", Sources: []findingSource{{TaskID: "review", Index: 0}}}}
	records := map[string]record{
		"review": {Kind: "review", Findings: []finding{{Summary: "Retain partial results", Detail: "A retry otherwise repeats accepted work", Severity: "warning"}}},
		"critic": {Kind: "critique", InputReview: []inputReview{{TaskID: "review"}}, Decisions: []decision{{Verdict: "confirmed", Severity: "warning", Rationale: "The receipt proves completed work"}}},
	}
	report, err := renderBatchedReport(reportCompletion{Summary: "Reviewed the frozen scope"}, findings, []string{"review", "critic"}, records, []byte(`{"passed":false,"exit_code":1,"diagnostic":"fixture failed"}`), appendix)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"退出碼 `1`", "fixture failed", "review.go:42", "A retry otherwise repeats accepted work", "confirmed", "The receipt proves completed work", "依確認的嚴重度修正後重新驗證。", appendix} {
		if !strings.Contains(report, want) {
			t.Fatalf("reader report omitted %q", want)
		}
	}
	ref, err := writeBatchedReportArtifact(directory, "review_report.md", "review_report_markdown", []byte(report))
	if err != nil {
		t.Fatal(err)
	}
	cas := filepath.Join(directory, ref.ID)
	if err := os.Rename(filepath.Join(directory, ref.Path), cas); err != nil {
		t.Fatal(err)
	}
	link := raw(t, cas)
	if err := verifyBatchedReportArtifact(directory, ref, link); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cas, []byte(strings.Replace(report, "confirmed", "corrupted", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := verifyBatchedReportArtifact(directory, ref, link); err == nil {
		t.Fatal("an altered reader report passed terminal verification")
	}
}

func TestBatchedReportPartitionsAuditEvidenceWithoutDroppingRows(t *testing.T) {
	const count = 1940
	record := raw(t, map[string]string{"summary": strings.Repeat("content", 2700)})
	sources := make([]inputReview, 0, count)
	for index := range count {
		sources = append(sources, inputReview{TaskID: strconv.Itoa(index + 1), Record: record})
	}
	data := raw(t, map[string]any{"audit_complete": true, "input_review": sources, "canonical_findings": []any{}, "gap_resolutions": []any{}, "supplement_outcomes": []any{}})
	directory := t.TempDir()
	root, pages, err := partitionCanonicalReport(directory, data)
	if err != nil || len(pages) < 2 || len(root) >= 4096 {
		t.Fatalf("report did not publish a compact page index: pages=%d err=%v", len(pages), err)
	}
	var rebuilt []inputReview
	for _, ref := range pages {
		path := filepath.Join(directory, ref.ID)
		if err := os.Rename(filepath.Join(directory, ref.Path), path); err != nil {
			t.Fatal(err)
		}
		body, err := readSnapshotArtifact(directory, ref)
		if err != nil {
			t.Fatal(err)
		}
		var rows []inputReview
		if err := json.Unmarshal(body, &rows); err != nil {
			t.Fatal(err)
		}
		rebuilt = append(rebuilt, rows...)
	}
	if len(rebuilt) != len(sources) {
		t.Fatalf("rebuilt report contains %d of %d accepted source rows", len(rebuilt), len(sources))
	}
	for index, row := range rebuilt {
		if row.TaskID != sources[index].TaskID || string(row.Record) != string(sources[index].Record) {
			t.Fatalf("audit page changed row %d", index)
		}
	}
}

func TestBatchedReportRequiresEveryBoundGroup(t *testing.T) {
	fixture := gateFixture(t)
	fixture.Tasks = nil
	const explanation = "The verified source ranges do not include the caller."
	for index := range 70 {
		id := strconv.Itoa(index + 1)
		review := record{Kind: "review", Revision: "frozen-head", Key: "unit-" + id, Lens: "general"}
		status := "success"
		if index == 0 {
			status = "completed_with_gaps"
			review.Gaps = []json.RawMessage{raw(t, sourceGap{
				Kind: "missing_dependency", Description: "Caller is outside the workset", MissingEvidence: "Caller source",
				RequestedEvidence: []requestedEvidence{{Path: "caller.go", Ranges: []evidenceRange{}}}, Limitations: []sourceLimitation{},
			})}
		}
		fixture.Tasks = append(fixture.Tasks, fixtureTask(t, id, "review-primary-workset", status, payload{Record: raw(t, review)}, review, nil))
	}
	current, err := projectedFixture(fixture, "run-1")
	if err != nil {
		t.Fatal(err)
	}
	inventory, err := collectReviewHandoffs(current)
	if err != nil {
		t.Fatal(err)
	}
	tasks, values, records, err := collectReportSources(current)
	if err != nil || len(inventory.Batches) != 3 {
		t.Fatalf("unable to plan grouped report fixture: %v", err)
	}
	for index, batch := range inventory.Batches {
		var bound []inputReview
		result := payload{GapResolutions: []gapResolution{}}
		for _, id := range batch.SourceTaskIDs {
			bound = append(bound, inputReview{TaskID: id, Hash: tasks[id].Result.Payload.Hash, Record: values[id].Record})
			if id == "1" {
				result.GapResolutions = append(result.GapResolutions, gapResolution{TaskID: id, Status: "retained", Evidence: []string{}, Explanation: explanation})
			}
		}
		result.InputReview = bound
		item := fixtureTask(t, strconv.Itoa(100+index), reviewBatchedReportContract, "success", result, record{}, batch.SourceTaskIDs)
		fixture.Tasks = append(fixture.Tasks, item)
	}
	current, err = projectedFixture(fixture, "run-1")
	if err != nil {
		t.Fatal(err)
	}
	resolutions, err := verifyBatchedReportInputs(current, inventory, tasks, values, records)
	if err != nil {
		t.Fatalf("verified group plan rejected: %v", err)
	}
	if len(resolutions) != 1 || resolutions[0].TaskID != "1" || resolutions[0].Explanation != explanation {
		t.Fatalf("grouped report changed the source gap or its explanation: %+v", resolutions)
	}
	last := len(current.Tasks) - 1
	if _, err := verifyBatchedReportInputs(sourceSession{Tasks: current.Tasks[:last]}, inventory, tasks, values, records); err == nil {
		t.Fatal("missing terminal group was accepted")
	}
	var bad payload
	if err := json.Unmarshal(current.Tasks[last].Result.Payload.Value, &bad); err != nil {
		t.Fatal(err)
	}
	bad.InputReview[0].Hash = "substituted"
	current.Tasks[last].Result.Payload.Value = raw(t, bad)
	if _, err := verifyBatchedReportInputs(current, inventory, tasks, values, records); err == nil {
		t.Fatal("substituted group source was accepted")
	}
}
