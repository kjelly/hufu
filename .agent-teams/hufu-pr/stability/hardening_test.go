package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	completedRun = "run-20261216T113047.481466177Z-7b225f5fc7da"
	fixtureBase  = "438a5269b53562ad3e3111c37ef45f5c33dc2cf4"
	fixtureHead  = "5ec6ef7548169e463ed8c0a012ad00aaf3f2b2fd"
)

// stoppedReport is a saved report of kjelly/hufu#180 whose tasks ended in
// the given statuses, written as "stage:status".
func stoppedReport(outcome string, tasks ...string) []byte {
	var list []string
	for _, task := range tasks {
		stage, status, _ := strings.Cut(task, ":")
		list = append(list, fmt.Sprintf(`{"plan_task_id":%q,"Status":%q}`, stage, status))
	}
	return fmt.Appendf(nil, `{"report_markdown":"# r","report":{"run_id":"run-stopped","started_at":"2026-12-16T01:00:00Z",
"result":{"outcome":%q,"stop_reason":"stop","response":"r","run_inputs":{"inputs":[
{"name":"pr.target","value":{"repository":"kjelly/hufu","number":180}},{"name":"pr.publish-review","value":false}]}},
"tasks":[%s]}}`, outcome, strings.Join(list, ","))
}

// importAndReport imports one saved run and returns the report computed
// from the records it wrote.
func importAndReport(t *testing.T, report []byte, annotations string) string {
	t.Helper()
	dir := t.TempDir()
	saved, records := filepath.Join(dir, "report.json"), filepath.Join(dir, "records.jsonl")
	if err := os.WriteFile(saved, report, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(context.Background(), []string{"import", "-records", records, "-report", saved}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	args := []string{"report", "-samples", "samples.json", "-records", records}
	if annotations != "" {
		path := filepath.Join(dir, "annotations.json")
		if err := os.WriteFile(path, []byte(annotations), 0o600); err != nil {
			t.Fatal(err)
		}
		args = append(args, "-annotations", path)
	}
	var out strings.Builder
	if err := run(context.Background(), args, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestBlockedStageNamesTheTaskThatStopped(t *testing.T) {
	cases := []struct {
		name    string
		outcome string
		tasks   []string
		want    string
	}{
		{"a skipped task before the blocked one", "blocked", []string{"fetch-pr:done", "analyze-pr:skipped", "integrate-pr:blocked"}, "integrate-pr"},
		{"a failed task before skipped ones", "failed", []string{"fetch-pr:done", "analyze-pr:error", "integrate-pr:skipped"}, "analyze-pr"},
		{"an incomplete submission", "blocked", []string{"fetch-pr:protocol_incomplete", "analyze-pr:pending"}, "fetch-pr"},
		{"one stage stopped twice", "blocked", []string{"fetch-pr:done", "analyze-pr:blocked", "analyze-pr:blocked"}, "analyze-pr"},
		{"nothing stopped by itself", "blocked", []string{"fetch-pr:done", "analyze-pr:skipped", "integrate-pr:pending"}, ""},
		{"an interrupted task", "interrupted", []string{"fetch-pr:done", "analyze-pr:in_progress"}, ""},
		{"two stages stopped", "blocked", []string{"fetch-pr:blocked", "analyze-pr:error"}, ""},
		{"no tasks", "blocked", nil, ""},
		{"completed run", "completed", []string{"fetch-pr:done", "analyze-pr:skipped", "integrate-pr:blocked"}, ""},
		{"completed run, all done", "completed", []string{"fetch-pr:done", "analyze-pr:done"}, ""},
	}
	for _, tc := range cases {
		rec, err := recordFromReport(stoppedReport(tc.outcome, tc.tasks...), nil, nil)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if rec.BlockedStage != tc.want {
			t.Errorf("%s: blocked stage = %q, want %q", tc.name, rec.BlockedStage, tc.want)
		}
	}
}

func TestReportAttributesABlockToTheStoppedStage(t *testing.T) {
	cases := []struct {
		name  string
		tasks []string
		want  string
	}{
		{"blocked after a skip", []string{"fetch-pr:done", "analyze-pr:skipped", "integrate-pr:blocked"}, "- integrate-pr / stop: 1"},
		{"not determinable", []string{"fetch-pr:done", "analyze-pr:skipped"}, "- unknown / stop: 1"},
	}
	for _, tc := range cases {
		report := importAndReport(t, stoppedReport("blocked", tc.tasks...), "")
		if !strings.Contains(report, tc.want) || strings.Contains(report, "- analyze-pr /") {
			t.Errorf("%s: report lacks %q or blames the skipped stage:\n%s", tc.name, tc.want, report)
		}
	}
	if report := importAndReport(t, fixture(t, "completed-report.json"), ""); !strings.Contains(report, "by stage and reason:\n\n- none recorded") {
		t.Errorf("a completed run lists a blocked stage:\n%s", report)
	}
}

func TestTraceMustBelongToTheReportedRun(t *testing.T) {
	const usage = `"entries":[{"kind":"provider_invocation_settled","provider_invocation":{"usage":{"total_tokens":3}}},{"kind":"provider_invocation_settled","provider_invocation":{"usage":{"total_tokens":4}}}]`
	report := fixture(t, "completed-report.json")
	cases := []struct {
		name   string
		trace  []byte
		reject bool
		want   *int64
	}{
		{"same run", []byte(`{"data":{"run_id":"` + completedRun + `",` + usage + `}}`), false, int64Ptr(7)},
		{"same run, fixture", fixture(t, "completed-trace.json"), false, int64Ptr(504528)},
		{"same run without usage", []byte(`{"data":{"run_id":"` + completedRun + `","entries":[{"kind":"provider_invocation_settled","provider_invocation":{}}]}}`), false, nil},
		{"no trace", nil, false, nil},
		{"another run", []byte(`{"data":{"run_id":"run-other",` + usage + `}}`), true, nil},
		{"no run named", []byte(`{"data":{` + usage + `}}`), true, nil},
	}
	for _, tc := range cases {
		rec, err := recordFromReport(report, tc.trace, nil)
		if (err != nil) != tc.reject {
			t.Errorf("%s: err = %v, want rejection %v", tc.name, err, tc.reject)
			continue
		}
		if got := rec.TotalTokens; (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
			t.Errorf("%s: tokens = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestImportRejectsATraceOfAnotherRunWithoutWritingARecord(t *testing.T) {
	dir := t.TempDir()
	unnamed := filepath.Join(dir, "unnamed-trace.json")
	if err := os.WriteFile(unnamed, []byte(`{"data":{"entries":[{"kind":"provider_invocation_settled","provider_invocation":{"usage":{"total_tokens":9}}}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	records := filepath.Join(dir, "records.jsonl")
	for _, trace := range []string{"testdata/completed-trace.json", unnamed} {
		err := run(context.Background(), []string{"import", "-records", records, "-report", "testdata/blocked-report.json", "-trace", trace}, io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "trace") {
			t.Errorf("%s: err = %v, want a trace rejection", trace, err)
		}
		if _, err := os.Stat(records); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s: a record was written: %v", trace, err)
		}
	}
	// Control: the trace of the same run is accepted and summed, and a
	// run imported without a trace keeps its tokens missing.
	for _, args := range [][]string{
		{"-report", "testdata/completed-report.json", "-trace", "testdata/completed-trace.json"},
		{"-report", "testdata/blocked-report.json"},
	} {
		if err := run(context.Background(), append([]string{"import", "-records", records}, args...), io.Discard, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	var out strings.Builder
	if err := run(context.Background(), []string{"report", "-samples", "samples.json", "-records", records}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	// #175 is outside the sample set, so its missing tokens show in the record.
	if !strings.Contains(out.String(), "First execution tokens: n=1, missing 0, median 504528, max 504528, total 504528") {
		t.Errorf("report does not sum the run's own trace:\n%s", out.String())
	}
	got, _, err := readRecordFile(records)
	if err != nil || len(got) != 2 || got[0].TotalTokens != nil || *got[1].TotalTokens != 504528 {
		t.Fatalf("records = %+v, err = %v", got, err)
	}
}

// A live review whose trace names another run keeps its real record; only
// the token count is missing.
func TestLiveRunDropsATraceOfAnotherRun(t *testing.T) {
	fake, _ := fakeHufu(t)
	dir := t.TempDir()
	hufu := filepath.Join(dir, "hufu")
	script := "#!/bin/sh\n[ \"$1 $2\" = \"inspect trace\" ] && exec cat testdata/completed-trace.json\nexec '" + fake + "' \"$@\"\n"
	if err := os.WriteFile(hufu, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	l := liveRun{hufu: hufu, dir: filepath.Join(dir, "ws"), records: filepath.Join(dir, "records.jsonl"), set: testSet(1), log: io.Discard, now: time.Now,
		settings: Settings{ID: "s1", TeamRevision: "team1", RunTokens: 10, RunSeconds: 10, TokenBudget: 100, SecondsBudget: 100}}
	if err := l.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	records, _, err := readRecordFile(l.records)
	if err != nil || len(records) != 1 || records[0].RunID != "run-target-1" || !records[0].complete() || records[0].TotalTokens != nil {
		t.Fatalf("records = %+v, err = %v", records, err)
	}
}

// cancelOn cancels a benchmark when a progress line contains a marker.
type cancelOn struct {
	marker string
	cancel context.CancelFunc
}

func (c cancelOn) Write(p []byte) (int, error) {
	if strings.Contains(string(p), c.marker) {
		c.cancel()
	}
	return len(p), nil
}

func reviewRuns(t *testing.T, log string) int {
	t.Helper()
	calls, err := os.ReadFile(log)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count("\n"+string(calls), "\nrun ")
}

func TestLiveRunStoppedBeforeATargetStartsLeavesNoRecord(t *testing.T) {
	hufu, log := fakeHufu(t)
	dir := t.TempDir()
	l := liveRun{hufu: hufu, dir: filepath.Join(dir, "ws"), records: filepath.Join(dir, "records.jsonl"), set: testSet(3), log: io.Discard, now: time.Now,
		// Each fixture run reports 504528 tokens, so the budget covers two runs.
		settings: Settings{ID: "s1", TeamRevision: "team1", RunTokens: 600000, RunSeconds: 60, TokenBudget: 1200000, SecondsBudget: 6000}}

	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	if err := l.run(stopped); !errors.Is(err, context.Canceled) {
		t.Fatalf("stopped before the first target: err = %v", err)
	}
	if _, err := os.Stat(l.records); !errors.Is(err, os.ErrNotExist) || reviewRuns(t, log) != 0 {
		t.Fatalf("a stopped benchmark started %d reviews or wrote records (%v)", reviewRuns(t, log), err)
	}

	// Record the first target, then stop while the loop passes over it.
	one := l
	one.set = testSet(1)
	if err := one.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	between, cancel := context.WithCancel(context.Background())
	defer cancel()
	l.log = cancelOn{marker: "already recorded", cancel: cancel}
	if err := l.run(between); !errors.Is(err, context.Canceled) {
		t.Fatalf("stopped between targets: err = %v", err)
	}
	records, _, err := readRecordFile(l.records)
	if err != nil || len(records) != 1 || records[0].RunID != "run-target-1" || reviewRuns(t, log) != 1 {
		t.Fatalf("records = %+v, reviews = %d, err = %v", records, reviewRuns(t, log), err)
	}
	g := summarize(l.set, records, 0).Groups[0]
	if g.Direct.Den != 1 || g.Live != 1 || g.Counts[catNotRun] != 2 || g.Counts[catUndetermined] != 0 {
		t.Fatalf("denominator %d, live %d, counts %v", g.Direct.Den, g.Live, g.Counts)
	}

	// Continuing runs the second target, which an uncharged budget still
	// covers, and repeats nothing. The third no longer fits.
	l.log = io.Discard
	if err := l.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	records, duplicates, err := readRecordFile(l.records)
	if err != nil || duplicates != 0 || len(records) != 2 || reviewRuns(t, log) != 2 {
		t.Fatalf("records = %+v, duplicates = %d, reviews = %d, err = %v", records, duplicates, reviewRuns(t, log), err)
	}
	for i, r := range records {
		if r.RunID != fmt.Sprintf("run-target-%d", i+1) || *r.TotalTokens != 504528 {
			t.Errorf("record %d = %s with %v tokens", i+1, r.RunID, *r.TotalTokens)
		}
	}
}

func TestRunCommandStoppedBeforeStartingWritesNoRecord(t *testing.T) {
	hufu, log := fakeHufu(t)
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := run(ctx, []string{"run", "-live", "-hufu", hufu, "-dir", dir, "-review-models", "ollama/a,ollama/b",
		"-max-total-tokens", "10", "-max-duration", "10", "-token-budget", "100", "-time-budget", "100"}, io.Discard, io.Discard)
	if err == nil {
		t.Fatal("a stopped benchmark reported success")
	}
	if _, err := os.Stat(filepath.Join(dir, "records.jsonl")); !errors.Is(err, os.ErrNotExist) || reviewRuns(t, log) != 0 {
		t.Fatalf("a stopped benchmark started %d reviews or wrote records (%v)", reviewRuns(t, log), err)
	}
}

func TestAssessCountsARunAnnotatedTwiceOnce(t *testing.T) {
	records := []Record{rec(1, 0, "completed", intPtr(0), nil), rec(2, 0, "completed", intPtr(0), nil)}
	full := Annotation{Target: "o/r#1", RunID: records[0].RunID, Scope: "whole diff", Findings: []AnnotatedFinding{
		{ID: "a", Verdict: verdictConfirmed, ReportedSeverity: "high", ExpectedSeverity: "medium", EvidenceLost: true},
		{ID: "b", Verdict: verdictFalsePositive},
		{ID: "c", Verdict: verdictMissed},
		{ID: "d", Verdict: verdictMissed},
		{ID: "e", Verdict: verdictConfirmed},
	}}
	fullCopy := full
	fullCopy.Findings = append([]AnnotatedFinding{}, full.Findings...)
	changed := fullCopy
	changed.Findings = append([]AnnotatedFinding{}, full.Findings...)
	changed.Findings[1].Verdict = verdictConfirmed
	otherTarget := full
	otherTarget.Target = "o/r#2"
	empty := Annotation{Target: "o/r#2", RunID: records[1].RunID, Scope: "whole diff"}
	once := Quality{Confirmed: 2, FalsePositives: 1, Missed: 2, EvidenceLost: 1, SeverityChanged: 1, SeverityUnknown: 1}
	zero := Quality{ZeroFound: 1}
	cases := []struct {
		name        string
		annotations []Annotation
		want        Quality
		assessed    int
		unresolved  bool
	}{
		{"one annotation keeps its distinct findings", []Annotation{full}, once, 1, false},
		{"the same annotation three times", []Annotation{full, fullCopy, full}, withDuplicates(once, 2), 1, false},
		{"zero findings twice", []Annotation{empty, empty}, withDuplicates(zero, 1), 1, false},
		{"two runs, each repeated", []Annotation{full, empty, fullCopy, empty}, withDuplicates(Quality{Confirmed: 2, FalsePositives: 1, Missed: 2, EvidenceLost: 1, SeverityChanged: 1, SeverityUnknown: 1, ZeroFound: 1}, 2), 2, false},
		{"conflicting annotations", []Annotation{full, changed}, Quality{}, 0, true},
		{"annotations that disagree on the target", []Annotation{full, otherTarget}, Quality{}, 0, true},
		{"a repeat next to a conflict", []Annotation{full, changed, full}, withDuplicates(Quality{}, 1), 0, true},
		{"a conflict leaves the other run counted", []Annotation{full, empty, changed}, zero, 1, true},
	}
	for _, tc := range cases {
		q := assess(AnnotationSet{Annotations: tc.annotations}, records)
		got := q
		got.Assessed, got.NotAssessed = nil, nil
		if fmt.Sprint(got) != fmt.Sprint(tc.want) || len(q.Assessed) != tc.assessed {
			t.Errorf("%s: quality = %+v with %d assessed, want %+v with %d", tc.name, got, len(q.Assessed), tc.want, tc.assessed)
		}
		if unresolved := len(q.NotAssessed) == 1 && strings.Contains(q.NotAssessed[0], "reconciled"); unresolved != tc.unresolved || (!tc.unresolved && len(q.NotAssessed) != 0) {
			t.Errorf("%s: not assessed = %v", tc.name, q.NotAssessed)
		}
	}
}

func withDuplicates(q Quality, n int) Quality {
	q.Duplicates = n
	return q
}

func TestReportCountsARepeatedAnnotationOnce(t *testing.T) {
	const one = `{"target":"kjelly/hufu#180","run_id":"` + completedRun + `","scope":"whole diff","findings":[{"id":"1","verdict":"missed"},{"id":"2","verdict":"false_positive","evidence_lost":true}]}`
	const other = `{"target":"kjelly/hufu#180","run_id":"` + completedRun + `","scope":"whole diff","findings":[{"id":"1","verdict":"confirmed"}]}`
	cases := []struct {
		name        string
		annotations string
		want        []string
	}{
		{"repeated", one + "," + one, []string{"Annotated runs assessed: 1 ", "False positives: 1. Missed findings: 1.", "Repeated identical annotations ignored: 1.", "Findings with lost evidence: 1."}},
		{"conflicting", one + "," + other, []string{"Annotated runs assessed: 0 ", "Confirmed findings: 0. False positives: 0. Missed findings: 0.", "2 annotations with different content; none counted until they are reconciled"}},
	}
	for _, tc := range cases {
		report := importAndReport(t, fixture(t, "completed-report.json"), `{"annotations":[`+tc.annotations+`]}`)
		for _, want := range tc.want {
			if !strings.Contains(report, want) {
				t.Errorf("%s: report lacks %q:\n%s", tc.name, want, report[strings.Index(report, "## Review quality"):])
			}
		}
	}
}

func TestFrozenSHAsAcceptOnlyFullLowercaseSHAs(t *testing.T) {
	scope := func(fields string) string { return `{"outputs":{"scope":{` + fields + `}}}` }
	cases := []struct {
		name, output, base, head string
	}{
		{"both valid", scope(`"base_sha":"` + fixtureBase + `","head_sha":"` + fixtureHead + `"`), fixtureBase, fixtureHead},
		{"short head", scope(`"base_sha":"` + fixtureBase + `","head_sha":"` + fixtureHead[:39] + `"`), fixtureBase, ""},
		{"abbreviated base", scope(`"base_sha":"` + fixtureBase[:12] + `","head_sha":"` + fixtureHead + `"`), "", fixtureHead},
		{"long head", scope(`"base_sha":"` + fixtureBase + `","head_sha":"` + fixtureHead + `0"`), fixtureBase, ""},
		{"uppercase base", scope(`"base_sha":"` + strings.ToUpper(fixtureBase) + `","head_sha":"` + fixtureHead + `"`), "", fixtureHead},
		{"non-hexadecimal head", scope(`"base_sha":"` + fixtureBase + `","head_sha":"g` + fixtureHead[1:] + `"`), fixtureBase, ""},
		{"surrounding space", scope(`"base_sha":" ` + fixtureBase[1:] + `","head_sha":"` + fixtureHead + `"`), "", fixtureHead},
		{"missing head", scope(`"base_sha":"` + fixtureBase + `"`), fixtureBase, ""},
		{"missing base", scope(`"head_sha":"` + fixtureHead + `"`), "", fixtureHead},
		{"both missing", scope(``), "", ""},
		{"both invalid", scope(`"base_sha":"main","head_sha":"HEAD"`), "", ""},
		{"not JSON", "fetched", "", ""},
	}
	for _, tc := range cases {
		if base, head := frozenSHAs(tc.output); base != tc.base || head != tc.head {
			t.Errorf("%s: got %q / %q, want %q / %q", tc.name, base, head, tc.base, tc.head)
		}
	}
}

func TestReportDoesNotPresentAnInvalidFrozenSHAAsVerified(t *testing.T) {
	saved := string(fixture(t, "completed-report.json"))
	const original = "| 438a5269b535 / 5ec6ef754816 | "
	cases := []struct {
		name, old, new, want string
	}{
		{"valid", fixtureHead, fixtureHead, original + "438a5269b535 / 5ec6ef754816 | auto_repaired |"},
		{"uppercase head", fixtureHead, strings.ToUpper(fixtureHead), original + "438a5269b535 / unknown | auto_repaired |"},
		{"abbreviated base", fixtureBase, fixtureBase[:12], original + "unknown / 5ec6ef754816 | auto_repaired |"},
		{"other valid head", fixtureHead, fixtureBase, original + "438a5269b535 / 438a5269b535 (differs) | auto_repaired |"},
	}
	for _, tc := range cases {
		if !strings.Contains(saved, tc.old) {
			t.Fatalf("%s: fixture lacks %s", tc.name, tc.old)
		}
		report := importAndReport(t, []byte(strings.ReplaceAll(saved, tc.old, tc.new)), "")
		if !strings.Contains(report, tc.want) {
			t.Errorf("%s: report lacks %q:\n%s", tc.name, tc.want, report)
		}
	}
}
