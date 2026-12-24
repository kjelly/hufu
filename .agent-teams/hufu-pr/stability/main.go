package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"time"
)

const usage = `usage: stability <report|import|run> [flags]

report  compute statistics from recorded runs (offline, starts no model)
import  turn one saved run report into a record (offline)
run     execute the first review of each sample target; requires -live
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	err := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "stability:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("missing subcommand\n%s", usage)
	}
	switch args[0] {
	case "report":
		return runReport(args[1:], stdout, stderr)
	case "import":
		return runImport(args[1:], stderr)
	case "run":
		return runLive(ctx, args[1:], stderr)
	}
	return fmt.Errorf("unknown subcommand %q\n%s", args[0], usage)
}

func runReport(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("report", flag.ContinueOnError)
	fs.SetOutput(stderr)
	samples := fs.String("samples", "samples.json", "sample set")
	records := fs.String("records", "", "recorded runs (JSON Lines)")
	annotations := fs.String("annotations", "", "independent annotations (optional)")
	settings := fs.String("settings", "", "benchmark settings written by run (optional)")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("parsing report flags: %w", err)
	}
	set, err := readSampleSet(*samples)
	if err != nil {
		return err
	}
	var recs []Record
	duplicates := 0
	if *records != "" {
		if recs, duplicates, err = readRecordFile(*records); err != nil {
			return err
		}
	}
	var quality *Quality
	if *annotations != "" {
		ann, err := readAnnotations(*annotations)
		if err != nil {
			return err
		}
		q := assess(ann, recs)
		quality = &q
	}
	var used *Settings
	if *settings != "" {
		if used, err = readSettings(*settings); err != nil {
			return err
		}
	}
	return writeReport(stdout, summarize(set, recs, duplicates), used, quality)
}

func runImport(args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("import", flag.ContinueOnError)
	fs.SetOutput(stderr)
	report := fs.String("report", "", "output of hufu results report --output json for one run")
	trace := fs.String("trace", "", "output of hufu inspect trace --output json (optional)")
	routes := fs.String("routes", "", "output of hufu inspect routes --output json (optional)")
	records := fs.String("records", "", "records file to append to")
	source := fs.String("source", "imported", "record source label")
	intervention := fs.String("intervention", "", "manual or new_session for a follow-up run")
	team := fs.String("team-revision", "", "revision of the team definition the run used")
	settings := fs.String("settings-id", "", "settings identifier of the run")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("parsing import flags: %w", err)
	}
	if *report == "" || *records == "" {
		return fmt.Errorf("import needs -report and -records")
	}
	data, err := os.ReadFile(*report)
	if err != nil {
		return fmt.Errorf("reading saved report: %w", err)
	}
	optional := func(path string) ([]byte, error) {
		if path == "" {
			return nil, nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", filepath.Base(path), err)
		}
		return b, nil
	}
	traceData, err := optional(*trace)
	if err != nil {
		return err
	}
	routeData, err := optional(*routes)
	if err != nil {
		return err
	}
	rec, err := recordFromReport(data, traceData, routeData)
	if err != nil {
		return err
	}
	rec.Source, rec.Intervention = *source, *intervention
	rec.Version.TeamRevision, rec.Version.SettingsID = *team, *settings
	if err := rec.validate(); err != nil {
		return fmt.Errorf("checking imported record: %w", err)
	}
	return appendRecord(*records, rec)
}

func runLive(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	live := fs.Bool("live", false, "start real reviews; consumes model quota")
	samples := fs.String("samples", "samples.json", "sample set")
	dir := fs.String("dir", "", "directory for the records, settings and per-target workspaces")
	hufu := fs.String("hufu", "hufu", "hufu executable")
	models := fs.String("review-models", "", "two comma-separated models for dual-model targets")
	runTokens := fs.Int64("max-total-tokens", 0, "token limit for one review")
	runSeconds := fs.Int("max-duration", 0, "time limit in seconds for one review")
	tokenBudget := fs.Int64("token-budget", 0, "token budget for the whole benchmark")
	secondsBudget := fs.Int("time-budget", 0, "time budget in seconds for the whole benchmark")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("parsing run flags: %w", err)
	}
	if !*live {
		return fmt.Errorf("run starts real reviews and consumes model quota; pass -live with -max-total-tokens, -max-duration, -token-budget and -time-budget to proceed")
	}
	if *dir == "" {
		return fmt.Errorf("run needs -dir")
	}
	set, err := readSampleSet(*samples)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(*samples)
	if err != nil {
		return fmt.Errorf("hashing sample set: %w", err)
	}
	digest := sha256.Sum256(raw)
	settings := Settings{
		StartedOn: time.Now().UTC().Format(time.DateOnly), SamplesSHA256: hex.EncodeToString(digest[:]),
		RunTokens: *runTokens, RunSeconds: *runSeconds, TokenBudget: *tokenBudget, SecondsBudget: *secondsBudget,
	}
	for _, m := range strings.Split(*models, ",") {
		if m = strings.TrimSpace(m); m != "" {
			settings.ReviewModels = append(settings.ReviewModels, m)
		}
	}
	if err := settings.validate(); err != nil {
		return err
	}
	if settings.TeamRevision, err = teamRevision(ctx); err != nil {
		return err
	}
	version, err := exec.CommandContext(ctx, *hufu, "version").Output()
	if err != nil {
		return fmt.Errorf("reading the hufu version: %w", err)
	}
	settings.HufuVersion, _, _ = strings.Cut(strings.TrimSpace(string(version)), "\n")
	if err := settings.assignID(); err != nil {
		return err
	}
	if err := os.MkdirAll(*dir, 0o700); err != nil {
		return fmt.Errorf("creating the benchmark directory: %w", err)
	}
	// One settings file per settings ID keeps earlier benchmarks readable.
	// A resumed benchmark keeps the date of its first start; its budgets may
	// have been raised, so the file is rewritten.
	path := filepath.Join(*dir, "settings-"+settings.ID+".json")
	if earlier, err := readSettings(path); err == nil {
		settings.StartedOn = earlier.StartedOn
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	encoded, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding settings: %w", err)
	}
	if err := os.WriteFile(path, append(encoded, '\n'), 0o600); err != nil {
		return fmt.Errorf("writing settings: %w", err)
	}
	l := liveRun{hufu: *hufu, dir: filepath.Join(*dir, "workspaces"), records: filepath.Join(*dir, "records.jsonl"),
		set: set, settings: settings, log: stderr, now: time.Now}
	return l.run(ctx)
}
