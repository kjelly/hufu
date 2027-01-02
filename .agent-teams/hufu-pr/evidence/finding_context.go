package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kjelly/hufu/internal/tools"
	"github.com/kjelly/hufu/internal/utils"
)

const (
	findingsPerBatch          = 4
	maxVerificationBatches    = 15
	maxVerificationCandidates = maxVerificationBatches * findingsPerBatch
	maxContextFiles           = 24
	maxExcerptBytes           = 8192
	excerptRadius             = 16
)

type findingPlan struct {
	Budget lookupBudget `json:"budget"`

	Language      string                               `json:"report_language"`
	VerifierModel string                               `json:"verifier_model,omitempty"`
	HeadSHA       string                               `json:"head_sha"`
	BaseSHA       string                               `json:"base_sha"`
	ManifestID    string                               `json:"manifest_id"`
	OmittedCount  int                                  `json:"omitted_count,omitempty"`
	Batches       map[string]map[string]plannedFinding `json:"batches"`
}

type plannedFinding struct {
	ArtifactID              string `json:"artifact_id"`
	Complete                bool   `json:"complete"`
	AnchorVerified          bool   `json:"anchor_verified,omitempty"`
	CounterEvidenceVerified bool   `json:"counter_evidence_verified,omitempty"`
}

type findingCounterEvidence struct {
	SourceTaskID string          `json:"source_task_id,omitempty"`
	Opinion      string          `json:"integration_opinion"`
	Evidence     []string        `json:"evidence"`
	Excerpts     []sourceExcerpt `json:"excerpts"`
}

type findingContext struct {
	Inherited []sourceExcerpt `json:"inherited,omitempty"`
	Round     int             `json:"round,omitempty"`
	Related   []sourceExcerpt `json:"related,omitempty"`

	Candidate         reviewCandidate          `json:"candidate"`
	CounterEvidence   []findingCounterEvidence `json:"counter_evidence,omitempty"`
	PRURL             string                   `json:"pr_url"`
	HeadSHA           string                   `json:"head_sha"`
	BaseSHA           string                   `json:"base_sha"`
	ComparisonBaseSHA string                   `json:"comparison_base_sha,omitempty"`
	Change            findingChange            `json:"change"`
	Excerpts          []sourceExcerpt          `json:"excerpts"`
}

type sourceExcerpt struct {
	Declaration string       `json:"go_declaration,omitempty"`
	Location    codeLocation `json:"location"`
	SHA         string       `json:"sha,omitempty"`
	First       int          `json:"first_line,omitempty"`
	Last        int          `json:"last_line,omitempty"`
	Text        string       `json:"text,omitempty"`
	// MaskedLines is a comma-separated list of the physical lines of Text
	// replaced by a redaction marker. It states the affected scope; those
	// lines never establish a claim. A string keeps the excerpt comparable.
	MaskedLines string `json:"masked_lines,omitempty"`
	Gap         string `json:"gap,omitempty"`
}

type contextFileKey struct {
	path string
	sha  string
}

type contextFile struct {
	functions []functionRange
	text      string
	masked    map[int]bool
	gap       string
}

type contextReader struct {
	symbols    map[string]goIndex
	inherited  []sourceExcerpt
	previous   map[string]findingContext
	requests   map[string][]codeLocation
	priorFiles int

	scope             prScope
	workspace         string
	run               githubCommand
	files             map[contextFileKey]contextFile
	changes           []changedFile
	comparisonChecked bool
	comparisonBaseSHA string
	comparisonGap     string
	sourceRequests    int
	sourceDeadline    time.Time
	// limits replaces the default source budgets in tests.
	limits *sourceLimits
}

type sourceLimits struct {
	requests   int
	total      time.Duration
	retryDelay time.Duration
}

func candidateSeverityRank(severity string) int {
	switch severity {
	case "error":
		return 0
	case "warning":
		return 1
	case "info":
		return 2
	default:
		return 3
	}
}

