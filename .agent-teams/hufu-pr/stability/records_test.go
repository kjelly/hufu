package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func mustAppend(t *testing.T, b *strings.Builder, r Record) {
	t.Helper()
	line, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	b.Write(line)
	b.WriteByte('\n')
}

func TestCommittedSampleSetMeetsTheBenchmarkDefinition(t *testing.T) {
	set, err := readSampleSet("samples.json")
	if err != nil {
		t.Fatal(err)
	}
	must := map[int]bool{}
	for _, s := range set.Targets {
		if s.MustReport {
			must[s.Number] = true
		}
	}
	if !must[255] || !must[263] || len(must) != 2 {
		t.Fatalf("individually reported targets = %v, want 255 and 263", must)
	}
}

func TestSampleSetValidation(t *testing.T) {
	valid := func() SampleSet {
		set := SampleSet{Repository: "o/r", SelectedOn: "2026-01-01", Selection: "by hand"}
		for i := 1; i <= minTargets; i++ {
			set.Targets = append(set.Targets, Sample{Number: i, Classes: []string{requiredClasses[i%len(requiredClasses)]},
				OriginalBaseSHA: strings.Repeat("a", 40), OriginalHeadSHA: strings.Repeat("b", 40)})
		}
		return set
	}
	cases := []struct {
		name string
		edit func(*SampleSet)
		ok   bool
	}{
		{"thirty targets covering every class", func(*SampleSet) {}, true},
		{"too few targets", func(s *SampleSet) { s.Targets = s.Targets[:minTargets-1] }, false},
		{"same pull request twice", func(s *SampleSet) { s.Targets[1].Number = s.Targets[0].Number }, false},
		{"class not covered", func(s *SampleSet) {
			for i := range s.Targets {
				s.Targets[i].Classes = []string{"small"}
			}
		}, false},
		{"abbreviated SHA", func(s *SampleSet) { s.Targets[0].OriginalHeadSHA = "abc1234" }, false},
		{"selection not described", func(s *SampleSet) { s.Selection = "" }, false},
	}
	for _, tc := range cases {
		set := valid()
		tc.edit(&set)
		if err := set.validate(); (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want ok %v", tc.name, err, tc.ok)
		}
	}
}

func TestReadRecordsKeepsEachRunOnceInStartOrder(t *testing.T) {
	var b strings.Builder
	later, first := rec(1, 5, "completed", intPtr(0), nil), rec(1, 0, "blocked", intPtr(0), nil)
	for _, r := range []Record{later, first, later, first} {
		mustAppend(t, &b, r)
	}
	b.WriteString("\n")
	records, duplicates, err := readRecords(strings.NewReader(b.String()))
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 2 || duplicates != 2 || records[0].RunID != first.RunID {
		t.Fatalf("records %d, duplicates %d, first %s", len(records), duplicates, records[0].RunID)
	}
}

func TestReadRecordsRejectsUnusableLines(t *testing.T) {
	cases := []struct{ name, line string }{
		{"not JSON", `{`},
		{"unknown field", `{"target":"o/r#1","run_id":"r","started_at":"2026-01-01T00:00:00Z","prompt":"x"}`},
		{"no run", `{"target":"o/r#1","started_at":"2026-01-01T00:00:00Z"}`},
		{"no start time", `{"target":"o/r#1","run_id":"r"}`},
		{"unknown intervention", `{"target":"o/r#1","run_id":"r","started_at":"2026-01-01T00:00:00Z","intervention":"retry"}`},
	}
	for _, tc := range cases {
		if _, _, err := readRecords(strings.NewReader(tc.line + "\n")); err == nil {
			t.Errorf("%s: accepted", tc.name)
		}
	}
}
