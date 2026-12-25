package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Settings fixes what a live benchmark runs with. Its ID covers everything
// fixed for a run except the whole-benchmark budgets, so a different Hufu, team
// definition or limit starts a separate version and a budget can be raised.
type Settings struct {
	ID            string   `json:"id"`
	StartedOn     string   `json:"started_on"`
	HufuVersion   string   `json:"hufu_version"`
	TeamRevision  string   `json:"team_revision"`
	SamplesSHA256 string   `json:"samples_sha256"`
	ReviewModels  []string `json:"review_models"`
	RunTokens     int64    `json:"max_total_tokens_per_run"`
	RunSeconds    int      `json:"max_seconds_per_run"`
	TokenBudget   int64    `json:"token_budget"`
	SecondsBudget int      `json:"seconds_budget"`
}

func (s *Settings) assignID() error {
	key, err := json.Marshal([]any{s.HufuVersion, s.TeamRevision, s.SamplesSHA256, s.ReviewModels, s.RunTokens, s.RunSeconds})
	if err != nil {
		return fmt.Errorf("encoding settings: %w", err)
	}
	sum := sha256.Sum256(key)
	s.ID = hex.EncodeToString(sum[:6])
	return nil
}

var hufuRevision = regexp.MustCompile(`\+([0-9a-f]{12})(\.dirty)?$`)

// version names the runs of this benchmark. A release build prints no
// revision and its reports carry none either.
func (s Settings) version() Version {
	v := Version{TeamRevision: s.TeamRevision, SettingsID: s.ID}
	if m := hufuRevision.FindStringSubmatch(s.HufuVersion); m != nil {
		v.HufuRevision, v.HufuModified = m[1], m[2] != ""
	}
	return v
}

func (s Settings) validate() error {
	if s.RunTokens < 1 || s.RunSeconds < 1 || s.TokenBudget < s.RunTokens || s.SecondsBudget < s.RunSeconds {
		return fmt.Errorf("a live benchmark needs per-run token and time limits and whole-benchmark budgets that allow at least one run")
	}
	if len(s.ReviewModels) != 2 || s.ReviewModels[0] == s.ReviewModels[1] {
		return fmt.Errorf("a live benchmark needs two distinct review models for the dual-model targets")
	}
	return nil
}

func readSettings(path string) (*Settings, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading settings: %w", err)
	}
	var s Settings
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("decoding settings: %w", err)
	}
	return &s, nil
}

// liveRun drives the first execution of each sample target.
type liveRun struct {
	hufu     string
	dir      string
	records  string
	set      SampleSet
	settings Settings
	log      io.Writer
	now      func() time.Time
}

// run executes every target that has no record for these settings yet. It
// never repeats a target, so a failed first execution stays on record, and
// it stops starting runs once either budget cannot cover another one.
func (l liveRun) run(ctx context.Context) error {
	existing, _, err := readRecordFile(l.records)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	done := map[string]bool{}
	start := l.now()
	var spent int64
	priorSeconds := 0
	// Earlier invocations count against the same whole-benchmark budgets.
	for _, r := range existing {
		if r.Source == "live" && r.Version.SettingsID == l.settings.ID {
			done[r.Target] = true
			spent += l.tokensCharged(r)
			priorSeconds += l.secondsCharged(r)
		}
	}
	for _, s := range l.set.Targets {
		target := l.set.target(s.Number)
		if done[target] {
			l.note("%s: already recorded, not run again\n", target)
			continue
		}
		elapsed := priorSeconds + int(l.now().Sub(start).Seconds())
		if spent+l.settings.RunTokens > l.settings.TokenBudget || elapsed+l.settings.RunSeconds > l.settings.SecondsBudget {
			l.note("%s: not started, the remaining budget cannot cover one run (tokens %d, seconds %d used)\n", target, spent, elapsed)
			continue
		}
		// A target is started only while the benchmark may still run. One
		// that was not started leaves no record and no charge.
		if ctx.Err() != nil {
			return fmt.Errorf("stopping the benchmark before %s: %w", target, ctx.Err())
		}
		rec, started := l.review(ctx, s)
		if !started {
			return fmt.Errorf("stopping the benchmark before %s: %w", target, ctx.Err())
		}
		if err := appendRecord(l.records, rec); err != nil {
			return err
		}
		spent += l.tokensCharged(rec)
		l.note("%s: run %s, outcome %s\n", target, rec.RunID, orUnknown(rec.Outcome))
		if ctx.Err() != nil {
			return fmt.Errorf("stopping the benchmark: %w", ctx.Err())
		}
	}
	return nil
}

// tokensCharged and secondsCharged charge an unmeasured run its full limit.
func (l liveRun) tokensCharged(r Record) int64 {
	if r.TotalTokens == nil {
		return l.settings.RunTokens
	}
	return *r.TotalTokens
}

