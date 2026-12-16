package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net/url"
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
	maxExcerptBytes           = 2400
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
	ArtifactID string `json:"artifact_id"`
	Complete   bool   `json:"complete"`
}

type findingContext struct {
	Round int `json:"round,omitempty"`

	Candidate         reviewCandidate `json:"candidate"`
	PRURL             string          `json:"pr_url"`
	HeadSHA           string          `json:"head_sha"`
	BaseSHA           string          `json:"base_sha"`
	ComparisonBaseSHA string          `json:"comparison_base_sha,omitempty"`
	Change            findingChange   `json:"change"`
	Excerpts          []sourceExcerpt `json:"excerpts"`
}

type sourceExcerpt struct {
	Location codeLocation `json:"location"`
	SHA      string       `json:"sha,omitempty"`
	First    int          `json:"first_line,omitempty"`
	Last     int          `json:"last_line,omitempty"`
	Text     string       `json:"text,omitempty"`
	Gap      string       `json:"gap,omitempty"`
}

type contextFileKey struct {
	path string
	sha  string
}

type contextFile struct {
	text string
	gap  string
}

type contextReader struct {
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
		rank := candidateSeverityRank(candidate.Item.Severity)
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
	verifier string, run githubCommand, budget lookupBudget) (result, error) {
	output := result{Outputs: map[string]any{"finding_count": len(candidates)}}
	if len(candidates) == 0 {
		return output, nil
	}
	selected, omitted := selectVerificationCandidates(candidates)
	reader := contextReader{scope: scope, workspace: workspace, run: run, files: make(map[contextFileKey]contextFile), changes: changes}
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
			evidence, complete, err := reader.writeCandidate(ctx, selected[i], i+1)
			if err != nil {
				return result{}, err
			}
			inputs = append(inputs, evidence)
			reads = append(reads, tools.ArtifactReadCoverage{
				ArtifactID: evidence.ID, SHA256: evidence.SHA256, ByteSize: int64(evidence.Bytes),
				Ranges: []tools.ArtifactByteRange{{Start: 0, End: int64(evidence.Bytes)}},
			})
			batch[selected[i].ID] = plannedFinding{ArtifactID: evidence.ID, Complete: complete}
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

func (reader *contextReader) writeCandidate(ctx context.Context, candidate reviewCandidate, number int) (artifact, bool, error) {
	anchor := codeLocation{Path: candidate.Item.Path, Side: candidate.Item.Side, Line: candidate.Item.Line}
	if anchor.Side == "" {
		anchor.Side = "new"
	}
	source := findingContext{Candidate: candidate, PRURL: reader.scope.URL, HeadSHA: reader.scope.HeadSHA, BaseSHA: reader.scope.BaseSHA}
	locations := append([]codeLocation{anchor}, candidate.Item.Context...)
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
			return artifact{}, false, err
		}
		complete = complete && excerpt.Gap == ""
		source.Excerpts = append(source.Excerpts, excerpt)
	}
	source.ComparisonBaseSHA = reader.comparisonBaseSHA
	if source.Round == 0 {
		source.Change = relevantChange(reader.changes, source.Excerpts[0])
	}
	complete = complete && source.Change.Gap == ""
	data, err := json.Marshal(source)
	if err != nil {
		return artifact{}, false, err
	}
	evidence, err := writeArtifact(reader.workspace, fmt.Sprintf("finding-context-%d.json", number),
		"github_pr_finding_context", fmt.Sprintf("Targeted context for candidate %s", candidate.ID), data)
	return evidence, complete, err
}

func (reader *contextReader) excerpt(ctx context.Context, location codeLocation) sourceExcerpt {
	excerpt := sourceExcerpt{Location: location}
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
			return excerpt
		}
	default:
		excerpt.Gap = "Invalid snapshot side."
		return excerpt
	}
	if !fs.ValidPath(location.Path) || location.Path == "." || len(location.Path) > 1024 ||
		strings.Contains(location.Path, "\\") || strings.ContainsFunc(location.Path, unicode.IsControl) {
		excerpt.Gap = "Invalid repository-relative source path."
		return excerpt
	}
	key := contextFileKey{path: location.Path, sha: excerpt.SHA}
	file, cached := reader.files[key]
	if !cached {
		if reader.priorFiles+len(reader.files) >= maxContextFiles {
			excerpt.Gap = "Targeted source request budget exhausted."
			return excerpt
		}
		var retry bool
		file, retry = reader.getFile(ctx, key)
		// A later candidate may retry a file that the shared budget cut short.
		if !retry {
			reader.files[key] = file
		}
	}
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
	}
	excerpt.Text, excerpt.First, excerpt.Last = targetedSource(location.Path, file.text, line)
	if excerpt.First <= 0 || excerpt.Last < excerpt.First {
		excerpt.Gap = "Source is empty or the requested line or file-wide excerpt is unavailable within the byte limit."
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
	if utils.RedactSecrets(text) != text {
		return contextFile{gap: "Source file withheld because it contains a recognizable credential."}
	}
	return contextFile{text: text}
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

// Resolve physical line numbers even in files with //line directives.
// Never drop the anchor to fit a large declaration into an excerpt.
func targetedSource(path, source string, line int) (string, int, int) {
	if line > 0 && strings.HasSuffix(path, ".go") {
		set := token.NewFileSet()
		file, err := parser.ParseFile(set, path, source, parser.SkipObjectResolution)
		if err == nil {
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok {
					continue
				}
				first := set.PositionFor(fn.Pos(), false).Line
				last := set.PositionFor(fn.End(), false).Line
				if first <= line && line <= last {
					lines := strings.Split(source, "\n")
					text := strings.Join(lines[first-1:last], "\n")
					if len(text) <= maxExcerptBytes {
						return text, first, last
					}
					break
				}
			}
		}
	}
	return boundedSource(source, line)
}
