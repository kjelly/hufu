package main

import (
	"encoding/json"
	"sort"
	"strings"
)

type reviewLimitation struct {
	Kind   string `json:"kind"`
	Impact string `json:"impact"`
}

// Only group impacts under an existing, verified masking fact. The model
// cannot create or replace scope facts or supply their counts.
func (d *discoveryResults) addLimitations(scope prScope, notes []reviewLimitation) {
	for _, note := range notes {
		grouped := false
		if note.Kind == gapPatchRedaction || note.Kind == "evidence_redaction" {
			for _, fact := range scope.GapFacts {
				if fact.Kind != note.Kind {
					continue
				}
				if d.Impacts == nil {
					d.Impacts = make(map[string][]string)
				}
				d.Impacts[note.Kind] = append(d.Impacts[note.Kind], note.Impact)
				grouped = true
				break
			}
		}
		if !grouped {
			d.Limitations = append(d.Limitations, note.Impact)
		}
	}
}

type diffExcerpt struct {
	Path    string `json:"path"`
	Old     string `json:"previous_path,omitempty"`
	Patch   string `json:"patch"`
	Clipped bool   `json:"clipped,omitempty"`
}

// Budget the JSON wire representation, including escaping and UTF-8.
func boundedSummary(text string, limit int) (string, bool) {
	raw, _ := json.Marshal(text)
	if len(raw) <= limit {
		return text, false
	}
	runes := []rune(text)
	lo, hi := 0, len(runes)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		data, _ := json.Marshal(string(runes[:mid]))
		if len(data) <= limit {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return string(runes[:lo]), true
}

const maxIntegrationDiffBytes = 64 << 10

// Only use redacted, hash-checked patches. Distribute space across files,
// sampling the whole inventory when there is no room for every file.
func diffExcerpts(changes []changedFile) ([]diffExcerpt, int) {
	var available []changedFile
	for _, change := range changes {
		if change.Patch != "" {
			available = append(available, change)
		}
	}
	count := len(available)
	// Preserve the whole inventory when it fits. For larger inputs finish
	// small patches first, then share space among the remaining large ones.
	var whole []diffExcerpt
	for _, f := range available {
		whole = append(whole, diffExcerpt{Path: f.Path, Old: f.PreviousPath, Patch: f.Patch})
	}
	if encoded, _ := json.Marshal(whole); len(encoded) <= maxIntegrationDiffBytes {
		return whole, len(changes) - count
	}
	if count > 32 {
		count = 32
	}
	omitted := len(changes) - count
	var excerpts []diffExcerpt
	remaining := maxIntegrationDiffBytes - 2
	type sample struct{ index, size int }
	var samples []sample
	for i := 0; i < count; i++ {
		index := i
		if count > 1 {
			index = i * (len(available) - 1) / (count - 1)
		}
		encoded, _ := json.Marshal(available[index].Patch)
		samples = append(samples, sample{index, len(encoded)})
	}
	sort.SliceStable(samples, func(i, j int) bool { return samples[i].size < samples[j].size })
	// Restore source order after sizing so neighbouring hunks stay together.
	ordered := make([]diffExcerpt, len(available))
	for i, sample := range samples {
		change := available[sample.index]
		entry := diffExcerpt{Path: change.Path, Old: change.PreviousPath, Clipped: true}
		overhead, _ := json.Marshal(entry)
		budget := remaining/(count-i) - len(overhead) - 1
		if budget < 32 {
			omitted++
			continue
		}
		entry.Patch, entry.Clipped = boundedSummary(change.Patch, budget)
		if entry.Clipped {
			omitted++
			end := strings.LastIndex(entry.Patch, "\n")
			if end <= 0 || !strings.Contains(entry.Patch[:end], "\n") {
				continue
			}
			entry.Patch = entry.Patch[:end+1]
			if hunk := strings.LastIndex(entry.Patch, "\n@@ "); hunk >= 0 {
				entry.Patch = entry.Patch[:hunk+1]
			}
		}
		encoded, _ := json.Marshal(entry)
		remaining -= len(encoded) + 1
		ordered[sample.index] = entry
	}
	for _, entry := range ordered {
		if entry.Patch != "" {
			excerpts = append(excerpts, entry)
		}
	}
	return excerpts, omitted
}

// Give split reviews locators from redacted diff records without taking any
// space away from the original patches. These are hints, not proof that the
// declaration still exists. The source reader checks uniqueness at head.
func crossFileIndex(changes []changedFile) string {
	var rows strings.Builder
	seen := make(map[codeLocation]bool)
	for _, file := range changes {
		if !strings.HasSuffix(file.Path, ".go") || file.Status == "removed" || maskedLocatorValue(file.Path) {
			continue
		}
		for _, line := range strings.Split(file.Patch, "\n") {
			// A prefix can look intact even when masking changed the declaration.
			if maskedLocatorValue(line) {
				continue
			}
			switch {
			case strings.HasPrefix(line, "+"), strings.HasPrefix(line, " "):
				line = line[1:]
			case strings.HasPrefix(line, "@@ "):
				_, line, _ = strings.Cut(line, " @@ ")
			default:
				continue
			}
			match := symbolPrefix(line)
			if match == "" || strings.HasPrefix(match, "func Test") {
				continue
			}
			if len(match) > 160 {
				continue
			}
			loc := codeLocation{Path: file.Path, Side: "new", Match: match}
			if seen[loc] {
				continue
			}
			seen[loc] = true
			raw, err := json.Marshal(loc)
			if err != nil || rows.Len()+len(raw)+1 > 2048 {
				continue
			}
			rows.Write(raw)
			rows.WriteString("\n")
		}
	}
	if rows.Len() == 0 {
		return ""
	}
	return "Cross-file index (partial, untrusted request locators only)\n" + rows.String()
}
