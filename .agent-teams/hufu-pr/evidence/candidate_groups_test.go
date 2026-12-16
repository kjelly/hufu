package main

import (
	"strings"
	"testing"
)

func TestSemanticCandidateLinks(t *testing.T) {
	a := reviewCandidate{ID: "review/0", Model: "one", Item: finding{Path: "usage.go", Line: "55", Side: "new", Severity: "warning", Summary: "Finish reason lost"}}
	b := a
	b.ID, b.Model, b.Item.Summary, b.Item.Severity = "integration/0", "two", "Terminal metadata disappears", "error"
	link := candidateLink{"new/0", a.ID}
	group := mergeCandidateLinks([]reviewCandidate{a, b}, 1, []candidateLink{link})
	if len(group) != 1 || len(group[0].Aliases) != 1 || group[0].Aliases[0].ID != b.ID || group[0].Aliases[0].Model != "two" || strongestSeverity(group[0]) != "error" {
		t.Fatalf("%+v", group)
	}
	for _, tc := range []struct {
		name  string
		edit  func(*reviewCandidate)
		links []candidateLink
	}{
		{"same line alone", nil, nil},
		{"other side", func(c *reviewCandidate) { c.Item.Side = "old" }, []candidateLink{link}},
		{"other file", func(c *reviewCandidate) { c.Item.Path = "other.go" }, []candidateLink{link}},
		{"other line", func(c *reviewCandidate) { c.Item.Line = "56" }, []candidateLink{link}},
		{"repeated link", nil, []candidateLink{link, link}},
		{"unknown", nil, []candidateLink{{"new/0", "missing"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := b
			if tc.edit != nil {
				tc.edit(&c)
			}
			if kept := mergeCandidateLinks([]reviewCandidate{a, c}, 1, tc.links); len(kept) != 2 {
				t.Fatal(kept)
			}
		})
	}
	third := b
	third.ID = "integration/1"
	if kept := mergeCandidateLinks([]reviewCandidate{a, b, third}, 1, []candidateLink{link, {"new/1", "new/0"}}); len(kept) != 3 {
		t.Fatal("accepted a chain")
	}
	a.Item.Detail = strings.Repeat("x", 8192)
	if kept := mergeCandidateLinks([]reviewCandidate{a, b}, 1, []candidateLink{link}); len(kept) != 2 {
		t.Fatal("merged invisible claim")
	}
}
