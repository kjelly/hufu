package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/kjelly/hufu/internal/tools"
)

// Keep the handoff within one review part and leave source budget for verification.
const discoveryLookupLimit = 8

type discoveryPlan struct {
	IncompleteDiff int          `json:"incomplete_diffs"`
	Head           string       `json:"head"`
	Base           string       `json:"base"`
	Manifest       string       `json:"manifest"`
	Evidence       string       `json:"evidence"`
	Budget         lookupBudget `json:"budget"`
	Missing        int          `json:"missing"`
	Clipped        int          `json:"clipped"`
}

type partBrief struct {
	ContextStatus string `json:"context_status,omitempty"`
	Pass          int    `json:"pass"`
	Part          string `json:"part"`
	Summary       string `json:"summary"`
	Clipped       bool   `json:"clipped,omitempty"`
}

type discoveryNote struct {
	ID    int    `json:"id"`
	Scope bool   `json:"scope,omitempty"`
	Text  string `json:"text"`
}

type integrationRequest struct {
	Path     string      `json:"path"`
	Side     string      `json:"side"`
	Line     json.Number `json:"line,omitempty"`
	Match    string      `json:"match,omitempty"`
	Question string      `json:"question"`
}

type integrationEvidence struct {
	PriorFindings []finding       `json:"previous_findings,omitempty"`
	Questions     []string        `json:"questions,omitempty"`
	Diff          []diffExcerpt   `json:"diff"`
	Followup      bool            `json:"followup"`
	Previous      string          `json:"previous_report,omitempty"`
	OmittedDiff   int             `json:"incomplete_diffs"`
	URL           string          `json:"pr_url"`
	Head          string          `json:"head_sha"`
	Base          string          `json:"base_sha"`
	Language      string          `json:"response_language"`
	Parts         []partBrief     `json:"reports"`
	Notes         []discoveryNote `json:"notes"`
	Excerpts      []sourceExcerpt `json:"source"`
	Missing       int             `json:"missing_reads"`
	Clipped       int             `json:"clipped_entries"`
}

func needsIntegration(scope prScope, d discoveryResults) bool {
	if scope.Requested.Action != operationReview {
		return false
	}
	if scope.EvidenceParts > 1 {
		return true
	}
	for _, part := range d.Parts {
		if len(part.Requests) > 0 || part.ContextStatus == "unlocatable" {
			return true
		}
	}
	return false
}

// Only full, visible notes can participate in duplicate decisions. IDs refer
// to the original ordered inventory so omitted notes are never renumbered.
func integrationNotes(scope prScope, d discoveryResults) ([]discoveryNote, int, error) {
	required, err := scopeReviewLimitations(scope, d)
	if err != nil {
		return nil, 0, err
	}
	var notes []discoveryNote
	remaining := 3 << 10
	omitted := 0
	for i, line := range append(required, d.Limitations...) {
		note := discoveryNote{ID: i + 1, Scope: i < len(required), Text: line}
		raw, err := json.Marshal(note)
		if err != nil {
			return nil, 0, err
		}
		if len(raw)+1 > remaining || len(notes) >= maxReportLimitations {
			omitted++
			continue
		}
		notes = append(notes, note)
		remaining -= len(raw) + 1
	}
	return notes, omitted, nil
}

func integrationBriefs(parts []discoveryPart, budget int) ([]partBrief, int) {
	var briefs []partBrief
	clipped := 0
	for i, part := range parts {
		brief := partBrief{ContextStatus: part.ContextStatus, Pass: i + 1, Part: part.Part, Summary: part.Report}
		for _, issue := range part.Findings {
			brief.Summary += fmt.Sprintf("\nCandidate %s %s %s: %s", issue.Path, issue.Side, issue.Line, issue.Summary)
		}
		// Bound encoded size, including multi-byte characters and JSON escaping.
		limit := budget / len(parts)
		brief.Summary, brief.Clipped = boundedSummary(brief.Summary, limit)
		if brief.Clipped {
			clipped++
		}
		briefs = append(briefs, brief)
	}
	return briefs, clipped
}

func discoveryLocations(parts []discoveryPart) []codeLocation {
	var locations []codeLocation
	seen := make(map[codeLocation]bool)
	// Every pass gets its first choice before any pass gets a second.
	for index := 0; index < 2; index++ {
		for _, part := range parts {
			if len(part.Requests) <= index {
				continue
			}
			loc := part.Requests[index]
			if loc.Line != "" {
				if line, ok := sourceLine(loc.Line); ok {
					loc.Line = json.Number(fmt.Sprint(line))
				}
			}
			if !seen[loc] {
				seen[loc] = true
				locations = append(locations, loc)
			}
		}
	}
	return locations
}

