package main

import (
	"encoding/json"
	"fmt"
)

// Semantic equivalence comes only from the integrator's typed decision.
// These checks constrain what that decision can combine.
type candidateLink struct {
	Candidate string `json:"candidate"`
	SameAs    string `json:"same_as"`
}

type candidateOrigin struct {
	ID    string  `json:"id"`
	Model string  `json:"model,omitempty"`
	Item  finding `json:"finding"`
}

type candidateAnchor struct {
	Path, Side string
	Line       int
}

func anchorOf(item finding) candidateAnchor {
	line, _ := sourceLine(item.Line)
	if item.Side == "" {
		item.Side = "new"
	}
	return candidateAnchor{item.Path, item.Side, line}
}

func overlappingCandidates(items []reviewCandidate) bool {
	seen := map[candidateAnchor]bool{}
	for _, c := range items {
		key := anchorOf(c.Item)
		if key.Line > 0 && seen[key] {
			return true
		}
		seen[key] = true
	}
	return false
}

// Never allow merging based on a clipped brief. Keep the full trigger and
// impact available for every candidate eligible for a semantic link.
func visibleClaims(items []reviewCandidate) []candidateOrigin {
	var claims []candidateOrigin
	remaining := 8 << 10
	for _, c := range items {
		if c.Item.Line == "" || len(c.Aliases) > 0 {
			continue
		}
		item := c.Item
		item.Context = nil
		claim := candidateOrigin{ID: c.ID, Item: item}
		raw, err := json.Marshal(claim)
		if err != nil || len(raw)+1 > remaining {
			continue
		}
		remaining -= len(raw) + 1
		claims = append(claims, claim)
	}
	return claims
}

func mergeCandidateLinks(items []reviewCandidate, prior int, links []candidateLink) []reviewCandidate {
	if len(links) == 0 {
		return items
	}
	visible := map[string]bool{}
	for _, claim := range visibleClaims(items[:prior]) {
		visible[claim.ID] = true
	}
	index := map[string]int{}
	for i, c := range items {
		if i < prior {
			if visible[c.ID] {
				index[c.ID] = i
			}
		} else {
			index[fmt.Sprintf("new/%d", i-prior)] = i
		}
	}
	targets := map[int]int{}
	disputed := map[int]bool{}
	for _, link := range links {
		i, ok := index[link.Candidate]
		j, known := index[link.SameAs]
		if !ok {
			continue
		}
		if _, exists := targets[i]; exists || !known || j >= i || anchorOf(items[i].Item) != anchorOf(items[j].Item) || anchorOf(items[i].Item).Line == 0 {
			disputed[i] = true
			continue
		}
		targets[i] = j
	}
	for _, j := range targets {
		if _, chain := targets[j]; chain {
			disputed[j] = true
		}
	}
	items = append([]reviewCandidate(nil), items...)
	var kept []reviewCandidate
	for i, c := range items {
		j, linked := targets[i]
		if !linked || disputed[i] || disputed[j] || len(items[j].Aliases) >= 3 {
			continue
		}
		items[j].Aliases = append(items[j].Aliases, candidateOrigin{ID: c.ID, Model: c.Model, Item: c.Item})
		if room := 4 - len(items[j].CounterEvidence); room > 0 && len(c.CounterEvidence) > 0 {
			add := c.CounterEvidence
			if len(add) > room {
				add = add[:room]
			}
			items[j].CounterEvidence = append(items[j].CounterEvidence, add...)
		}
		items[i].ID = ""
	}
	for _, c := range items {
		if c.ID != "" {
			kept = append(kept, c)
		}
	}
	return kept
}

func strongestSeverity(c reviewCandidate) string {
	severity := c.Item.Severity
	for _, alias := range c.Aliases {
		if candidateSeverityRank(alias.Item.Severity) < candidateSeverityRank(severity) {
			severity = alias.Item.Severity
		}
	}
	return severity
}
