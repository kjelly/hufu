package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kjelly/hufu/internal/tools"
)

// Bound the integration handoff separately from individual review parts.
const discoveryLookupLimit = 8
const maxIntegrationBytes = 96 << 10

type discoveryPlan struct {
	SourceCount    int          `json:"source_count,omitempty"`
	Continuations  []string     `json:"continuations,omitempty"`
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
	Claims        []candidateOrigin `json:"claims,omitempty"`
	PriorFindings []finding         `json:"previous_findings,omitempty"`
	Questions     []string          `json:"questions,omitempty"`
	Diff          []diffExcerpt     `json:"diff"`
	Followup      bool              `json:"followup"`
	Previous      string            `json:"previous_report,omitempty"`
	OmittedDiff   int               `json:"incomplete_diffs"`
	URL           string            `json:"pr_url"`
	Head          string            `json:"head_sha"`
	Base          string            `json:"base_sha"`
	Language      string            `json:"response_language"`
	Parts         []partBrief       `json:"reports"`
	Notes         []discoveryNote   `json:"notes"`
	Excerpts      []sourceExcerpt   `json:"source"`
	Missing       int               `json:"missing_reads"`
	Clipped       int               `json:"clipped_entries"`
}

func needsIntegration(scope prScope, d discoveryResults) bool {
	if scope.Requested.Action != operationReview {
		return false
	}
	if scope.EvidenceParts > 1 || overlappingCandidates(d.Candidates) {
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
		brief := partBrief{ContextStatus: part.ContextStatus, Pass: i + 1, Part: part.Part}
		for _, req := range part.Requests {
			if req.Hypothesis != "" {
				brief.Summary += "Hypothesis: " + req.Hypothesis + "\n"
			}
		}
		brief.Summary += part.Report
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
			loc.Hypothesis = "" // The question is preserved in the brief, not part of source identity.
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
	data.Claims = visibleClaims(d.Candidates)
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
	reader := contextReader{changes: d.Changes, inherited: d.Sources, scope: scope, workspace: workspace, run: run, files: make(map[contextFileKey]contextFile),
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
		if len(encoded) > maxIntegrationBytes-128 {
			data.Excerpts = data.Excerpts[:len(data.Excerpts)-1]
			data.Missing++
		} else if excerpt.Gap != "" {
			data.Missing++
		}
	}
	encoded, err := json.Marshal(data)
	if err != nil || len(encoded) > maxIntegrationBytes {
		return result{}, fmt.Errorf("invalid discovery evidence size")
	}
	var inputs []artifact
	var reads []tools.ArtifactReadCoverage
	var continuationIDs []string
	for i, part := range discoveryFragments(encoded) {
		name := "discovery.json"
		if len(encoded) > maxReviewPartBytes {
			name = fmt.Sprintf("discovery-%d.txt", i+1)
		}
		evidence, err := writeArtifact(workspace, name, "github_pr_discovery", fmt.Sprintf("Discovery reports and requested source, part %d", i+1), part)
		if err != nil {
			return result{}, err
		}
		size := int64(evidence.Bytes)
		inputs = append(inputs, evidence)
		if i > 0 {
			continuationIDs = append(continuationIDs, evidence.ID)
		}
		reads = append(reads, tools.ArtifactReadCoverage{ArtifactID: evidence.ID, SHA256: evidence.SHA256, ByteSize: size, Ranges: []tools.ArtifactByteRange{{Start: 0, End: size}}})
	}
	item := map[string]any{"key": "integration", "bindings": map[string]string{"pr_url": scope.URL, "report_language": data.Language}, "inputs": inputs, "required_reads": reads}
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
	out.Outputs["discovery_plan"] = discoveryPlan{SourceCount: len(data.Excerpts), Head: scope.HeadSHA, Base: scope.BaseSHA, Manifest: manifest.ID, Evidence: inputs[0].ID, Continuations: continuationIDs, Budget: budget, Missing: data.Missing, Clipped: data.Clipped, IncompleteDiff: data.OmittedDiff}
	out.Artifacts = append(inputs, manifest)
	return out, nil
}

// Keep each required read within the worker artifact limit. The ordinal
// makes identical stretches of a generated patch distinct content IDs.
// Strip the header and concatenate in order to recover the original JSON.
func discoveryFragments(data []byte) [][]byte {
	if len(data) <= maxReviewPartBytes {
		return [][]byte{data}
	}
	var parts [][]byte
	for len(data) > 0 {
		header := []byte(fmt.Sprintf("Discovery fragment %d\n", len(parts)+1))
		n := maxReviewPartBytes - len(header)
		if n >= len(data) {
			n = len(data)
		} else {
			// Prefer a file boundary, then an escaped source newline.
			if i := bytes.LastIndex(data[:n], []byte(`},{"path":`)); i >= n*3/4 {
				n = i + 2
			} else if i := bytes.LastIndex(data[:n], []byte(`\n`)); i >= n*3/4 {
				n = i + 2
			} else {
				for !utf8.RuneStart(data[n]) {
					n--
				}
			}
		}
		parts = append(parts, append(header, data[:n]...))
		data = data[n:]
	}
	return parts
}

func includesEvidence(plan discoveryPlan, id string) bool {
	if id == plan.Evidence {
		return true
	}
	for _, other := range plan.Continuations {
		if id == other {
			return true
		}
	}
	return false
}

type duplicateNote struct {
	Note   json.Number `json:"note"`
	SameAs json.Number `json:"same_as"`
}

type integrationCounterEvidence struct {
	Candidate string         `json:"candidate"`
	Summary   string         `json:"summary"`
	Locations []codeLocation `json:"locations"`
	Evidence  []string       `json:"evidence"`
}

type integrationReport struct {
	Links           []candidateLink              `json:"candidate_duplicates"`
	Report          string                       `json:"report"`
	Findings        []finding                    `json:"findings"`
	CounterEvidence []integrationCounterEvidence `json:"counter_evidence"`
	Limitations     []reviewLimitation           `json:"limitations"`
	Requests        []integrationRequest         `json:"requests"`
	Duplicates      []duplicateNote              `json:"duplicates"`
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
	// The evidence inventory requires both collector receipts, even
	// when the first collector produced no integration workset.
	return bindIntegration(view, scope, d, true)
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
	if err := json.Unmarshal(collector.Result.Outputs["discovery_plan"], &plan); err != nil {
		return fmt.Errorf("invalid frozen discovery plan encoding: %w", err)
	}
	if plan.Head != scope.HeadSHA || plan.Base != scope.BaseSHA || plan.Manifest == "" || plan.Evidence == "" {
		return fmt.Errorf("invalid frozen discovery plan (head matches %t, base matches %t, manifest present %t, evidence present %t)", plan.Head == scope.HeadSHA, plan.Base == scope.BaseSHA, plan.Manifest != "", plan.Evidence != "")
	}
	source, err := view.unique(integrate)
	if err != nil || !source.VerifiedResult || source.Result == nil || source.Result.Payload == nil ||
		!sameReviewSources(source.EvidenceFrom, []string{collector.ID}) || source.Binding == nil ||
		source.Binding.SourceArtifact.TaskID != collector.ID || source.Binding.SourceArtifactID != plan.Manifest || source.Binding.ItemKey != "integration" ||
		source.Binding.Bindings["pr_url"] != scope.URL || source.Binding.Bindings["report_language"] != effectiveResponseLanguage(scope) {
		return fmt.Errorf("missing accepted integration for this discovery workset")
	}
	sources, err := verifiedDiscoverySources(view.ArtifactDirectory, plan, scope, followup)
	if err != nil {
		return err
	}
	d.Sources = append(d.Sources, sources...)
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
	return recordIntegrationFindings(d, plan, source.ID, report)
}

func recordIntegrationFindings(d *discoveryResults, plan discoveryPlan, sourceID string, report integrationReport) error {
	prior := len(d.Candidates)
	if err := bindCounterEvidence(d.Candidates[:prior], plan, sourceID, report.CounterEvidence); err != nil {
		return err
	}
	for i, item := range report.Findings {
		if len(item.Evidence) != 1 || !includesEvidence(plan, item.Evidence[0]) {
			return fmt.Errorf("integration finding must cite its assigned evidence")
		}
		item.Evidence = nil
		d.Candidates = append(d.Candidates, reviewCandidate{ID: fmt.Sprintf("%s/%d", sourceID, i), Item: item})
	}
	d.Candidates = mergeCandidateLinks(d.Candidates, prior, report.Links)
	return nil
}

func bindCounterEvidence(existing []reviewCandidate, plan discoveryPlan, sourceTaskID string, entries []integrationCounterEvidence) error {
	for _, entry := range entries {
		if len(entry.Evidence) != 1 || !includesEvidence(plan, entry.Evidence[0]) {
			return fmt.Errorf("integration counter-evidence must cite its assigned evidence")
		}
	}
	if len(entries) == 0 || len(existing) == 0 {
		return nil
	}
	visible := make(map[string]int, len(existing))
	indexByID := make(map[string]int, len(existing))
	for i, c := range existing {
		indexByID[c.ID] = i
	}
	for _, claim := range visibleClaims(existing) {
		if idx, ok := indexByID[claim.ID]; ok {
			visible[claim.ID] = idx
		}
	}
	perPass := make(map[string]int)
	for _, entry := range entries {
		summary := strings.TrimSpace(entry.Summary)
		if summary == "" {
			continue
		}
		idx, ok := visible[entry.Candidate]
		if !ok || perPass[entry.Candidate] >= 2 || len(existing[idx].CounterEvidence) >= 4 {
			continue
		}
		var locs []codeLocation
		seen := make(map[codeLocation]bool, len(entry.Locations))
		for _, loc := range entry.Locations {
			loc.Hypothesis = ""
			if loc.Line != "" {
				if line, valid := sourceLine(loc.Line); valid && line > 0 {
					loc.Line = json.Number(fmt.Sprint(line))
				}
			}
			if seen[loc] {
				continue
			}
			seen[loc] = true
			locs = append(locs, loc)
		}
		if len(locs) == 0 {
			continue
		}
		existing[idx].CounterEvidence = append(existing[idx].CounterEvidence, candidateCounterEvidence{
			SourceTaskID: sourceTaskID,
			Summary:      summary,
			Locations:    locs,
			Evidence:     append([]string(nil), entry.Evidence...),
		})
		perPass[entry.Candidate]++
	}
	return nil
}