func selectVerificationCandidates(candidates []reviewCandidate) ([]reviewCandidate, int) {
	if len(candidates) <= maxVerificationCandidates {
		return candidates, 0
	}
	var buckets [4][]reviewCandidate
	for _, candidate := range candidates {
		rank := candidateSeverityRank(strongestSeverity(candidate))
		buckets[rank] = append(buckets[rank], candidate)
	}
	selected := make([]reviewCandidate, 0, maxVerificationCandidates)
	for _, bucket := range buckets {
		remaining := maxVerificationCandidates - len(selected)
		if remaining == 0 {
			break
		}
		if len(bucket) > remaining {
			bucket = bucket[:remaining]
		}
		selected = append(selected, bucket...)
	}
	return selected, len(candidates) - len(selected)
}

func prepareFindingContext(ctx context.Context, workspace string, scope prScope, changes []changedFile, candidates []reviewCandidate,
	verifier string, run githubCommand, budget lookupBudget, inherited []sourceExcerpt) (result, error) {
	output := result{Outputs: map[string]any{"finding_count": len(candidates)}}
	if len(candidates) == 0 {
		return output, nil
	}
	selected, omitted := selectVerificationCandidates(candidates)
	reader := contextReader{inherited: inherited, scope: scope, workspace: workspace, run: run, files: make(map[contextFileKey]contextFile), changes: changes}
	if budget.Requests > 0 {
		reader.priorFiles = budget.Files
		reader.sourceRequests = budget.Requests
		reader.sourceDeadline = time.Now().Add(budget.Remaining)
		reader.comparisonBaseSHA = budget.MergeBase
		reader.comparisonChecked = budget.MergeBase != ""
	}
	plan := findingPlan{
		Language: scope.ResponseLanguage, VerifierModel: verifier, HeadSHA: scope.HeadSHA, BaseSHA: scope.BaseSHA,
		OmittedCount: omitted, Batches: make(map[string]map[string]plannedFinding),
	}
	if plan.Language == "" {
		plan.Language = "en"
	}
	return reader.workset(ctx, selected, plan, len(candidates))
}

func (reader *contextReader) workset(ctx context.Context, selected []reviewCandidate, plan findingPlan, count int) (result, error) {
	output := result{Outputs: map[string]any{"finding_count": count}}
	workspace, scope, verifier := reader.workspace, reader.scope, plan.VerifierModel
	var items []map[string]any
	// A small review can isolate each evidence key without exceeding the
	// workset fan-out bound. Retain throughput for larger inventories.
	batchSize := findingsPerBatch
	if len(selected) <= findingsPerBatch {
		batchSize = 1
	}
	for start := 0; start < len(selected); start += batchSize {
		key := fmt.Sprintf("finding-batch-%d", len(items)+1)
		var inputs []artifact
		var reads []tools.ArtifactReadCoverage
		batch := make(map[string]plannedFinding)
		end := start + batchSize
		if end > len(selected) {
			end = len(selected)
		}
		for i := start; i < end; i++ {
			evidence, planned, err := reader.writeCandidate(ctx, selected[i], i+1)
			if err != nil {
				return result{}, err
			}
			inputs = append(inputs, evidence)
			reads = append(reads, tools.ArtifactReadCoverage{
				ArtifactID: evidence.ID, SHA256: evidence.SHA256, ByteSize: int64(evidence.Bytes),
				Ranges: []tools.ArtifactByteRange{{Start: 0, End: int64(evidence.Bytes)}},
			})
			batch[selected[i].ID] = planned
		}
		output.Artifacts = append(output.Artifacts, inputs...)
		plan.Batches[key] = batch
		items = append(items, map[string]any{
			"key": key, "bindings": map[string]string{"pr_url": scope.URL, "verifier_model": verifier, "report_language": plan.Language},
			"inputs": inputs, "required_reads": reads,
		})
	}
	data, err := json.Marshal(map[string]any{"schema_version": 2, "items": items})
	if err != nil {
		return result{}, err
	}
	manifest, err := writeArtifact(workspace, "finding-verification-workset.json", "workset_manifest", "Finding verification workset", data)
	if err != nil {
		return result{}, err
	}
	plan.ManifestID = manifest.ID
	plan.Budget = reader.budget()
	output.Outputs["finding_plan"] = plan
	output.Artifacts = append(output.Artifacts, manifest)
	return output, nil
}

