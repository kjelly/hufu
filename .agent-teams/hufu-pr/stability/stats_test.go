package main

import (
	"strings"
	"testing"
	"time"
)

func intPtr(v int) *int       { return &v }
func boolPtr(v bool) *bool    { return &v }
func int64Ptr(v int64) *int64 { return &v }

var testVersion = Version{HufuRevision: "aaaa", TeamRevision: "bbbb", SettingsID: "s1"}

// testSet has one target per scenario; it is not a valid benchmark set.
func testSet(n int) SampleSet {
	set := SampleSet{Repository: "o/r", SelectedOn: "2026-01-01", Selection: "test"}
	for i := 1; i <= n; i++ {
		set.Targets = append(set.Targets, Sample{Number: i, Classes: []string{"small"}, MustReport: i == 1})
	}
	return set
}

// rec builds a record for target number n started at minute m.
func rec(n, m int, outcome string, repairs *int, edit func(*Record)) Record {
	r := Record{
		Target: testSet(n).target(n), Version: testVersion, Source: "live",
		RunID:     "run-" + string(rune('a'+n)) + "-" + string(rune('0'+m)),
		StartedAt: time.Date(2026, 1, 1, 0, m, 0, 0, time.UTC),
		Outcome:   outcome, RepairsAttempted: repairs, ReportReadable: boolPtr(true), Published: boolPtr(false),
	}
	if outcome == "completed" {
		r.Acceptance = "passed"
	} else {
		r.BlockedStage, r.BlockedReason = "integrate-pr", "policy_violation"
	}
	if edit != nil {
		edit(&r)
	}
	return r
}

func TestSummarizeJudgesEachTargetByItsFirstExecution(t *testing.T) {
	cases := []struct {
		name string
		runs []Record
		want string
	}{
		{"completes without repair", []Record{rec(1, 0, "completed", intPtr(0), nil)}, catDirect},
		{"completes after automatic repair", []Record{rec(1, 0, "completed", intPtr(2), nil)}, catAutoRepaired},
		{"rerun does not replace the first failure", []Record{
			rec(1, 0, "blocked", intPtr(1), nil),
			rec(1, 1, "completed", intPtr(0), func(r *Record) { r.Intervention = interventionNewSession }),
		}, catCompletedLater},
		{"later record listed first in the file", []Record{
			rec(1, 5, "completed", intPtr(0), func(r *Record) { r.Intervention = interventionManual }),
			rec(1, 0, "blocked", intPtr(0), nil),
		}, catCompletedLater},
		{"never completes", []Record{rec(1, 0, "blocked", intPtr(3), nil), rec(1, 1, "partial", intPtr(0), nil)}, catIncomplete},
		{"completed without acceptance is not completed", []Record{rec(1, 0, "completed", intPtr(0), func(r *Record) { r.Acceptance = "not_configured" })}, catIncomplete},
		{"unreadable report is not completed", []Record{rec(1, 0, "completed", intPtr(0), func(r *Record) { r.ReportReadable = boolPtr(false) })}, catIncomplete},
		{"missing outcome", []Record{rec(1, 0, "", nil, nil)}, catUndetermined},
		{"missing report check", []Record{rec(1, 0, "completed", intPtr(0), func(r *Record) { r.ReportReadable = nil })}, catUndetermined},
		{"missing repair count", []Record{rec(1, 0, "completed", nil, nil)}, catRepairUnknown},
		{"only a follow-up recorded", []Record{rec(1, 0, "completed", intPtr(0), func(r *Record) { r.Intervention = interventionManual })}, catFirstMissing},
		{"publication enabled", []Record{rec(1, 0, "completed", intPtr(0), func(r *Record) { r.Published = boolPtr(true) })}, catNotReadOnly},
		{"never run", nil, catNotRun},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf strings.Builder
			for _, r := range tc.runs {
				mustAppend(t, &buf, r)
			}
			records, _, err := readRecords(strings.NewReader(buf.String()))
			if err != nil {
				t.Fatal(err)
			}
			g := summarize(testSet(1), records, 0).Groups[0]
			if got := g.Targets[0].Category; got != tc.want {
				t.Fatalf("category = %s, want %s", got, tc.want)
			}
			if tc.want != catDirect && g.Direct.Num != 0 {
				t.Fatalf("direct numerator = %d for %s", g.Direct.Num, tc.want)
			}
			if wantDen := map[bool]int{true: 1, false: 0}[inDenominator(tc.want)]; g.Direct.Den != wantDen {
				t.Fatalf("denominator = %d, want %d", g.Direct.Den, wantDen)
			}
		})
	}
}

