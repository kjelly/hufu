package main

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
)

// Verdicts an independent annotator can give one finding.
const (
	verdictConfirmed     = "confirmed"
	verdictFalsePositive = "false_positive"
	verdictMissed        = "missed"
	verdictUndetermined  = "undetermined"
)

// AnnotatedFinding is the annotator's judgment of one finding. A missed
// finding is one the annotator found and the review did not report.
type AnnotatedFinding struct {
	ID               string `json:"id"`
	Verdict          string `json:"verdict"`
	ReportedSeverity string `json:"reported_severity,omitempty"`
	ExpectedSeverity string `json:"expected_severity,omitempty"`
	EvidenceLost     bool   `json:"evidence_lost,omitempty"`
}

// Annotation is one independent human review of one run's report.
type Annotation struct {
	Target   string             `json:"target"`
	RunID    string             `json:"run_id"`
	Scope    string             `json:"scope"`
	Findings []AnnotatedFinding `json:"findings"`
}

// AnnotationSet is the annotation file.
type AnnotationSet struct {
	Annotations []Annotation `json:"annotations"`
}

// Quality totals the annotated runs. A run that did not complete is listed
// under NotAssessed and contributes to no count: an unfinished review says
// nothing about defects. A run annotated twice with the same content counts
// once; annotations of one run that disagree are listed under NotAssessed
// and none of them is counted.
type Quality struct {
	Assessed                                                  []Annotation
	NotAssessed                                               []string
	Duplicates                                                int
	Confirmed, FalsePositives, Missed, Undetermined           int
	EvidenceLost, SeverityChanged, SeverityUnknown, ZeroFound int
}

func readAnnotations(path string) (AnnotationSet, error) {
	var set AnnotationSet
	data, err := os.ReadFile(path)
	if err != nil {
		return set, fmt.Errorf("reading annotations: %w", err)
	}
	if err := json.Unmarshal(data, &set); err != nil {
		return set, fmt.Errorf("decoding annotations: %w", err)
	}
	for _, a := range set.Annotations {
		if a.Target == "" || a.RunID == "" || a.Scope == "" {
			return set, fmt.Errorf("annotation needs target, run_id and scope")
		}
		for _, f := range a.Findings {
			switch f.Verdict {
			case verdictConfirmed, verdictFalsePositive, verdictMissed, verdictUndetermined:
			default:
				return set, fmt.Errorf("annotation for %s has unknown verdict %q", a.RunID, f.Verdict)
			}
		}
	}
	return set, nil
}

func assess(set AnnotationSet, records []Record) Quality {
	byRun := map[string]Record{}
	for _, r := range records {
		byRun[r.RunID] = r
	}
	var q Quality
	// distinct holds the different annotations of each run, in file order.
	distinct := map[string][]Annotation{}
	var order []string
	for _, a := range set.Annotations {
		earlier := distinct[a.RunID]
		if slices.ContainsFunc(earlier, func(e Annotation) bool { return reflect.DeepEqual(e, a) }) {
			q.Duplicates++
			continue
		}
		if len(earlier) == 0 {
			order = append(order, a.RunID)
		}
		distinct[a.RunID] = append(earlier, a)
	}
	for _, runID := range order {
		a := distinct[runID][0]
		rec, ok := byRun[runID]
		switch {
		case len(distinct[runID]) > 1:
			q.NotAssessed = append(q.NotAssessed, fmt.Sprintf("%s run %s: %d annotations with different content; none counted until they are reconciled", a.Target, runID, len(distinct[runID])))
			continue
		case !ok:
			q.NotAssessed = append(q.NotAssessed, fmt.Sprintf("%s run %s: no such recorded run", a.Target, runID))
			continue
		case rec.Target != a.Target:
			q.NotAssessed = append(q.NotAssessed, fmt.Sprintf("%s run %s: the run reviewed %s", a.Target, runID, rec.Target))
			continue
		case !rec.complete():
			q.NotAssessed = append(q.NotAssessed, fmt.Sprintf("%s run %s: review did not complete (%s); not counted as defect-free", a.Target, runID, orUnknown(rec.Outcome)))
			continue
		}
		q.Assessed = append(q.Assessed, a)
		if len(a.Findings) == 0 {
			q.ZeroFound++
		}
		for _, f := range a.Findings {
			switch f.Verdict {
			case verdictConfirmed:
				q.Confirmed++
			case verdictFalsePositive:
				q.FalsePositives++
			case verdictMissed:
				q.Missed++
			case verdictUndetermined:
				q.Undetermined++
			}
			if f.EvidenceLost {
				q.EvidenceLost++
			}
			if f.Verdict != verdictConfirmed {
				continue
			}
			if f.ReportedSeverity == "" || f.ExpectedSeverity == "" {
				q.SeverityUnknown++
			} else if f.ReportedSeverity != f.ExpectedSeverity {
				q.SeverityChanged++
			}
		}
	}
	return q
}
