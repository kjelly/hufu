package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestImportedRunsProduceATraceableReportWithoutLocalDetails(t *testing.T) {
	dir := t.TempDir()
	records := filepath.Join(dir, "records.jsonl")
	imports := [][]string{
		{"-report", "testdata/blocked-report.json"},
		{"-report", "testdata/completed-report.json", "-trace", "testdata/completed-trace.json", "-routes", "testdata/completed-routes.json"},
		{"-report", "testdata/completed-report.json"}, // the same run again
	}
	for _, args := range imports {
		args = append([]string{"import", "-records", records, "-source", "offline_fixture", "-team-revision", "team1", "-settings-id", "s1"}, args...)
		if err := run(context.Background(), args, io.Discard, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	samples := filepath.Join(dir, "samples.json")
	if err := os.WriteFile(samples, fixture(t, "../samples.json"), 0o600); err != nil {
		t.Fatal(err)
	}
	annotations := filepath.Join(dir, "annotations.json")
	const ann = `{"annotations":[{"target":"kjelly/hufu#180","run_id":"run-20261216T113047.481466177Z-7b225f5fc7da","scope":"whole diff","findings":[{"id":"1","verdict":"missed"}]}]}`
	if err := os.WriteFile(annotations, []byte(ann), 0o600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := run(context.Background(), []string{"report", "-samples", samples, "-records", records, "-annotations", annotations}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	report := out.String()
	for _, want := range []string{
		"run-20261216T113047.481466177Z-7b225f5fc7da",
		"Routes used by first executions: ollama/glm-5.3-flash:cloud",
		"hufu 9009ab73ca5b+modified, team team1, settings s1",
		"Direct completion on the first execution: 0/1 (0.0%)",
		"Cumulative completion including automatic repair in the same run: 1/1 (100.0%)",
		"Success of first executions that entered automatic repair: 1/1 (100.0%)",
		"Duplicate records ignored: 1. Records outside the sample set ignored: 1.",
		"| kjelly/hufu#180 | sensitive | 438a5269b535 / 5ec6ef754816 | 438a5269b535 / 5ec6ef754816 | auto_repaired |",
		"kjelly/hufu#255: not_run",
		"kjelly/hufu#263: not_run",
		"not evaluable: 0 of 34 sample targets have a live first execution",
		"Missed findings: 1",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("report lacks %q", want)
		}
	}
	for _, private := range []string{"/home/", "private-checkout", "Synthetic", dir} {
		if strings.Contains(report, private) {
			t.Errorf("report leaks %q", private)
		}
	}
}

func TestReportWithoutRecordsStatesThatNothingRan(t *testing.T) {
	var out strings.Builder
	if err := run(context.Background(), []string{"report", "-samples", "samples.json"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Direct completion on the first execution: no samples (0/0)", "| not_run | 34 |", "No annotation file was supplied"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("report lacks %q", want)
		}
	}
}

// fakeHufu records each invocation and answers the read commands from the
// completed fixture, naming the run after the per-target workspace.
func fakeHufu(t *testing.T) (path, log string) {
	t.Helper()
	dir := t.TempDir()
	log = filepath.Join(dir, "calls.log")
	abs, err := filepath.Abs("testdata")
	if err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
echo "$*" >> "` + log + `"
ws=""; prev=""
for a in "$@"; do [ "$prev" = "--workspace" ] && ws=$(basename "$a"); prev="$a"; done
case "$1 $2" in
  "results report") sed "s/run-20261216T113047.481466177Z-7b225f5fc7da/run-target-$ws/" "` + abs + `/completed-report.json" ;;
  "inspect trace") sed "s/run-20261216T113047.481466177Z-7b225f5fc7da/$3/" "` + abs + `/completed-trace.json" ;;
  "inspect routes") exit 1 ;;
  "run --team") exit 7 ;;