func TestSummarizeReportsRatesWithCountsAndMissingData(t *testing.T) {
	records := []Record{
		rec(1, 0, "completed", intPtr(0), func(r *Record) { r.DurationMS, r.TotalTokens, r.Retries = int64Ptr(100), int64Ptr(10), intPtr(0) }),
		rec(2, 0, "completed", intPtr(1), func(r *Record) { r.DurationMS, r.Retries = int64Ptr(300), intPtr(2) }),
		rec(3, 0, "blocked", intPtr(2), nil),
		rec(3, 1, "completed", intPtr(0), func(r *Record) { r.Intervention = interventionManual }),
		rec(4, 0, "blocked", intPtr(0), func(r *Record) { r.BlockedStage = "analyze-pr" }),
		rec(5, 0, "", nil, nil),
		rec(9, 0, "completed", intPtr(0), nil), // outside the sample set
	}
	sum := summarize(testSet(6), records, 0)
	g := sum.Groups[0]
	if g.Direct != (Rate{1, 5}) || g.Cumulative != (Rate{2, 5}) || g.RepairSuccess != (Rate{1, 2}) {
		t.Fatalf("direct %v cumulative %v repair %v", g.Direct, g.Cumulative, g.RepairSuccess)
	}
	if sum.Outside != 1 || len(g.Missing) != 2 {
		t.Fatalf("outside %d, missing %v", sum.Outside, g.Missing)
	}
	if g.Duration.N != 2 || g.Duration.Missing != 3 || g.Duration.Median != 200 || g.Tokens.N != 1 || g.Tokens.Missing != 4 {
		t.Fatalf("duration %+v tokens %+v", g.Duration, g.Tokens)
	}
	wantBlocks := []Block{{"analyze-pr", "policy_violation", 1}, {"integrate-pr", "policy_violation", 1}}
	if len(g.Blocks) != 2 || g.Blocks[0] != wantBlocks[0] || g.Blocks[1] != wantBlocks[1] {
		t.Fatalf("blocks = %+v", g.Blocks)
	}
	if got := g.verdict(6); !strings.HasPrefix(got, "not evaluable") {
		t.Fatalf("verdict with an unrun target = %q", got)
	}
}

func TestSummarizeKeepsVersionsApart(t *testing.T) {
	other := rec(1, 1, "blocked", intPtr(0), func(r *Record) { r.Version.HufuRevision = "cccc" })
	sum := summarize(testSet(1), []Record{rec(1, 0, "completed", intPtr(0), nil), other}, 0)
	if len(sum.Groups) != 2 {
		t.Fatalf("groups = %d, want one per version", len(sum.Groups))
	}
	for _, g := range sum.Groups {
		if g.Direct.Den != 1 {
			t.Fatalf("%s: denominator %d", g.Version, g.Direct.Den)
		}
	}
}

func TestRatesAndVerdictAtTheThresholds(t *testing.T) {
	cases := []struct {
		direct, cumulative Rate
		live               int
		want               string
	}{
		{Rate{29, 30}, Rate{30, 30}, 30, "met"},
		{Rate{28, 30}, Rate{30, 30}, 30, "not met"},
		{Rate{29, 30}, Rate{29, 30}, 30, "not met"},
		{Rate{29, 29}, Rate{29, 29}, 29, "not evaluable: 29 of 30 sample targets have a live first execution"},
		{Rate{30, 30}, Rate{30, 30}, 12, "not evaluable: 12 of 30 sample targets have a live first execution"},
	}
	for _, tc := range cases {
		g := Group{Direct: tc.direct, Cumulative: tc.cumulative, Live: tc.live}
		if got := g.verdict(30); got != tc.want {
			t.Errorf("%v/%v live %d: verdict %q, want %q", tc.direct, tc.cumulative, tc.live, got, tc.want)
		}
	}
	if got := (Rate{}).String(); got != "no samples (0/0)" {
		t.Errorf("empty rate = %q", got)
	}
	if got := newDist(nil, 3).String(); got != "no samples (missing 3)" {
		t.Errorf("empty distribution = %q", got)
	}
}