func (reader *contextReader) writeCandidate(ctx context.Context, candidate reviewCandidate, number int) (artifact, plannedFinding, error) {
	anchor := codeLocation{Path: candidate.Item.Path, Side: candidate.Item.Side, Line: candidate.Item.Line}
	if anchor.Side == "" {
		anchor.Side = "new"
	}
	source := findingContext{Candidate: candidate, PRURL: reader.scope.URL, HeadSHA: reader.scope.HeadSHA, BaseSHA: reader.scope.BaseSHA}
	locations := append([]codeLocation{anchor}, candidate.Item.Context...)
	for _, alias := range candidate.Aliases {
		locations = append(locations, alias.Item.Context...)
	}
	if previous, ok := reader.previous[candidate.ID]; ok {
		source = previous
		source.Round++
		locations = reader.requests[candidate.ID]
	}
	complete := true
	seen := make(map[codeLocation]bool)
	for _, existing := range source.Excerpts {
		seen[existing.Location] = true
		complete = complete && existing.Gap == ""
	}
	for _, location := range locations {
		if seen[location] {
			continue
		}
		seen[location] = true
		excerpt := reader.excerpt(ctx, location)
		if err := ctx.Err(); err != nil {
			return artifact{}, plannedFinding{}, err
		}
		complete = complete && excerpt.Gap == ""
		source.Excerpts = append(source.Excerpts, excerpt)
	}
	if source.Round == 0 && len(candidate.CounterEvidence) > 0 {
		counterEvidence, err := reader.resolveCounterEvidence(ctx, candidate.CounterEvidence, source.Excerpts)
		if err != nil {
			return artifact{}, plannedFinding{}, err
		}
		source.CounterEvidence = counterEvidence
	}
	source.ComparisonBaseSHA = reader.comparisonBaseSHA
	if source.Round == 0 {
		source.Change = relevantChange(reader.changes, source.Excerpts[0])
		if source.Change.Gap == "" {
			source.Related = reader.relatedFunctions(source.Excerpts)
			shown := append([]sourceExcerpt(nil), source.Excerpts...)
			for _, ce := range source.CounterEvidence {
				shown = append(shown, ce.Excerpts...)
			}
			source.Inherited = inheritSources(reader.inherited, shown)
		}
	}
	complete = complete && source.Change.Gap == ""
	// Leave room for the next two rounds even with heavily escaped source.
	limit := maxEvidenceBytes - (2-source.Round)*(16<<10)
	data, trimmedComplete, err := reader.fitFindingContext(&source, len(reader.previous[candidate.ID].Excerpts), limit)
	if trimmedComplete {
		complete = false
	}
	if len(data) > maxEvidenceBytes {
		return artifact{}, plannedFinding{}, fmt.Errorf("finding context exceeds evidence budget")
	}
	if err != nil {
		return artifact{}, plannedFinding{}, err
	}
	evidence, err := writeArtifact(reader.workspace, fmt.Sprintf("finding-context-%d.json", number),
		"github_pr_finding_context", fmt.Sprintf("Targeted context for candidate %s", candidate.ID), data)
	return evidence, plannedFinding{
		ArtifactID:              evidence.ID,
		Complete:                complete,
		AnchorVerified:          source.Change.Gap == "" && source.Change.Line > 0 && source.Excerpts[0].Gap == "",
		CounterEvidenceVerified: hasVerifiedCounterEvidence(source),
	}, err
}

