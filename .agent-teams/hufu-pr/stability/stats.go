package main

import (
	"fmt"
	"sort"
)

// Categories of one target within one version. Only the first execution
// decides whether a target completed directly or through automatic repair;
// a later run can move a target to completedLater and nowhere else.
const (
	catDirect         = "direct"
	catAutoRepaired   = "auto_repaired"
	catRepairUnknown  = "completed_repair_unknown"
	catCompletedLater = "completed_after_intervention"
	catIncomplete     = "incomplete"
	catUndetermined   = "undetermined"
	catFirstMissing   = "first_run_missing"
	catNotReadOnly    = "not_read_only"
	catNotRun         = "not_run"
)

// Suggested thresholds, in percent.
const (
	directThreshold     = 95
	cumulativeThreshold = 98
)

// Rate keeps the numerator and denominator so a report never shows a
// percentage without its counts.
type Rate struct{ Num, Den int }

func (r Rate) String() string {
	if r.Den == 0 {
		return "no samples (0/0)"
	}
	return fmt.Sprintf("%d/%d (%.1f%%)", r.Num, r.Den, 100*float64(r.Num)/float64(r.Den))
}

func (r Rate) meets(percent int) bool { return r.Den > 0 && r.Num*100 >= percent*r.Den }

// Dist summarizes one measurement over first executions.
type Dist struct {
	N, Missing       int
	Sum, Median, Max int64
}

func newDist(values []int64, missing int) Dist {
	d := Dist{N: len(values), Missing: missing}
	if len(values) == 0 {
		return d
	}
	sort.Slice(values, func(i, j int) bool { return values[i] < values[j] })
	for _, v := range values {
		d.Sum += v
	}
	d.Median, d.Max = values[len(values)/2], values[len(values)-1]
	if len(values)%2 == 0 {
		d.Median = (values[len(values)/2-1] + values[len(values)/2]) / 2
	}
	return d
}

func (d Dist) String() string {
	if d.N == 0 {
		return fmt.Sprintf("no samples (missing %d)", d.Missing)
	}
	return fmt.Sprintf("n=%d, missing %d, median %d, max %d, total %d", d.N, d.Missing, d.Median, d.Max, d.Sum)
}

// TargetResult is the verdict for one sample target in one version.
type TargetResult struct {
	Sample   Sample
	Target   string
	Category string
	// First is the earliest recorded execution; nil when never run.
	First *Record
	// Later is the follow-up run that completed the target, if any.
	Later *Record
	Runs  int
}

// Block counts first executions that stopped at one stage for one reason.
type Block struct {
	Stage, Reason string
	Count         int
}

// Group holds every statistic for one version.
type Group struct {
	Version Version
	Targets []TargetResult
	Counts  map[string]int

	Direct, Cumulative, RepairSuccess Rate
	Blocks                            []Block
	Duration, Tokens, Retries         Dist
	Redo                              Rate
	RedoMissing                       int
	Live                              int
	Missing                           []string
}

// Summary is the complete result of one statistics pass.
type Summary struct {
	Samples    SampleSet
	Groups     []Group
	Duplicates int
	Outside    int
}

// summarize groups records by version and judges each sample target from
// its first execution in that version.
func summarize(set SampleSet, records []Record, duplicates int) Summary {
	sum := Summary{Samples: set, Duplicates: duplicates}
	inSet := map[string]bool{}
	for _, s := range set.Targets {
		inSet[set.target(s.Number)] = true
	}
	byVersion := map[Version]map[string][]*Record{}
	var versions []Version
	for i := range records {
		rec := &records[i]
		if !inSet[rec.Target] {
			sum.Outside++
			continue
		}
		if byVersion[rec.Version] == nil {
			byVersion[rec.Version] = map[string][]*Record{}
			versions = append(versions, rec.Version)
		}
		byVersion[rec.Version][rec.Target] = append(byVersion[rec.Version][rec.Target], rec)
	}
	sort.Slice(versions, func(i, j int) bool { return versions[i].String() < versions[j].String() })
	if len(versions) == 0 {
		versions = []Version{{}}
	}
	for _, v := range versions {
		sum.Groups = append(sum.Groups, summarizeGroup(set, v, byVersion[v]))
	}
	return sum
}