func TestRedoneWorkCountsCompletedTasksExecutedAgain(t *testing.T) {
	task := func(key, status string, changed *bool) TaskState {
		return TaskState{Key: key, Status: status, Changed: changed}
	}
	first := &Record{Tasks: []TaskState{task("fetch-pr/1", "done", boolPtr(true)), task("analyze-pr/1", "done", boolPtr(true)), task("integrate-pr/1", "blocked", boolPtr(true))}}
	cases := []struct {
		name                   string
		later                  *Record
		redone, prior, unknown int
	}{
		{"resume reuses finished work", &Record{Tasks: []TaskState{task("fetch-pr/1", "done", boolPtr(false)), task("analyze-pr/1", "done", boolPtr(false)), task("integrate-pr/1", "done", boolPtr(true))}}, 0, 2, 0},
		{"new session repeats it", &Record{Tasks: []TaskState{task("fetch-pr/1", "done", boolPtr(true)), task("analyze-pr/1", "done", boolPtr(true)), task("integrate-pr/1", "done", boolPtr(true))}}, 2, 2, 0},
		{"routes not recorded", &Record{Tasks: []TaskState{task("fetch-pr/1", "done", nil)}}, 0, 0, 1},
		{"no tasks recorded", &Record{}, 0, 0, 1},
	}
	for _, tc := range cases {
		redone, prior, unknown := redoneWork([]*Record{first, tc.later})
		if redone != tc.redone || prior != tc.prior || unknown != tc.unknown {
			t.Errorf("%s: got %d/%d unknown %d", tc.name, redone, prior, unknown)
		}
	}
}

func TestAssessNeverCountsAnUnfinishedReviewAsDefectFree(t *testing.T) {
	records := []Record{rec(1, 0, "completed", intPtr(0), nil), rec(2, 0, "blocked", intPtr(0), nil), rec(3, 0, "completed", intPtr(0), nil), rec(5, 0, "completed", intPtr(0), nil)}
	set := AnnotationSet{Annotations: []Annotation{
		{Target: "o/r#1", RunID: records[0].RunID, Scope: "whole diff", Findings: []AnnotatedFinding{
			{ID: "a", Verdict: verdictConfirmed, ReportedSeverity: "high", ExpectedSeverity: "medium"},
			{ID: "b", Verdict: verdictConfirmed, ReportedSeverity: "low", ExpectedSeverity: "low", EvidenceLost: true},
			{ID: "c", Verdict: verdictFalsePositive},
			{ID: "d", Verdict: verdictMissed},
			{ID: "e", Verdict: verdictUndetermined},
			{ID: "f", Verdict: verdictConfirmed},
		}},
		{Target: "o/r#2", RunID: records[1].RunID, Scope: "whole diff"},
		{Target: "o/r#3", RunID: records[2].RunID, Scope: "whole diff"},
		{Target: "o/r#4", RunID: "run-unknown", Scope: "whole diff"},
		{Target: "o/r#9", RunID: records[3].RunID, Scope: "whole diff"},
	}}
	q := assess(set, records)
	if len(q.Assessed) != 2 || q.ZeroFound != 1 || len(q.NotAssessed) != 3 {
		t.Fatalf("assessed %d, zero %d, not assessed %v", len(q.Assessed), q.ZeroFound, q.NotAssessed)
	}
	if q.Confirmed != 3 || q.FalsePositives != 1 || q.Missed != 1 || q.Undetermined != 1 || q.EvidenceLost != 1 || q.SeverityChanged != 1 || q.SeverityUnknown != 1 {
		t.Fatalf("quality = %+v", q)
	}
	if !strings.Contains(q.NotAssessed[0], "not counted as defect-free") {
		t.Fatalf("blocked run note = %q", q.NotAssessed[0])
	}
}