esac
`
	path = filepath.Join(dir, "hufu")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path, log
}

func TestLiveRunRequiresExplicitOptInAndBudgets(t *testing.T) {
	hufu, log := fakeHufu(t)
	base := []string{"run", "-hufu", hufu, "-dir", t.TempDir(), "-review-models", "ollama/a,ollama/b"}
	budgets := []string{"-max-total-tokens", "10", "-max-duration", "10", "-token-budget", "100", "-time-budget", "100"}
	cases := []struct {
		name string
		args []string
	}{
		{"no opt-in", append(append([]string{}, base...), budgets...)},
		{"opt-in without limits", append(append([]string{}, base...), "-live")},
		{"budget below one run", append(append([]string{}, base...), "-live", "-max-total-tokens", "10", "-max-duration", "10", "-token-budget", "5", "-time-budget", "100")},
		{"one review model", append([]string{"run", "-hufu", hufu, "-dir", t.TempDir(), "-review-models", "ollama/a", "-live"}, budgets...)},
	}
	for _, tc := range cases {
		if err := run(context.Background(), tc.args, io.Discard, io.Discard); err == nil {
			t.Errorf("%s: started", tc.name)
		}
	}
	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Fatalf("hufu was invoked before the benchmark was authorized: %v", err)
	}
}

func TestLiveRunExecutesEachTargetOnceWithinTheBudget(t *testing.T) {
	hufu, log := fakeHufu(t)
	dir := t.TempDir()
	set := testSet(3)
	set.Targets[1].Classes = []string{"dual_model"}
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l := liveRun{hufu: hufu, dir: filepath.Join(dir, "ws"), records: filepath.Join(dir, "records.jsonl"), set: set, log: io.Discard,
		now: func() time.Time { return clock },
		// Each fixture run reports 504528 tokens, so the budget covers two runs.
		settings: Settings{ID: "s1", HufuVersion: "hufu dev+0123456789ab.dirty", TeamRevision: "team1", ReviewModels: []string{"ollama/a", "ollama/b"}, RunTokens: 600000, RunSeconds: 60, TokenBudget: 1200000, SecondsBudget: 6000}}
	// Continuing with the same budget starts nothing: the first pass spent it.
	for pass, want := range []int{2, 2, 3} {
		if pass == 2 {
			l.settings.TokenBudget += 600000
		}
		if err := l.run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got, _, err := readRecordFile(l.records); err != nil || len(got) != want {
			t.Fatalf("pass %d: %d records, want %d (%v)", pass+1, len(got), want, err)
		}
	}
	records, duplicates, err := readRecordFile(l.records)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 3 || duplicates != 0 {
		t.Fatalf("records %d, duplicates %d", len(records), duplicates)
	}
	for _, r := range records {
		if r.Source != "live" || r.Version != (Version{HufuRevision: "0123456789ab", HufuModified: true, TeamRevision: "team1", SettingsID: "s1"}) || !r.complete() || r.Tasks[0].Changed != nil {
			t.Fatalf("record = %+v", r)
		}
	}
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	var runs []string
	for _, line := range strings.Split(string(calls), "\n") {
		if strings.HasPrefix(line, "run ") {
			runs = append(runs, line)
		}
	}
	if len(runs) != 3 {
		t.Fatalf("review runs = %d, want one per target:\n%s", len(runs), calls)
	}
	for i, line := range runs {
		for _, want := range []string{"--new", "--max-total-tokens 600000", "--max-duration 60", "pr.publish-review=false", `"number":` + string(rune('1'+i))} {
			if !strings.Contains(line, want) {
				t.Errorf("run %d lacks %q: %s", i+1, want, line)
			}
		}
		if dual := strings.Contains(line, `pr.review-models=["ollama/a","ollama/b"]`); dual != (i == 1) {
			t.Errorf("run %d dual-model input = %v", i+1, dual)
		}
	}
}

// An unreadable first execution must stay in the denominator of the version
// it ran with, next to the runs whose reports were saved.
func TestLiveRunKeepsAnUnreadableRunInItsVersion(t *testing.T) {
	fake, _ := fakeHufu(t)
	dir := t.TempDir()
	hufu := filepath.Join(dir, "hufu")
	script := "#!/bin/sh\ncase \"$*\" in *ws/s1/2*) exit 1 ;; esac\nexec '" + fake + "' \"$@\"\n"
	if err := os.WriteFile(hufu, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	l := liveRun{hufu: hufu, dir: filepath.Join(dir, "ws"), records: filepath.Join(dir, "records.jsonl"), set: testSet(2), log: io.Discard, now: time.Now,
		settings: Settings{ID: "s1", HufuVersion: "hufu dev+0123456789ab", TeamRevision: "team1", RunTokens: 600000, RunSeconds: 600, TokenBudget: 1200000, SecondsBudget: 6000}}
	if err := l.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	records, _, err := readRecordFile(l.records)
	if err != nil {
		t.Fatal(err)
	}
	sum := summarize(l.set, records, 0)
	if len(sum.Groups) != 1 {
		t.Fatalf("groups = %d, want one version", len(sum.Groups))
	}
	if g := sum.Groups[0]; g.Targets[1].Category != catUndetermined || g.Cumulative != (Rate{1, 2}) {
		t.Fatalf("category %s, cumulative %v", g.Targets[1].Category, g.Cumulative)
	}
}

func TestLiveRunReadsBackAnExecutionWhoseRecordWasLost(t *testing.T) {
	hufu, log := fakeHufu(t)
	dir := t.TempDir()
	l := liveRun{hufu: hufu, dir: filepath.Join(dir, "ws"), records: filepath.Join(dir, "records.jsonl"), set: testSet(1), log: io.Discard, now: time.Now,
		settings: Settings{ID: "s1", TeamRevision: "team1", RunTokens: 10, RunSeconds: 10, TokenBudget: 100, SecondsBudget: 100}}
	if err := os.MkdirAll(filepath.Join(l.dir, "s1", "1"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := l.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	records, _, err := readRecordFile(l.records)
	if err != nil || len(records) != 1 || records[0].RunID != "run-target-1" {
		t.Fatalf("records = %+v, err = %v", records, err)
	}
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(calls), "run --team") {
		t.Fatalf("the target was run again:\n%s", calls)
	}
}

func TestSettingsIDSeparatesVersionsButNotBudgets(t *testing.T) {
	base := Settings{HufuVersion: "hufu dev+0123456789ab", TeamRevision: "team1", RunTokens: 10, RunSeconds: 10, TokenBudget: 100, SecondsBudget: 100}
	cases := []struct {
		name string
		edit func(*Settings)
		same bool
	}{
		{"other hufu", func(s *Settings) { s.HufuVersion = "hufu dev+ba9876543210" }, false},
		{"other team definition", func(s *Settings) { s.TeamRevision = "team2" }, false},
		{"other run limit", func(s *Settings) { s.RunTokens = 20 }, false},
		{"raised budget", func(s *Settings) { s.TokenBudget = 200 }, true},
	}
	if err := base.assignID(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		changed := base
		tc.edit(&changed)
		if err := changed.assignID(); err != nil {
			t.Fatal(err)
		}
		if (changed.ID == base.ID) != tc.same {
			t.Errorf("%s: same ID = %v, want %v", tc.name, changed.ID == base.ID, tc.same)
		}
	}
}

func TestInterruptedLiveRunRecordsWhatTheRunSaved(t *testing.T) {
	fake, _ := fakeHufu(t)
	dir := t.TempDir()
	hufu, started, saved := filepath.Join(dir, "hufu"), filepath.Join(dir, "started"), filepath.Join(dir, "saved")
	script := `#!/bin/sh