func summarizeGroup(set SampleSet, v Version, runs map[string][]*Record) Group {
	g := Group{Version: v, Counts: map[string]int{}}
	blocks := map[Block]int{}
	var durations, tokens, retries []int64
	var noDuration, noTokens, noRetries int
	repairEntered, repairCompleted := 0, 0
	for _, s := range set.Targets {
		target := set.target(s.Number)
		// Records arrive sorted by start time, so index 0 is the first run.
		res := judge(s, target, runs[target])
		g.Targets = append(g.Targets, res)
		g.Counts[res.Category]++
		if note := missingNote(res); note != "" {
			g.Missing = append(g.Missing, note)
		}
		if !inDenominator(res.Category) {
			continue
		}
		first := res.First
		if first.Source == "live" {
			g.Live++
		}
		if first.RepairsAttempted != nil && *first.RepairsAttempted > 0 && !first.undetermined() {
			repairEntered++
			if first.complete() {
				repairCompleted++
			}
		}
		if res.Category == catIncomplete || res.Category == catCompletedLater {
			blocks[Block{Stage: orUnknown(first.BlockedStage), Reason: orUnknown(first.BlockedReason)}]++
		}
		durations, noDuration = collect(durations, noDuration, first.DurationMS)
		tokens, noTokens = collect(tokens, noTokens, first.TotalTokens)
		if first.Retries == nil {
			noRetries++
		} else {
			retries = append(retries, int64(*first.Retries))
		}
		redone, prior, unknown := redoneWork(runs[target])
		g.Redo.Num += redone
		g.Redo.Den += prior
		g.RedoMissing += unknown
	}
	den := 0
	for cat, n := range g.Counts {
		if inDenominator(cat) {
			den += n
		}
	}
	g.Direct = Rate{g.Counts[catDirect], den}
	g.Cumulative = Rate{g.Counts[catDirect] + g.Counts[catAutoRepaired] + g.Counts[catRepairUnknown], den}
	g.RepairSuccess = Rate{repairCompleted, repairEntered}
	g.Duration, g.Tokens, g.Retries = newDist(durations, noDuration), newDist(tokens, noTokens), newDist(retries, noRetries)
	for b, n := range blocks {
		b.Count = n
		g.Blocks = append(g.Blocks, b)
	}
	sort.Slice(g.Blocks, func(i, j int) bool {
		a, b := g.Blocks[i], g.Blocks[j]
		if a.Count != b.Count {
			return a.Count > b.Count
		}
		return a.Stage+"\x00"+a.Reason < b.Stage+"\x00"+b.Reason
	})
	return g
}

func collect(values []int64, missing int, v *int64) ([]int64, int) {
	if v == nil {
		return values, missing + 1
	}
	return append(values, *v), missing
}

// inDenominator reports whether a target has a usable first execution.
func inDenominator(category string) bool {
	switch category {
	case catNotRun, catFirstMissing, catNotReadOnly:
		return false
	}
	return true
}

func judge(s Sample, target string, runs []*Record) TargetResult {
	res := TargetResult{Sample: s, Target: target, Runs: len(runs), Category: catNotRun}
	if len(runs) == 0 {
		return res
	}
	first := runs[0]
	res.First = first
	switch {
	case first.Intervention != interventionNone:
		res.Category = catFirstMissing
	case first.Published != nil && *first.Published:
		res.Category = catNotReadOnly
	case first.undetermined():
		res.Category = catUndetermined
	case first.complete() && first.RepairsAttempted == nil:
		res.Category = catRepairUnknown
	case first.complete() && *first.RepairsAttempted == 0:
		res.Category = catDirect
	case first.complete():
		res.Category = catAutoRepaired
	default:
		res.Category = catIncomplete
		for _, later := range runs[1:] {
			if later.complete() {
				res.Category, res.Later = catCompletedLater, later
				break
			}
		}
	}
	return res
}

func missingNote(res TargetResult) string {
	switch res.Category {
	case catNotRun:
		return res.Target + ": no recorded execution; excluded from the denominator"
	case catFirstMissing:
		return fmt.Sprintf("%s: earliest record %s is a follow-up, the first execution is missing; excluded from the denominator", res.Target, res.First.RunID)
	case catNotReadOnly:
		return fmt.Sprintf("%s: run %s had publication enabled; excluded from the denominator", res.Target, res.First.RunID)
	case catUndetermined:
		return fmt.Sprintf("%s: run %s lacks the outcome, acceptance or report check; in the denominator, not counted as completed", res.Target, res.First.RunID)
	case catRepairUnknown:
		return fmt.Sprintf("%s: run %s completed but its repair count is missing; counted in the cumulative rate only", res.Target, res.First.RunID)
	}
	return ""
}

// redoneWork compares each follow-up run with the work earlier runs of the
// same target had finished. It returns tasks executed again, tasks that
// were already done, and follow-up runs whose executed tasks are unknown.
func redoneWork(runs []*Record) (redone, prior, unknown int) {
	done := map[string]bool{}
	for i, run := range runs {
		if i > 0 && len(done) > 0 {
			known := len(run.Tasks) > 0
			again := 0
			for _, t := range run.Tasks {
				if t.Changed == nil {
					known = false
				} else if *t.Changed && done[t.Key] {
					again++
				}
			}
			if known {
				redone += again
				prior += len(done)
			} else {
				unknown++
			}
		}
		for _, t := range run.Tasks {
			if t.Status == "done" {
				done[t.Key] = true
			}
		}
	}
	return redone, prior, unknown
}

// verdict states whether a group reached the suggested thresholds. It is
// only evaluable when every sample target has a live first execution.
func (g Group) verdict(samples int) string {
	if g.Direct.Den < samples || g.Live < samples {
		return fmt.Sprintf("not evaluable: %d of %d sample targets have a live first execution", g.Live, samples)
	}
	if g.Direct.meets(directThreshold) && g.Cumulative.meets(cumulativeThreshold) {
		return "met"
	}
	return "not met"
}
