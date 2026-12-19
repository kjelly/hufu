package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path"
	"strings"
)

// Reassemble only fragments bound by the verified collector and its accepted
// integration workset. Historical evidence must never fall back to a new read.
func verifiedDiscoverySources(dir string, plan discoveryPlan, scope prScope, followup bool) ([]sourceExcerpt, error) {
	if plan.SourceCount == 0 {
		return nil, nil
	}
	if plan.SourceCount < 1 || plan.SourceCount > discoveryLookupLimit || len(plan.Continuations) > 3 {
		return nil, fmt.Errorf("invalid discovery inventory")
	}
	var raw []byte
	for i, id := range append([]string{plan.Evidence}, plan.Continuations...) {
		data, err := readEvidenceBlob(dir, id, maxReviewPartBytes)
		if err != nil {
			return nil, err
		}
		if len(plan.Continuations) > 0 {
			prefix := []byte(fmt.Sprintf("Discovery fragment %d\n", i+1))
			if !bytes.HasPrefix(data, prefix) {
				return nil, fmt.Errorf("discovery fragments out of order")
			}
			data = data[len(prefix):]
		}
		raw = append(raw, data...)
	}
	var input integrationEvidence
	if len(raw) > maxIntegrationBytes || json.Unmarshal(raw, &input) != nil || input.URL != scope.URL || input.Head != scope.HeadSHA || input.Base != scope.BaseSHA || input.Followup != followup || len(input.Excerpts) != plan.SourceCount {
		return nil, fmt.Errorf("discovery evidence does not match frozen review")
	}
	var sources []sourceExcerpt
	for _, e := range input.Excerpts {
		if e.Gap != "" {
			continue
		}
		sha := scope.HeadSHA
		if e.Location.Side == "old" {
			sha = plan.Budget.MergeBase
		} else if e.Location.Side != "new" {
			return nil, fmt.Errorf("invalid discovery side")
		}
		if sha == "" || e.SHA != sha || e.First < 1 || e.Last < e.First || len(e.Text) > maxExcerptBytes {
			return nil, fmt.Errorf("invalid discovery source identity or range")
		}
		if e.Text != "" && !strings.Contains(e.Text, "[REDACTED]") {
			sources = append(sources, e)
		}
	}
	return sources, nil
}

// Prioritize the anchor package. Never trade a requested excerpt for a hint.
func inheritSources(sources, requested []sourceExcerpt) []sourceExcerpt {
	seen := map[codeLocation]bool{}
	for _, e := range requested {
		seen[e.Location] = true
	}
	alreadyShown := func(e sourceExcerpt) bool {
		if seen[e.Location] {
			return true
		}
		if e.First <= 0 || e.Last < e.First {
			return false
		}
		for _, r := range requested {
			if r.Gap == "" && r.SHA == e.SHA && r.Location.Path == e.Location.Path && r.Location.Side == e.Location.Side &&
				r.First > 0 && r.First <= e.First && e.Last <= r.Last {
				return true
			}
		}
		return false
	}
	var out []sourceExcerpt
	remaining := 24 << 10
	for _, local := range []bool{true, false} {
		for _, e := range sources {
			if alreadyShown(e) || e.Gap != "" || (path.Dir(e.Location.Path) == path.Dir(requested[0].Location.Path)) != local {
				continue
			}
			raw, err := json.Marshal(e)
			if err != nil || len(raw)+1 > remaining {
				continue
			}
			remaining -= len(raw) + 1
			seen[e.Location] = true
			out = append(out, e)
		}
	}
	return out
}
