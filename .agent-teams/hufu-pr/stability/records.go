// Command stability measures how often a read-only hufu-pr review of a real
// pull request reaches a valid report. It never starts a model on its own:
// the report subcommand only reads recorded runs, and the run subcommand
// requires -live with explicit token and time budgets.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"
)

// Sample classes every sample set must cover.
var requiredClasses = []string{"small", "large_multi_part", "cross_file", "sensitive", "dual_model"}

const minTargets = 30

// Sample is one pull request chosen before any benchmark run.
type Sample struct {
	Number          int      `json:"number"`
	Classes         []string `json:"classes"`
	OriginalBaseSHA string   `json:"original_base_sha"`
	OriginalHeadSHA string   `json:"original_head_sha"`
	ChangedFiles    int      `json:"changed_files"`
	ChangedLines    int      `json:"changed_lines"`
	MustReport      bool     `json:"must_report,omitempty"`
}

func (s Sample) has(class string) bool {
	for _, c := range s.Classes {
		if c == class {
			return true
		}
	}
	return false
}

// SampleSet is the fixed target list and how it was selected.
type SampleSet struct {
	SchemaVersion int      `json:"schema_version"`
	Repository    string   `json:"repository"`
	SelectedOn    string   `json:"selected_on"`
	Selection     string   `json:"selection"`
	Targets       []Sample `json:"targets"`
}

func (s SampleSet) target(number int) string {
	return fmt.Sprintf("%s#%d", s.Repository, number)
}

func (s SampleSet) validate() error {
	if s.Repository == "" || s.SelectedOn == "" || s.Selection == "" {
		return fmt.Errorf("sample set needs repository, selected_on and selection")
	}
	seen := map[int]bool{}
	classes := map[string]int{}
	for _, t := range s.Targets {
		if t.Number < 1 || seen[t.Number] {
			return fmt.Errorf("sample %d is invalid or listed twice", t.Number)
		}
		seen[t.Number] = true
		if len(t.OriginalBaseSHA) != 40 || len(t.OriginalHeadSHA) != 40 {
			return fmt.Errorf("sample %d needs full original base and head SHAs", t.Number)
		}
		if len(t.Classes) == 0 {
			return fmt.Errorf("sample %d has no class", t.Number)
		}
		for _, c := range t.Classes {
			classes[c]++
		}
	}
	if len(s.Targets) < minTargets {
		return fmt.Errorf("sample set has %d distinct pull requests, need at least %d", len(s.Targets), minTargets)
	}
	for _, c := range requiredClasses {
		if classes[c] == 0 {
			return fmt.Errorf("sample set has no %s pull request", c)
		}
	}
	return nil
}

// Version identifies the software and settings a run used. Runs with
// different versions are never pooled.
type Version struct {
	// HufuRevision is the 12-character form `hufu version` prints, so that
	// a run without a saved report still names the version it used.
	HufuRevision string `json:"hufu_revision"`
	HufuModified bool   `json:"hufu_modified,omitempty"`
	TeamRevision string `json:"team_revision"`
	SettingsID   string `json:"settings_id"`
}

func (v Version) String() string {
	hufu := v.HufuRevision
	if v.HufuModified {
		hufu += "+modified"
	}
	return fmt.Sprintf("hufu %s, team %s, settings %s", orUnknown(hufu), orUnknown(v.TeamRevision), orUnknown(v.SettingsID))
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}

// Intervention values. A first execution has none.
const (
	interventionNone       = ""
	interventionManual     = "manual"
	interventionNewSession = "new_session"
)

// TaskState is one workflow task as a run left it.
type TaskState struct {
	Key string `json:"key"`
	// Status is the task status in the saved report.
	Status string `json:"status"`
	// Changed reports whether this run executed the task. Nil means the
	// route projection was not recorded.
	Changed *bool `json:"changed,omitempty"`
}

