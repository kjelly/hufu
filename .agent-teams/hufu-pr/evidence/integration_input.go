package main

import (
	"encoding/json"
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
	if count > 16 {
		count = 16
	}
	omitted := len(changes) - count
	var excerpts []diffExcerpt
	remaining := 10 << 10
	for i := 0; i < count; i++ {
		index := i
		if count > 1 {
			index = i * (len(available) - 1) / (count - 1)
		}
		change := available[index]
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
		}
		encoded, _ := json.Marshal(entry)
		remaining -= len(encoded) + 1
		excerpts = append(excerpts, entry)
	}
	return excerpts, omitted
}