func prepareDiscovery(ctx context.Context, workspace string, scope prScope, d discoveryResults, run githubCommand) (result, error) {
	required := discoveryRequired(scope, d)
	out := result{Outputs: map[string]any{"integration_required": required}}
	if !required {
		return out, nil
	}
	notes, omitted, err := integrationNotes(scope, d)
	if err != nil {
		return result{}, err
	}
	budgetBytes := 7 << 10
	if d.Followup {
		budgetBytes = 3 << 10
	}
	briefs, clipped := integrationBriefs(d.Parts, budgetBytes)
	data := integrationEvidence{URL: scope.URL, Head: scope.HeadSHA, Base: scope.BaseSHA, Language: effectiveResponseLanguage(scope), Parts: briefs, Notes: notes, Clipped: clipped + omitted}
	data.Followup = d.Followup
	data.Diff, data.OmittedDiff = diffExcerpts(d.Changes)
	locations := discoveryLocations(d.Parts)
	if d.Followup {
		var shortened bool
		data.Previous, shortened = boundedSummary(d.Integration, 2048)
		if shortened {
			data.Clipped++
		}
		remaining := 3 << 10
		for _, item := range d.PriorFindings {
			item.Detail = ""
			item.Context = nil
			item.Evidence = nil
			encoded, err := json.Marshal(item)
			if err != nil {
				return result{}, err
			}
			if len(encoded)+1 > remaining {
				data.Clipped++
				continue
			}
			remaining -= len(encoded) + 1
			data.PriorFindings = append(data.PriorFindings, item)
		}
		locations = nil
		for _, req := range d.Supplemental {
			locations = append(locations, codeLocation{Path: req.Path, Side: req.Side, Match: req.Match, Line: req.Line})
			data.Questions = append(data.Questions, req.Question)
		}
	}
	reader := contextReader{scope: scope, workspace: workspace, run: run, files: make(map[contextFileKey]contextFile),
		limits: &sourceLimits{requests: 16, total: 20 * time.Second, retryDelay: sourceRetryDelay}}
	baseTime := sourceTimeBudget
	if d.Followup {
		reader.priorFiles = d.Budget.Files
		reader.sourceRequests = d.Budget.Requests
		reader.comparisonBaseSHA = d.Budget.MergeBase
		reader.comparisonChecked = d.Budget.MergeBase != ""
		reader.limits.requests = reader.sourceRequests + 6
		reader.limits.total = 10 * time.Second
		baseTime = d.Budget.Remaining
	}
	for i, loc := range locations {
		if i >= discoveryLookupLimit {
			data.Missing++
			continue
		}
		excerpt := reader.excerpt(ctx, loc)
		if err := ctx.Err(); err != nil {
			return result{}, err
		}
		data.Excerpts = append(data.Excerpts, excerpt)
		encoded, err := json.Marshal(data)
		if err != nil {
			return result{}, err
		}
		if len(encoded) > maxReviewPartBytes-128 {
			data.Excerpts = data.Excerpts[:len(data.Excerpts)-1]
			data.Missing++
		} else if excerpt.Gap != "" {
			data.Missing++
		}
	}
	encoded, err := json.Marshal(data)
	if err != nil || len(encoded) > maxReviewPartBytes {
		return result{}, fmt.Errorf("invalid discovery evidence size")
	}
	evidence, err := writeArtifact(workspace, "discovery.json", "github_pr_discovery", "Discovery reports and requested source", encoded)
	if err != nil {
		return result{}, err
	}
	size := int64(evidence.Bytes)
	reads := []tools.ArtifactReadCoverage{{ArtifactID: evidence.ID, SHA256: evidence.SHA256, ByteSize: size, Ranges: []tools.ArtifactByteRange{{Start: 0, End: size}}}}
	item := map[string]any{"key": "integration", "bindings": map[string]string{"pr_url": scope.URL, "report_language": data.Language}, "inputs": []artifact{evidence}, "required_reads": reads}
	manifestData, err := json.Marshal(map[string]any{"schema_version": 2, "items": []map[string]any{item}})
	if err != nil {
		return result{}, err
	}
	manifest, err := writeArtifact(workspace, "discovery-workset.json", "workset_manifest", "Discovery integration workset", manifestData)
	if err != nil {
		return result{}, err
	}
	budget := reader.budget()
	if !reader.sourceDeadline.IsZero() {
		budget.Remaining += baseTime - reader.limits.total
	} else {
		budget.Remaining = baseTime
	}
	out.Outputs["discovery_plan"] = discoveryPlan{Head: scope.HeadSHA, Base: scope.BaseSHA, Manifest: manifest.ID, Evidence: evidence.ID, Budget: budget, Missing: data.Missing, Clipped: data.Clipped, IncompleteDiff: data.OmittedDiff}
	out.Artifacts = []artifact{evidence, manifest}
	return out, nil
}

type duplicateNote struct {
	Note   json.Number `json:"note"`
	SameAs json.Number `json:"same_as"`
}

type integrationReport struct {
	Report      string               `json:"report"`
	Findings    []finding            `json:"findings"`
	Limitations []reviewLimitation   `json:"limitations"`
	Requests    []integrationRequest `json:"requests"`
	Duplicates  []duplicateNote      `json:"duplicates"`
}