case "$1" in
  run) trap 'touch "` + saved + `"; exit 130' INT; touch "` + started + `"; while :; do sleep 0.05; done ;;
  results) [ -e "` + saved + `" ] || exit 2 ;;
esac
exec "` + fake + `" "$@"
`
	if err := os.WriteFile(hufu, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	l := liveRun{hufu: hufu, dir: filepath.Join(dir, "ws"), records: filepath.Join(dir, "records.jsonl"), set: testSet(2), log: io.Discard, now: time.Now,
		settings: Settings{ID: "s1", TeamRevision: "team1", RunTokens: 10, RunSeconds: 60, TokenBudget: 1000, SecondsBudget: 6000}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(started); err == nil {
				cancel()
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	if err := l.run(ctx); err == nil {
		t.Fatal("an interrupted benchmark reported success")
	}
	records, _, err := readRecordFile(l.records)
	if err != nil || len(records) != 1 || records[0].RunID != "run-target-1" {
		t.Fatalf("records = %+v, err = %v", records, err)
	}
	// Continuing does not run the interrupted target again.
	if err := os.Remove(started); err != nil {
		t.Fatal(err)
	}
	l.set = testSet(1)
	if err := l.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(started); !os.IsNotExist(err) {
		t.Fatalf("the interrupted target was run again: %v", err)
	}
	if records, duplicates, err := readRecordFile(l.records); err != nil || len(records) != 1 || duplicates != 0 {
		t.Fatalf("records = %+v, duplicates = %d, err = %v", records, duplicates, err)
	}
}