func (l liveRun) secondsCharged(r Record) int {
	if r.DurationMS == nil {
		return l.settings.RunSeconds
	}
	return int((*r.DurationMS + 999) / 1000)
}

// note reports progress; a failed progress line must not stop a benchmark.
func (l liveRun) note(format string, args ...any) {
	_, _ = fmt.Fprintf(l.log, format, args...)
}

// review returns the record of one target. It reports false, and no record,
// when the benchmark was stopped before the review process started.
func (l liveRun) review(ctx context.Context, s Sample) (Record, bool) {
	target := l.set.target(s.Number)
	workspace := filepath.Join(l.dir, l.settings.ID, strconv.Itoa(s.Number))
	started := l.now()
	fallback := Record{
		Target: target, Source: "live", StartedAt: started,
		RunID:   fmt.Sprintf("unrecorded-%d-%d", s.Number, started.Unix()),
		Version: l.settings.version(),
	}
	pr, err := json.Marshal(map[string]any{"action": "review", "repository": l.set.Repository, "number": s.Number})
	if err != nil {
		return fallback, true
	}
	args := []string{"run", "--team", "hufu-pr", "--new", "--workspace", workspace,
		"--max-duration", strconv.Itoa(l.settings.RunSeconds), "--max-total-tokens", strconv.FormatInt(l.settings.RunTokens, 10),
		"--input", "pr.publish-review=false", "--input", "pr.target=" + string(pr)}
	if s.has("dual_model") {
		models, err := json.Marshal(l.settings.ReviewModels)
		if err != nil {
			return fallback, true
		}
		args = append(args, "--input", "pr.review-models="+string(models))
	}
	args = append(args, "Review "+target)
	// A workspace without a record is a first execution whose record was lost
	// when an earlier benchmark stopped. Read it back; running the target
	// again would replace that execution.
	if _, err := os.Stat(workspace); errors.Is(err, os.ErrNotExist) {
		runCtx, cancel := context.WithTimeout(ctx, time.Duration(l.settings.RunSeconds+120)*time.Second)
		ran := l.startReview(runCtx, args...)
		cancel()
		if !ran && ctx.Err() != nil {
			return Record{}, false
		}
	}
	// An interrupted run is still the first execution, so read what it saved.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
	defer cancel()

	report, err := l.hufuOutput(ctx, "results", "report", "--team", "hufu-pr", "--all-branches", "--workspace", workspace, "--output", "json")
	if err != nil {
		return fallback, true
	}
	var id struct {
		Report struct {
			RunID string `json:"run_id"`
		} `json:"report"`
	}
	if json.Unmarshal(report, &id) != nil || id.Report.RunID == "" {
		return fallback, true
	}
	trace, err := l.hufuOutput(ctx, "inspect", "trace", id.Report.RunID, "--workspace", workspace, "--output", "json")
	if err != nil {
		trace = nil
	}
	routes, err := l.hufuOutput(ctx, "inspect", "routes", id.Report.RunID, "--workspace", workspace, "--output", "json")
	if err != nil {
		routes = nil
	}
	// A trace of another run measures nothing about this one.
	if trace != nil {
		if _, err := traceTokens(trace, id.Report.RunID); err != nil {
			trace = nil
		}
	}
	rec, err := recordFromReport(report, trace, routes)
	if err != nil {
		return fallback, true
	}
	rec.Target, rec.Source = target, "live"
	rec.Version = l.settings.version()
	if rec.StartedAt.IsZero() {
		rec.StartedAt = started
	}
	return rec, true
}

// startReview runs one review and reports whether its process started. The
// exit code is not a result: the saved outcome is.
func (l liveRun) startReview(ctx context.Context, args ...string) bool {
	cmd := l.command(ctx, args...)
	if err := cmd.Start(); err != nil {
		return false
	}
	_ = cmd.Wait()
	return true
}

func (l liveRun) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, l.hufu, args...)
	// Let hufu save its outcome when a run is stopped, then force it.
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = time.Minute
	return cmd
}

func (l liveRun) hufuOutput(ctx context.Context, args ...string) ([]byte, error) {
	out, err := l.command(ctx, args...).Output()
	if err != nil {
		return nil, fmt.Errorf("running hufu %s: %w", args[0], err)
	}
	return out, nil
}

// teamRevision names the checkout that supplies the team definition.
func teamRevision(ctx context.Context) (string, error) {
	head, err := exec.CommandContext(ctx, "git", "rev-parse", "HEAD").Output()
	if err != nil {
		return "", fmt.Errorf("reading the team revision: %w", err)
	}
	dirty, err := exec.CommandContext(ctx, "git", "status", "--porcelain", "--", ".agent-teams/hufu-pr").Output()
	if err != nil {
		return "", fmt.Errorf("checking the team definition for local changes: %w", err)
	}
	rev := strings.TrimSpace(string(head))
	if len(strings.TrimSpace(string(dirty))) > 0 {
		rev += "+modified"
	}
	return rev, nil
}