// Scope facts are immutable. A note may only refer to an earlier retained
// representative. Invalid, chained or unseen references keep the original.
func mergeNotes(scope prScope, d *discoveryResults, duplicates []duplicateNote) error {
	notes, _, err := integrationNotes(scope, *d)
	if err != nil {
		return err
	}
	visible := make(map[int]bool)
	for _, n := range notes {
		visible[n.ID] = true
	}
	given := make(map[int]int)
	for _, pair := range duplicates {
		id, ok := sourceLine(pair.Note)
		prior, valid := sourceLine(pair.SameAs)
		if ok && valid {
			given[id] = prior
		}
	}
	first := len(scope.Gaps) + 1
	kept := make([]string, 0, len(d.Limitations))
	for i, text := range d.Limitations {
		id := first + i
		earlier := given[id]
		if earlier < id && visible[id] && visible[earlier] {
			delete(visible, id)
			continue
		}
		kept = append(kept, text)
	}
	d.Limitations = kept
	return nil
}

func bindDiscovery(view reviewSourceView, scope prScope, d *discoveryResults) error {
	if err := bindIntegration(view, scope, d, false); err != nil {
		return err
	}
	if d.Followup {
		return bindIntegration(view, scope, d, true)
	}
	for _, task := range view.Tasks {
		if task.ContractID == "prepare-followup" || task.ContractID == "integrate-followup" {
			return fmt.Errorf("unexpected discovery followup")
		}
	}
	return nil
}

func discoveryRequired(scope prScope, d discoveryResults) bool {
	if d.Followup {
		return len(d.Supplemental) > 0
	}
	return needsIntegration(scope, d)
}

func bindIntegration(view reviewSourceView, scope prScope, d *discoveryResults, followup bool) error {
	prepare, integrate := "prepare-discovery", "integrate-pr"
	if followup {
		prepare, integrate = "prepare-followup", "integrate-followup"
	}
	collector, err := view.unique(prepare)
	var required bool
	if err != nil || !collector.VerifiedOutputs || collector.Result == nil || !sameReviewSources(collector.EvidenceFrom, d.SourceIDs) ||
		json.Unmarshal(collector.Result.Outputs["integration_required"], &required) != nil || required != discoveryRequired(scope, *d) {
		return fmt.Errorf("discovery collection does not match accepted PR parts")
	}
	d.SourceIDs = append(d.SourceIDs, collector.ID)
	if !required {
		for _, task := range view.Tasks {
			if task.ContractID == integrate {
				return fmt.Errorf("unexpected integration task")
			}
		}
		return nil
	}
	var plan discoveryPlan
	if json.Unmarshal(collector.Result.Outputs["discovery_plan"], &plan) != nil || plan.Head != scope.HeadSHA || plan.Base != scope.BaseSHA || plan.Manifest == "" || plan.Evidence == "" {
		return fmt.Errorf("invalid frozen discovery plan")
	}
	source, err := view.unique(integrate)
	if err != nil || !source.VerifiedResult || source.Result == nil || source.Result.Payload == nil ||
		!sameReviewSources(source.EvidenceFrom, []string{collector.ID}) || source.Binding == nil ||
		source.Binding.SourceArtifact.TaskID != collector.ID || source.Binding.SourceArtifactID != plan.Manifest || source.Binding.ItemKey != "integration" ||
		source.Binding.Bindings["pr_url"] != scope.URL || source.Binding.Bindings["report_language"] != effectiveResponseLanguage(scope) {
		return fmt.Errorf("missing accepted integration for this discovery workset")
	}
	var report integrationReport
	if json.Unmarshal(source.Result.Payload.Value, &report) != nil || strings.TrimSpace(report.Report) == "" {
		return fmt.Errorf("invalid discovery integration report")
	}
	if err := mergeNotes(scope, d, report.Duplicates); err != nil {
		return err
	}
	d.SourceIDs = append(d.SourceIDs, source.ID)
	d.Budget = plan.Budget
	if followup {
		d.Integration += "\n\n" + report.Report
	} else {
		d.Integration = report.Report
		d.PriorFindings = report.Findings
	}
	d.addLimitations(scope, report.Limitations)
	if !followup {
		d.Followup = true
		d.Supplemental = report.Requests
		if plan.IncompleteDiff > 0 {
			d.CollectionGaps = append(d.CollectionGaps, fmt.Sprintf("Incomplete or omitted diff excerpts in integration: %d.", plan.IncompleteDiff))
		}
	} else if len(report.Requests) > 0 {
		d.CollectionGaps = append(d.CollectionGaps, fmt.Sprintf("Additional source locations still requested after integration: %d.", len(report.Requests)))
	}
	if plan.Missing > 0 {
		d.CollectionGaps = append(d.CollectionGaps, fmt.Sprintf("Discovery source locations unavailable or over budget: %d.", plan.Missing))
	}
	if plan.Clipped > 0 {
		d.CollectionGaps = append(d.CollectionGaps, fmt.Sprintf("Reports shortened or entries omitted from the integration input: %d.", plan.Clipped))
	}
	for i, item := range report.Findings {
		if len(item.Evidence) != 1 || item.Evidence[0] != plan.Evidence {
			return fmt.Errorf("integration finding must cite its assigned evidence")
		}
		item.Evidence = nil
		d.Candidates = append(d.Candidates, reviewCandidate{ID: fmt.Sprintf("%s/%d", source.ID, i), Item: item})
	}
	return nil
}