// Record is one execution of one target. Optional measurements are pointers
// so that a missing value is never read as zero.
type Record struct {
	Target  string  `json:"target"`
	Version Version `json:"version"`
	RunID   string  `json:"run_id"`
	// Source is "live" for a benchmark run and anything else for imported
	// or synthetic records.
	Source       string    `json:"source"`
	Intervention string    `json:"intervention,omitempty"`
	StartedAt    time.Time `json:"started_at"`
	Models       []string  `json:"models,omitempty"`
	ReviewModels []string  `json:"review_models,omitempty"`

	Outcome    string `json:"outcome,omitempty"`
	StopReason string `json:"stop_reason,omitempty"`
	Acceptance string `json:"acceptance,omitempty"`
	// ReportReadable says whether the saved report could be read back with
	// a final response.
	ReportReadable *bool  `json:"report_readable,omitempty"`
	Published      *bool  `json:"published,omitempty"`
	BaseSHA        string `json:"base_sha,omitempty"`
	HeadSHA        string `json:"head_sha,omitempty"`

	RepairsAttempted *int   `json:"repairs_attempted,omitempty"`
	RepairsSucceeded *int   `json:"repairs_succeeded,omitempty"`
	BlockedStage     string `json:"blocked_stage,omitempty"`
	BlockedReason    string `json:"blocked_reason,omitempty"`

	DurationMS  *int64      `json:"duration_ms,omitempty"`
	TotalTokens *int64      `json:"total_tokens,omitempty"`
	Retries     *int        `json:"retries,omitempty"`
	Tasks       []TaskState `json:"tasks,omitempty"`
}

// complete applies the completion rule: the canonical run outcome, the
// required acceptance and a report that can be read back must all hold.
func (r Record) complete() bool {
	return r.Outcome == "completed" && r.Acceptance == "passed" && r.ReportReadable != nil && *r.ReportReadable
}

// undetermined reports that a completion input is missing, so the run can
// be counted neither as completed nor as a measured failure cause.
func (r Record) undetermined() bool {
	return r.Outcome == "" || (r.Outcome == "completed" && (r.Acceptance == "" || r.ReportReadable == nil))
}

func (r Record) validate() error {
	if r.Target == "" || r.RunID == "" || r.StartedAt.IsZero() {
		return fmt.Errorf("record needs target, run_id and started_at")
	}
	switch r.Intervention {
	case interventionNone, interventionManual, interventionNewSession:
	default:
		return fmt.Errorf("record %s has unknown intervention %q", r.RunID, r.Intervention)
	}
	return nil
}

// readRecords reads JSON Lines. A run that appears more than once is kept
// once, so appending the same run again cannot change any count.
func readRecords(r io.Reader) (records []Record, duplicates int, err error) {
	seen := map[string]bool{}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(nil, 8<<20)
	for line := 1; scanner.Scan(); line++ {
		text := bytes.TrimSpace(scanner.Bytes())
		if len(text) == 0 {
			continue
		}
		var rec Record
		dec := json.NewDecoder(bytes.NewReader(text))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&rec); err != nil {
			return nil, 0, fmt.Errorf("decoding record on line %d: %w", line, err)
		}
		if err := rec.validate(); err != nil {
			return nil, 0, fmt.Errorf("checking record on line %d: %w", line, err)
		}
		if seen[rec.RunID] {
			duplicates++
			continue
		}
		seen[rec.RunID] = true
		records = append(records, rec)
	}
	if err := scanner.Err(); err != nil {
		return nil, 0, fmt.Errorf("reading records: %w", err)
	}
	sort.SliceStable(records, func(i, j int) bool { return records[i].StartedAt.Before(records[j].StartedAt) })
	return records, duplicates, nil
}

func readRecordFile(path string) ([]Record, int, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, fmt.Errorf("opening records: %w", err)
	}
	defer func() { _ = f.Close() }()
	return readRecords(f)
}

func readSampleSet(path string) (SampleSet, error) {
	var set SampleSet
	data, err := os.ReadFile(path)
	if err != nil {
		return set, fmt.Errorf("reading sample set: %w", err)
	}
	if err := json.Unmarshal(data, &set); err != nil {
		return set, fmt.Errorf("decoding sample set: %w", err)
	}
	if err := set.validate(); err != nil {
		return set, fmt.Errorf("checking sample set: %w", err)
	}
	return set, nil
}

func appendRecord(path string, rec Record) error {
	line, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("encoding record: %w", err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("opening records for append: %w", err)
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		_ = f.Close()
		return fmt.Errorf("appending record: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("closing records: %w", err)
	}
	return nil
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return strings.TrimSpace(sha)
}