func (reader *contextReader) resolveCounterEvidence(ctx context.Context, entries []candidateCounterEvidence, base []sourceExcerpt) ([]findingCounterEvidence, error) {
	shown := append([]sourceExcerpt(nil), base...)
	out := make([]findingCounterEvidence, 0, len(entries))
	for _, entry := range entries {
		var excerpts []sourceExcerpt
		for _, loc := range entry.Locations {
			excerpt, ok := reader.reuseShownExcerpt(ctx, loc, shown)
			if !ok {
				excerpt = reader.excerpt(ctx, loc)
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			excerpts = append(excerpts, excerpt)
			shown = append(shown, excerpt)
		}
		out = append(out, findingCounterEvidence{
			SourceTaskID: entry.SourceTaskID,
			Opinion:      entry.Summary,
			Evidence:     append([]string(nil), entry.Evidence...),
			Excerpts:     excerpts,
		})
	}
	return out, nil
}

func (reader *contextReader) fitFindingContext(source *findingContext, priorExcerpts, limit int) ([]byte, bool, error) {
	data, err := json.Marshal(source)
	if err != nil || len(data) <= limit {
		return data, false, err
	}
	if source.Round == 0 {
		source.Related = nil
		data, err = json.Marshal(source)
		if err != nil || len(data) <= limit {
			return data, false, err
		}
		source.Inherited = nil
		data, err = json.Marshal(source)
		if err != nil || len(data) <= limit {
			return data, false, err
		}
		for i := len(source.CounterEvidence) - 1; len(data) > limit && i >= 0; i-- {
			for j := len(source.CounterEvidence[i].Excerpts) - 1; len(data) > limit && j >= 0; j-- {
				e := &source.CounterEvidence[i].Excerpts[j]
				if e.Text == "" {
					continue
				}
				e.Text, e.First, e.Last, e.MaskedLines, e.Gap = "", 0, 0, "", "Source omitted to fit the verification artifact budget."
				data, err = json.Marshal(source)
				if err != nil {
					return nil, false, err
				}
			}
		}
	}
	trimmed := false
	for i := len(source.Excerpts) - 1; len(data) > limit && i >= 0; i-- {
		if source.Round > 0 && i < priorExcerpts {
			break
		}
		e := &source.Excerpts[i]
		if e.Text == "" {
			continue
		}
		e.Text, e.First, e.Last, e.MaskedLines, e.Gap = "", 0, 0, "", "Source omitted to fit the verification artifact budget."
		trimmed = true
		if i == 0 {
			source.Change = relevantChange(reader.changes, *e)
		}
		data, err = json.Marshal(source)
		if err != nil {
			return nil, trimmed, err
		}
	}
	return data, trimmed, nil
}

// Check identity before consulting the cache, resolving the comparison
// base or reading source. A hypothesis is prose and is not a locator.
func (loc codeLocation) masked() bool {
	return maskedLocatorValue(loc.Path) || maskedLocatorValue(loc.Match)
}

func maskedLocatorValue(value string) bool {
	return strings.Contains(value, "[REDACTED]") || strings.Contains(value, "[REDACTED:")
}

func (reader *contextReader) reuseShownExcerpt(ctx context.Context, location codeLocation, shown []sourceExcerpt) (sourceExcerpt, bool) {
	if len(shown) == 0 || location.masked() {
		return sourceExcerpt{}, false
	}
	var sha string
	switch location.Side {
	case "new":
		sha = reader.scope.HeadSHA
	case "old":
		sha = reader.comparisonBase(ctx)
	default:
		return sourceExcerpt{}, false
	}
	if sha == "" || !fs.ValidPath(location.Path) || location.Path == "." || len(location.Path) > 1024 ||
		strings.Contains(location.Path, "\\") || strings.ContainsFunc(location.Path, unicode.IsControl) {
		return sourceExcerpt{}, false
	}
	line, valid := sourceLine(location.Line)
	if !valid {
		return sourceExcerpt{}, false
	}
	for _, prior := range shown {
		if prior.Gap != "" || prior.MaskedLines != "" || prior.SHA != sha || prior.Location.Side != location.Side || prior.Location.Path != location.Path {
			continue
		}
		switch {
		case line > 0 && location.Match == "":
			if prior.First <= line && line <= prior.Last {
				prior.Location = location
				return prior, true
			}
		case location.Match != "" && location.Line == "" && len(location.Match) <= 640 && !strings.ContainsFunc(location.Match, unicode.IsControl):
			if prior.Location.Match == location.Match ||
				(prior.Declaration != "" && prior.Declaration == symbolRequest(location.Match) && strings.HasPrefix(prior.Text, location.Match)) {
				prior.Location = location
				return prior, true
			}
		case line == 0 && location.Match == "":
			if prior.Location == location {
				return prior, true
			}
		}
	}
	return sourceExcerpt{}, false
}

func hasVerifiedCounterEvidence(source findingContext) bool {
	if len(source.CounterEvidence) == 0 || len(source.Excerpts) == 0 || source.Excerpts[0].Gap != "" {
		return false
	}
	if source.Change.Gap != "" && source.Change.GapKind != gapNoMatchingLine {
		return false
	}
	for _, ce := range source.CounterEvidence {
		if len(ce.Excerpts) == 0 {
			return false
		}
		for _, e := range ce.Excerpts {
			expectedSHA := source.HeadSHA
			if e.Location.Side == "old" {
				expectedSHA = source.ComparisonBaseSHA
			} else if e.Location.Side != "new" {
				return false
			}
			if e.Gap != "" || e.Text == "" || e.First < 1 || e.Last < e.First || expectedSHA == "" || e.SHA != expectedSHA {
				return false
			}
		}
	}
	return true
}

// resolveExcerpt returns done when inherited evidence or a gap settles the request.
func (reader *contextReader) resolveExcerpt(ctx context.Context, location codeLocation) (sourceExcerpt, bool) {
	excerpt := sourceExcerpt{Location: location}
	if location.masked() {
		excerpt.Gap = "A masked locator cannot identify source at the frozen revision."
		return excerpt, true
	}
	switch location.Side {
	case "new":
		excerpt.SHA = reader.scope.HeadSHA
	case "old":
		excerpt.SHA = reader.comparisonBase(ctx)
		if excerpt.SHA == "" {
			excerpt.Gap = reader.comparisonGap
			if excerpt.Gap == "" {
				excerpt.Gap = comparisonRejectedGap
			}
			return excerpt, true
		}
	default:
		excerpt.Gap = "Invalid snapshot side."
		return excerpt, true
	}
	if !fs.ValidPath(location.Path) || location.Path == "." || len(location.Path) > 1024 ||
		strings.Contains(location.Path, "\\") || strings.ContainsFunc(location.Path, unicode.IsControl) {
		excerpt.Gap = "Invalid repository-relative source path."
		return excerpt, true
	}
	if line, valid := sourceLine(location.Line); valid && line > 0 && location.Match == "" {
		for _, prior := range reader.inherited {
			if prior.SHA == excerpt.SHA && prior.Location.Side == location.Side && prior.Location.Path == location.Path && prior.Gap == "" && prior.First <= line && line <= prior.Last {
				prior.Location = location
				return prior, true
			}
		}
	}
	original := location
	if location.Match != "" && location.Line == "" && len(location.Match) <= 640 && !strings.ContainsFunc(location.Match, unicode.IsControl) {
		resolved, gap := reader.resolveSymbol(ctx, location, excerpt.SHA)
		if gap != "" {
			excerpt.Gap = gap
			return excerpt, true
		}
		location = resolved
		excerpt.Location = resolved
		for _, prior := range reader.inherited {
			if prior.SHA != excerpt.SHA || prior.Gap != "" || prior.Location.Path != location.Path || prior.Location.Side != location.Side {
				continue
			}
			// A corrected filename needs a declaration from the original AST.
			// Matching text alone could be inside a raw string or comment.
			if (original == location && prior.Location.Match == location.Match) ||
				(prior.Declaration != "" && prior.Declaration == symbolRequest(location.Match) && strings.HasPrefix(prior.Text, location.Match)) {
				prior.Location = location
				return prior, true
			}
		}
	}
	return excerpt, false
}

func (reader *contextReader) excerpt(ctx context.Context, original codeLocation) sourceExcerpt {
	excerpt, done := reader.resolveExcerpt(ctx, original)
	if done {
		return excerpt
	}
	location := excerpt.Location
	file := reader.readContextFile(ctx, contextFileKey{path: location.Path, sha: excerpt.SHA})
	excerpt.Gap = file.gap
	if excerpt.Gap != "" {
		return excerpt
	}
	line, valid := sourceLine(location.Line)
	if !valid {
		excerpt.Gap = "Invalid source line."
		return excerpt
	}
	if location.Match != "" {
		if line != 0 || len(location.Match) > 640 || strings.ContainsFunc(location.Match, unicode.IsControl) {
			excerpt.Gap = "Invalid source matching request."
			return excerpt
		}
		offset := strings.Index(file.text, location.Match)
		if offset < 0 || offset != strings.LastIndex(file.text, location.Match) {
			excerpt.Gap = "Source literal is missing or ambiguous at the frozen revision."
			return excerpt
		}
		line = strings.Count(file.text[:offset], "\n") + 1
		if original != location {
			verified := false
			for _, decl := range file.functions {
				if decl.first == line && decl.symbol == symbolRequest(location.Match) {
					verified = true
					break
				}
			}
			if !verified {
				excerpt.Gap = unverifiedGoDeclaration
				return excerpt
			}
		}
	}
	excerpt.Text, excerpt.First, excerpt.Last = file.targetedSource(line)
	var masked []string
	for n := excerpt.First; n <= excerpt.Last; n++ {
		if file.masked[n] {
			masked = append(masked, strconv.Itoa(n))
		}
	}
	excerpt.MaskedLines = strings.Join(masked, ",")
	// An unrelated masked line may stay in a function-sized excerpt, but a
	// masked anchor or file-wide request has no reliable text to read.
	if excerpt.MaskedLines != "" && (line == 0 || file.masked[line]) {
		excerpt.Gap = "Source excerpt contains masked lines. The omitted lines cannot establish a claim."
	}
	if excerpt.First <= 0 || excerpt.Last < excerpt.First {
		excerpt.Gap = "Source is empty or the requested line or file-wide excerpt is unavailable within the byte limit."
	}
	if excerpt.Gap == "" {
		for _, decl := range file.functions {
			if decl.first == excerpt.First && decl.last == excerpt.Last {
				excerpt.Declaration = decl.symbol
				break
			}
		}
	}
	return excerpt
}

const comparisonRejectedGap = "GitHub did not verify the merge base for the frozen comparison."

// GitHub numbers deleted lines from the three-dot comparison base.
func (reader *contextReader) comparisonBase(ctx context.Context) string {
	if reader.comparisonChecked {
		return reader.comparisonBaseSHA
	}
	endpoint := fmt.Sprintf("repos/%s/compare/%s...%s?per_page=1", reader.scope.Requested.Repository, reader.scope.BaseSHA, reader.scope.HeadSHA)
	raw, failure := reader.fetchSource(ctx, []string{"api", "--hostname", "github.com",
		"--method", "GET", "--include", "--jq", "{base: .base_commit.sha, merge_base: .merge_base_commit.sha}", endpoint})
	switch failure {
	case sourceOK:
	case sourceRetriesExhausted:
		reader.comparisonGap = "GitHub timed out or returned a server error for every allowed merge-base attempt."
	case sourceBudgetExhausted, sourceCanceled:
		// The query stays open so that it never records an unfinished attempt as a rejection.
		reader.comparisonGap = "The source lookup budget ended before GitHub verified the merge base."
		return ""
	default:
		reader.comparisonGap = comparisonRejectedGap
	}
	reader.comparisonChecked = true
	var comparison struct {
		Base      string `json:"base"`
		MergeBase string `json:"merge_base"`
	}
	if failure == sourceOK {
		// A comparison of another base, or one without a commit SHA, is rejected without a retry.
		if json.Unmarshal(raw, &comparison) == nil && comparison.Base == reader.scope.BaseSHA &&
			gitSHA.MatchString(comparison.MergeBase) {
			reader.comparisonBaseSHA = comparison.MergeBase
		} else {
			reader.comparisonGap = comparisonRejectedGap
		}
	}
	return reader.comparisonBaseSHA
}

// readContextFile shares the same cache and file cap for symbol resolution and excerpts.
func (reader *contextReader) readContextFile(ctx context.Context, key contextFileKey) contextFile {
	if file, cached := reader.files[key]; cached {
		return file
	}
	if reader.priorFiles+len(reader.files) >= maxContextFiles {
		return contextFile{gap: "Targeted source request budget exhausted."}
	}
	file, retry := reader.getFile(ctx, key)
	// A later candidate may retry a file that the shared budget cut short.
	if !retry {
		reader.files[key] = file
	}
	return file
}

// getFile reads one file at a pinned commit. The second result reports a
// lookup that the shared budget or a cancellation ended before its attempts.
func (reader *contextReader) getFile(ctx context.Context, key contextFileKey) (contextFile, bool) {
	segments := strings.Split(key.path, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	endpoint := fmt.Sprintf("repos/%s/contents/%s?ref=%s", reader.scope.Requested.Repository, strings.Join(segments, "/"), key.sha)
	raw, failure := reader.fetchSource(ctx, []string{"api", "--hostname", "github.com", "--method", "GET", "--include", endpoint})
	switch failure {
	case sourceOK:
	case sourceRetriesExhausted:
		return contextFile{gap: "GitHub timed out or returned a server error for every allowed attempt to read the file at the frozen revision."}, false
	case sourceBudgetExhausted, sourceCanceled:
		return contextFile{gap: "The source lookup budget ended before GitHub returned the file at the frozen revision."}, true
	default:
		return contextFile{gap: "GitHub did not return the file at the frozen revision."}, false
	}
	return parseContextFile(raw, key), false
}

func parseContextFile(raw []byte, key contextFileKey) contextFile {
	var file struct {
		Path     string `json:"path"`
		Type     string `json:"type"`
		Encoding string `json:"encoding"`
		Content  string `json:"content"`
		Size     int    `json:"size"`
	}
	if json.Unmarshal(raw, &file) != nil || file.Path != key.path || file.Type != "file" ||
		file.Encoding != "base64" || file.Size < 0 || file.Size > maxGitHubBytes {
		return contextFile{gap: "GitHub did not return a supported text file for the requested path."}
	}
	data, err := base64.StdEncoding.DecodeString(file.Content)
	if err != nil || len(data) != file.Size || !utf8.Valid(data) || strings.ContainsRune(string(data), 0) {
		return contextFile{gap: "GitHub source is malformed or binary."}
	}
	text := string(data)
	var secrets utils.SecretRedactionScope
	secrets.DiscoverText(text)
	safe := secrets.RedactText(text)
	if safe != text || !secrets.Complete() {
		// Never clip raw source first. Only unchanged physical lines can be
		// reused, and only if masking preserved the full line map.
		if secrets.Complete() && strings.HasSuffix(key.path, ".go") && strings.Count(safe, "\n") == strings.Count(text, "\n") {
			lines := strings.Split(safe, "\n")
			masked := map[int]bool{}
			for i, line := range strings.Split(text, "\n") {
				if line != lines[i] {
					lines[i] = "// [REDACTED]"
					masked[i+1] = true
				}
			}
			if functions := sourceFunctions(key.path, text, masked); functions != nil {
				return contextFile{text: strings.Join(lines, "\n"), masked: masked, functions: functions}
			}
		}
		return contextFile{gap: "Source file withheld because it contains a recognizable credential."}
	}
	functions := sourceFunctions(key.path, text, nil)
	// Unterminated literal values may not match the credential scanner.
	if functions == nil && strings.HasSuffix(key.path, ".go") && strings.ContainsAny(text, "`\"") && !validSourceTokens(text) {
		return contextFile{gap: "Cannot establish safe string boundaries in malformed Go source."}
	}
	return contextFile{text: text, functions: functions}
}

func boundedSource(source string, line int) (string, int, int) {
	if source == "" {
		return "", 0, 0
	}
	if line == 0 && len(source) <= maxExcerptBytes {
		return source, 1, strings.Count(strings.TrimSuffix(source, "\n"), "\n") + 1
	}
	if line <= 0 {
		return "", 0, 0
	}
	lines := strings.Split(strings.TrimSuffix(source, "\n"), "\n")
	if line > len(lines) || len(lines[line-1]) > maxExcerptBytes {
		return "", 0, 0
	}
	first := line - excerptRadius
	if first < 1 {
		first = 1
	}
	last := line + excerptRadius
	if last > len(lines) {
		last = len(lines)
	}
	bytes := len(lines[line-1])
	for i := first; i < line; i++ {
		bytes += len(lines[i-1]) + 1
	}
	for bytes > maxExcerptBytes {
		bytes -= len(lines[first-1]) + 1
		first++
	}
	end := line
	for end < last && bytes+1+len(lines[end]) <= maxExcerptBytes {
		bytes += 1 + len(lines[end])
		end++
	}
	return strings.Join(lines[first-1:end], "\n"), first, end
}

func (file contextFile) targetedSource(line int) (string, int, int) {
	for _, fn := range file.functions {
		if fn.first <= line && line <= fn.last {
			text := strings.Join(strings.Split(file.text, "\n")[fn.first-1:fn.last], "\n")
			if len(text) <= maxExcerptBytes {
				return text, fn.first, fn.last
			}
			break
		}
	}
	return boundedSource(file.text, line)
}
