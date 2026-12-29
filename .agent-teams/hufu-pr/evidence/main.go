package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kjelly/hufu/internal/processutil"
	"github.com/kjelly/hufu/internal/tools"
	"github.com/kjelly/hufu/internal/utils"
)

const (
	maxFiles           = 256
	maxEvidenceBytes   = 128 << 10
	maxCheckDetail     = 16 << 10
	maxGitHubBytes     = 2 << 20
	operationReview    = "review"
	operationSummary   = "summarize"
	operationCI        = "triage_ci"
	operationReadiness = "assess_readiness"
)

var (
	reviewModel    = regexp.MustCompile(`^([a-zA-Z0-9][a-zA-Z0-9._-]*)/([a-zA-Z0-9][a-zA-Z0-9._:/@+-]*)$`)
	repositoryName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]{0,38}/[a-zA-Z0-9_.-]{1,100}$`)
	languageTag    = regexp.MustCompile(`^[a-zA-Z]{2,8}(-[A-Za-z0-9]{1,8})*$`)
	gitSHA         = regexp.MustCompile(`^[a-f0-9]{40}$`)
	hunkHeader     = regexp.MustCompile(`^@@ -([0-9]+)(,[0-9]+)? \+([0-9]+)(,[0-9]+)? @@`)
)

type target struct {
	Action           string `json:"action"`
	Repository       string `json:"repository"`
	Number           int    `json:"number"`
	ResponseLanguage string `json:"response_language,omitempty"`
}

func validRepository(repository string) bool {
	_, name, _ := strings.Cut(repository, "/")
	return repositoryName.MatchString(repository) && name != "." && name != ".."
}

func (t target) validate() error {
	if !validRepository(t.Repository) || t.Number < 1 || t.Number > 2147483647 {
		return fmt.Errorf("provide a GitHub PR URL or owner/repo#number")
	}
	if !validResponseLanguage(t.ResponseLanguage) {
		return fmt.Errorf("provide a valid response language tag")
	}
	return validateAction(t.Action)
}

func validResponseLanguage(value string) bool {
	return value == "" || len(value) <= 35 && languageTag.MatchString(value)
}

func validateAction(action string) error {
	switch action {
	case operationReview, operationSummary, operationCI, operationReadiness:
	default:
		return fmt.Errorf("choose one read-only action: review, summarize, triage_ci, or assess_readiness")
	}
	return nil
}

type request struct {
	Type           string          `json:"type"`
	InputName      string          `json:"input_name"`
	ResolverID     string          `json:"resolver_id"`
	CandidateValue json.RawMessage `json:"candidate_value"`
	ExplicitValue  json.RawMessage `json:"explicit_value"`
	InvocationDir  string          `json:"invocation_dir"`
	Preview        bool            `json:"preview"`
	Payload        string          `json:"payload"`
	// ContextInputs holds the resolver's declared context inputs.
	ContextInputs map[string]json.RawMessage `json:"context_inputs"`
}

type resolverResult struct {
	Status     string          `json:"status"`
	Version    string          `json:"resolver_version"`
	Value      json.RawMessage `json:"value,omitempty"`
	Diagnostic string          `json:"diagnostic,omitempty"`
	Choices    []lookupChoice  `json:"choices,omitempty"`
}

type pullRequest struct {
	Number         int           `json:"number"`
	URL            string        `json:"url"`
	BaseSHA        string        `json:"baseRefOid"`
	HeadSHA        string        `json:"headRefOid"`
	ChangedFiles   int           `json:"changedFiles"`
	State          string        `json:"state"`
	Title          string        `json:"title"`
	Body           string        `json:"body"`
	Checks         []githubCheck `json:"statusCheckRollup"`
	Additions      int           `json:"additions"`
	Deletions      int           `json:"deletions"`
	BaseRef        string        `json:"baseRefName"`
	HeadRef        string        `json:"headRefName"`
	MergeState     string        `json:"mergeStateStatus"`
	Mergeable      string        `json:"mergeable"`
	ReviewDecision string        `json:"reviewDecision"`
	Draft          bool          `json:"isDraft"`
}

type githubCheck struct {
	Name       string `json:"name,omitempty"`
	Workflow   string `json:"workflowName,omitempty"`
	Context    string `json:"context,omitempty"`
	Status     string `json:"status,omitempty"`
	Conclusion string `json:"conclusion,omitempty"`
	State      string `json:"state,omitempty"`
	DetailsURL string `json:"detailsUrl,omitempty"`
	TargetURL  string `json:"targetUrl,omitempty"`
}

type changedFile struct {
	Path         string `json:"filename"`
	PreviousPath string `json:"previous_filename,omitempty"`
	Status       string `json:"status"`
	Additions    int    `json:"additions"`
	Deletions    int    `json:"deletions"`
	Patch        string `json:"patch,omitempty"`
	// PatchGap is the evidence gap kind that left a frozen file without a patch.
	PatchGap string `json:"patch_gap,omitempty"`
}

type evidenceGap struct {
	Kind   string `json:"kind"`
	Counts []int  `json:"counts,omitempty"`
}

type readinessSignals struct {
	State           string `json:"state"`
	Draft           bool   `json:"draft"`
	Mergeable       string `json:"mergeable"`
	MergeState      string `json:"merge_state"`
	ReviewDecision  string `json:"review_decision"`
	Unresolved      int    `json:"unresolved_threads"`
	ThreadsComplete bool   `json:"thread_coverage_complete"`
}

type prScope struct {
	EvidenceParts         int               `json:"evidence_parts"`
	Requested             target            `json:"requested"`
	RequestedHash         string            `json:"requested_input_hash"`
	ReviewModels          []string          `json:"review_models"`
	ReviewModelsHash      string            `json:"review_models_input_hash"`
	PublishReview         bool              `json:"publish_review"`
	PublishHash           string            `json:"publish_review_input_hash"`
	Satisfied             bool              `json:"satisfied"`
	URL                   string            `json:"url"`
	BaseSHA               string            `json:"base_sha"`
	HeadSHA               string            `json:"head_sha"`
	ChangedFiles          int               `json:"changed_files"`
	UnavailableFiles      []string          `json:"unavailable_files"`
	Checks                checkCounts       `json:"checks"`
	Gaps                  []string          `json:"evidence_gaps"`
	GapFacts              []evidenceGap     `json:"evidence_gap_facts"`
	Readiness             string            `json:"readiness"`
	ReadinessSignals      *readinessSignals `json:"readiness_signals,omitempty"`
	RequestedLanguage     string            `json:"requested_language"`
	RequestedLanguageHash string            `json:"requested_language_input_hash"`
	ResponseLanguage      string            `json:"response_language"`
}

func addEvidenceGap(scope *prScope, kind, detail string, counts ...int) {
	scope.Gaps = append(scope.Gaps, detail)
	scope.GapFacts = append(scope.GapFacts, evidenceGap{Kind: kind, Counts: counts})
}

type checkCounts struct {
	Passed  int `json:"passed"`
	Failed  int `json:"failed"`
	Pending int `json:"pending"`
	Other   int `json:"other"`
}

func countChecks(checks []githubCheck) checkCounts {
	var counts checkCounts
	for _, check := range checks {
		switch checkResult(check) {
		case "passed":
			counts.Passed++
		case "failed":
			counts.Failed++
		case "pending":
			counts.Pending++
		default:
			counts.Other++
		}
	}
	return counts
}

func checkResult(check githubCheck) string {
	switch strings.ToUpper(check.Conclusion + check.State) {
	case "SUCCESS", "SKIPPED", "NEUTRAL":
		return "passed"
	case "FAILURE", "ERROR", "TIMED_OUT", "ACTION_REQUIRED", "STARTUP_FAILURE", "CANCELLED":
		return "failed"
	case "PENDING", "EXPECTED":
		return "pending"
	}
	if check.Status != "" && check.Status != "COMPLETED" {
		return "pending"
	}
	return "other"
}

type artifact struct {
	ID          string `json:"id"`
	Path        string `json:"path"`
	Kind        string `json:"kind"`
	Description string `json:"description"`
	SHA256      string `json:"sha256"`
	Bytes       int    `json:"bytes"`
}

type result struct {
	Outputs   map[string]any `json:"outputs"`
	Artifacts []artifact     `json:"artifacts"`
}

// Run is the entry point of the team-owned trusted Go adapter.
func Run(ctx context.Context, in io.Reader, out io.Writer) error {
	raw, err := io.ReadAll(io.LimitReader(in, (512<<10)+1))
	if err != nil || len(raw) > 512<<10 {
		return fmt.Errorf("PR adapter request is unreadable or exceeds 512 KiB")
	}
	var req request
	if err := json.Unmarshal(raw, &req); err != nil {
		return fmt.Errorf("invalid PR adapter request")
	}
	if req.Type == "resolve_run_input" {
		return json.NewEncoder(out).Encode(resolve(ctx, req, runGitHub))
	}
	workspace := os.Getenv("HUFU_WORKSPACE")
	if !filepath.IsAbs(workspace) {
		return fmt.Errorf("PR action requires its invocation workspace")
	}
	if findingContract(req.Type) != "" {
		accepted, err := runFindingAction(ctx, req.Type, req.Payload, workspace, os.Getenv("HUFU_TASK_ID"))
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(accepted)
	}
	var payload struct {
		Target           target   `json:"target"`
		ReviewModels     []string `json:"review_models"`
		ResponseLanguage string   `json:"response_language"`
		Publish          bool     `json:"publish"`
	}
	if err := json.Unmarshal([]byte(req.Payload), &payload); err != nil {
		return fmt.Errorf("invalid PR action payload")
	}
	if err := payload.Target.validate(); err != nil {
		return err
	}
	if payload.Publish && payload.Target.Action != operationReview {
		return fmt.Errorf("pr.publish-review requires the review action")
	}
	var accepted result
	switch req.Type {
	case "fetch_github_pr":
		accepted, err = fetchPR(ctx, payload.Target, workspace, runGitHub, payload.ReviewModels, payload.ResponseLanguage, payload.Publish)
	case "publish_github_pr_review":
		accepted, err = publishReviewAction(ctx, payload.Target, payload.Publish, workspace, os.Getenv("HUFU_TASK_ID"), readPublicationSources, runGitHubInput)
	case "verify_pr_publication":
		accepted, err = verifyPublicationAction(ctx, payload.Target, payload.Publish, workspace, readPublicationSources, runGitHub)
	default:
		return fmt.Errorf("unsupported PR adapter action")
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(accepted)
}

type githubCommand func(context.Context, string, []string) ([]byte, error)

func fetchPR(ctx context.Context, pr target, workspace string, run githubCommand, requestedModels []string, responseLanguage string, publish bool) (result, error) {
	if !validResponseLanguage(responseLanguage) {
		return result{}, fmt.Errorf("provide a valid response language tag")
	}
	models, err := reviewModelTargets(pr.Action, requestedModels)
	if err != nil {
		return result{}, err
	}
	before, err := readPR(ctx, pr, workspace, run)
	if err != nil {
		return result{}, err
	}
	scope := newScope(pr, before)
	scope.PublishReview = publish
	scope.PublishHash = canonicalBoolHash(publish)
	if responseLanguage == "" {
		responseLanguage = "en"
	}
	languageHash := sha256.Sum256(fmt.Appendf(nil, "%q", responseLanguage))
	scope.RequestedLanguage = responseLanguage
	scope.RequestedLanguageHash = "sha256:" + hex.EncodeToString(languageHash[:])
	scope.ResponseLanguage = pr.ResponseLanguage
	if scope.ResponseLanguage == "" {
		scope.ResponseLanguage = responseLanguage
	}
	if len(requestedModels) > 0 {
		raw, err := json.Marshal(requestedModels)
		if err != nil {
			return result{}, err
		}
		hash := sha256.Sum256(raw)
		scope.ReviewModels = requestedModels
		scope.ReviewModelsHash = "sha256:" + hex.EncodeToString(hash[:])
	}
	var header []byte
	var section string
	var files []reviewFile
	var changes []changedFile
	switch pr.Action {
	case operationReview:
		header, files, changes, err = collectDiff(ctx, workspace, &scope, before, run)
	case operationSummary:
		section = summarizeInput(before, &scope)
	case operationCI:
		section, err = collectCI(ctx, workspace, before, &scope, run)
	case operationReadiness:
		section, err = collectReadiness(ctx, workspace, before, &scope, run)
	default:
		return result{}, fmt.Errorf("unsupported PR action")
	}
	if err != nil {
		return result{}, err
	}
	// Summary metadata is one observation. The other operations use multiple
	// requests and need to detect a revision change before publishing them.
	if pr.Action != operationSummary {
		after, err := readPR(ctx, pr, workspace, run)
		if err != nil {
			return result{}, err
		}
		if before.HeadSHA != after.HeadSHA || before.BaseSHA != after.BaseSHA || before.ChangedFiles != after.ChangedFiles {
			return result{}, fmt.Errorf("PR base or head changed during evidence collection; start a new run")
		}
	}
	if pr.Action == operationReview {
		return writeReviewEvidence(workspace, scope, string(header), files, changes, models)
	}
	header, err = evidenceHeader(&scope, before, utils.RedactSecrets)
	if err != nil {
		return result{}, err
	}
	return writeEvidence(workspace, scope, []string{string(header) + section}, models, nil)
}

func collectDiff(ctx context.Context, workspace string, scope *prScope, metadata pullRequest, run githubCommand) ([]byte, []reviewFile, []changedFile, error) {
	if scope.ChangedFiles > maxFiles {
		return nil, nil, nil, fmt.Errorf("PR has %d changed files; the review limit is %d", scope.ChangedFiles, maxFiles)
	}
	pr := scope.Requested
	endpoint := fmt.Sprintf("repos/%s/pulls/%d/files?per_page=100", pr.Repository, pr.Number)
	raw, err := run(ctx, workspace, []string{"api", "--hostname", "github.com", "--method", "GET", "--paginate", "--slurp", endpoint})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read PR changed files: %w", err)
	}
	var pages [][]changedFile
	if err := json.Unmarshal(raw, &pages); err != nil || len(pages) == 0 {
		return nil, nil, nil, fmt.Errorf("GitHub returned invalid PR file pages")
	}
	return prepareReviewEvidence(scope, metadata, pages)
}

func readPR(ctx context.Context, pr target, workspace string, run githubCommand) (pullRequest, error) {
	fields := "number,url,baseRefOid,headRefOid,changedFiles,state,title"
	switch pr.Action {
	case operationReview:
		fields += ",body,statusCheckRollup"
	case operationSummary:
		fields += ",body,additions,deletions,baseRefName,headRefName"
	case operationCI:
		fields += ",statusCheckRollup"
	case operationReadiness:
		fields += ",statusCheckRollup,isDraft,mergeStateStatus,mergeable,reviewDecision"
	}
	return readPRFields(ctx, pr, workspace, run, fields)
}

func readPRFields(ctx context.Context, pr target, workspace string, run githubCommand, fields string) (pullRequest, error) {
	raw, err := run(ctx, workspace, []string{
		"pr", "view", strconv.Itoa(pr.Number), "--repo", "github.com/" + pr.Repository, "--json", fields,
	})
	if err != nil {
		return pullRequest{}, fmt.Errorf("GitHub PR metadata is unavailable: %w", err)
	}
	var observed pullRequest
	if err := json.Unmarshal(raw, &observed); err != nil || observed.Number != pr.Number ||
		!gitSHA.MatchString(observed.BaseSHA) || !gitSHA.MatchString(observed.HeadSHA) ||
		!strings.EqualFold(observed.URL, fmt.Sprintf("https://github.com/%s/pull/%d", pr.Repository, pr.Number)) {
		return pullRequest{}, fmt.Errorf("GitHub returned unexpected metadata for PR #%d", pr.Number)
	}
	return observed, nil
}

func newScope(pr target, observed pullRequest) prScope {
	// Sorted object keys match Hufu's canonical JSON for this integer and ASCII slug.
	input := fmt.Appendf(nil, `{"action":%q,"number":%d,"repository":%q}`, pr.Action, pr.Number, pr.Repository)
	if pr.ResponseLanguage != "" {
		input = fmt.Appendf(input[:len(input)-1], `,"response_language":%q}`, pr.ResponseLanguage)
	}
	digest := sha256.Sum256(input)
	modelsDigest := sha256.Sum256([]byte("[]"))
	return prScope{
		Requested: pr, URL: observed.URL, BaseSHA: observed.BaseSHA, HeadSHA: observed.HeadSHA,
		ChangedFiles: observed.ChangedFiles, UnavailableFiles: []string{}, Checks: countChecks(observed.Checks),
		RequestedHash: "sha256:" + hex.EncodeToString(digest[:]), Satisfied: true,
		ReviewModels: []string{}, ReviewModelsHash: "sha256:" + hex.EncodeToString(modelsDigest[:]),
		PublishHash: canonicalBoolHash(false),
		Gaps:        []string{}, GapFacts: []evidenceGap{}, Readiness: "not_assessed",
	}
}

// canonicalBoolHash is the run-input hash of a boolean's canonical JSON.
func canonicalBoolHash(value bool) string {
	digest := sha256.Sum256([]byte(strconv.FormatBool(value)))
	return "sha256:" + hex.EncodeToString(digest[:])
}

func renderDiff(scope *prScope, pages [][]changedFile, budget int, redact, redactPatch func(string) string) ([]reviewFile, []changedFile, error) {
	type entry struct {
		file   changedFile
		path   string
		header string
	}
	seen := make(map[string]bool)
	var entries []entry
	remaining := budget - len(reviewDiffHeading)
	for _, page := range pages {
		for _, file := range page {
			path := redact(file.Path)
			switch {
			case file.Path == "":
				return nil, nil, fmt.Errorf("GitHub returned a PR file without a path")
			case seen[file.Path]:
				return nil, nil, fmt.Errorf("GitHub returned a duplicate PR file path %q", path)
			case len(seen) == maxFiles:
				return nil, nil, fmt.Errorf("GitHub returned more than the %d allowed PR files", maxFiles)
			}
			seen[file.Path] = true
			header := fmt.Sprintf("\nFile %q (%s, +%d/-%d)\n", path, redact(file.Status), file.Additions, file.Deletions)
			if file.PreviousPath != "" {
				header += fmt.Sprintf("Previous path %q\n", redact(file.PreviousPath))
			}
			entries = append(entries, entry{file: file, path: path, header: header})
			// Every file keeps its inventory entry and a patch or omission marker.
			remaining -= len(header) + len(missingPatch)
		}
	}
	if len(seen) != scope.ChangedFiles {
		return nil, nil, fmt.Errorf("GitHub reported %d changed files but delivered %d", scope.ChangedFiles, len(seen))
	}
	if remaining < 0 {
		return nil, nil, fmt.Errorf("PR file inventory exceeds the evidence publication budget")
	}
	files := make([]reviewFile, 0, len(entries))
	changes := make([]changedFile, 0, len(entries))
	githubGaps, budgetGaps, redactionGaps, redactedPatches := 0, 0, 0, 0
	for _, entry := range entries {
		redacted := entry.file
		redacted.Patch = redactPatch(redacted.Patch)
		patchCost := len(redacted.Patch) + 1 - len(missingPatch)
		var patchGap string
		switch {
		case !completePatch(entry.file):
			githubGaps++
			patchGap = gapGitHubPatch
		case redacted.Patch != entry.file.Patch && !completePatch(redacted):
			redactionGaps++
			patchGap = gapPatchRedaction
		case patchCost > remaining:
			budgetGaps++
			patchGap = gapPatchBudget
		default:
			if redacted.Patch != entry.file.Patch {
				redactedPatches++
			}
			patch := strings.TrimSuffix(redacted.Patch, "\n") + "\n"
			files = append(files, reviewFile{entry.path, entry.header, patch})
			changes = append(changes, changedFile{
				Path: entry.path, PreviousPath: redact(entry.file.PreviousPath),
				Status: redact(entry.file.Status), Patch: patch,
			})
			remaining -= patchCost
			continue
		}
		files = append(files, reviewFile{entry.path, entry.header, missingPatch})
		// The frozen change keeps why this file has no patch for line checks.
		changes = append(changes, changedFile{
			Path: entry.path, PreviousPath: redact(entry.file.PreviousPath),
			Status: redact(entry.file.Status), PatchGap: patchGap,
		})
		scope.UnavailableFiles = append(scope.UnavailableFiles, entry.path)
	}
	if githubGaps > 0 {
		addEvidenceGap(scope, gapGitHubPatch, fmt.Sprintf("GitHub omitted or truncated %d file patches. The affected paths are listed in unavailable_files.", githubGaps), githubGaps)
	}
	if budgetGaps > 0 {
		addEvidenceGap(scope, gapPatchBudget, fmt.Sprintf("%d complete file patches exceeded the review evidence budget. The affected paths are listed in unavailable_files.", budgetGaps), budgetGaps)
	}
	if redactionGaps > 0 || redactedPatches > 0 {
		addEvidenceGap(scope, gapPatchRedaction, fmt.Sprintf("Recognizable credentials were masked in %d patches. Redaction invalidated the line ranges of %d patches, which are listed in unavailable_files.", redactedPatches, redactionGaps), redactedPatches, redactionGaps)
	}
	return files, changes, nil
}

func completePatch(file changedFile) bool {
	if !strings.HasPrefix(file.Patch, "@@ ") {
		return false
	}
	added, deleted := 0, 0
	oldLeft, newLeft := 0, 0
	for _, line := range strings.Split(strings.TrimSuffix(file.Patch, "\n"), "\n") {
		switch {
		case strings.HasPrefix(line, "@@ "):
			match := hunkHeader.FindStringSubmatch(line)
			if len(match) != 5 || oldLeft != 0 || newLeft != 0 {
				return false
			}
			oldLeft, newLeft = hunkCount(match[2]), hunkCount(match[4])
		case strings.HasPrefix(line, "+"):
			added++
			newLeft--
		case strings.HasPrefix(line, "-"):
			deleted++
			oldLeft--
		case strings.HasPrefix(line, " "):
			oldLeft--
			newLeft--
		case line == `\ No newline at end of file`:
		default:
			return false
		}
		if oldLeft < 0 || newLeft < 0 {
			return false
		}
	}
	return oldLeft == 0 && newLeft == 0 && added == file.Additions && deleted == file.Deletions
}

func hunkCount(suffix string) int {
	if suffix == "" {
		return 1
	}
	count, err := strconv.Atoi(suffix[1:])
	if err != nil {
		return -1
	}
	return count
}

func evidenceHeader(scope *prScope, observed pullRequest, redact func(string) string) ([]byte, error) {
	data := []byte(evidenceIdentity(*scope))
	title := redact(observed.Title)
	if scope.Requested.Action == operationReview {
		data = appendReviewMetadata(data, "State", redact(observed.State))
		data = appendReviewMetadata(data, "Title", title)
		data = append(data, '\n')
		data = appendReviewMetadata(data, "Description", limitDescription(redact(observed.Body), scope))
	} else {
		data = fmt.Appendf(data, "State: %s\nTitle: %q\n\n", observed.State, title)
	}
	if scope.Requested.Action != operationSummary {
		checks, err := json.Marshal(observed.Checks)
		if err != nil {
			return nil, err
		}
		if scope.Requested.Action == operationReview {
			checks = []byte(redact(string(checks)))
		}
		if len(checks) > maxCheckDetail {
			data = fmt.Appendf(data, "Recorded GitHub checks: %d passed, %d failed, %d pending, %d other\n\n",
				scope.Checks.Passed, scope.Checks.Failed, scope.Checks.Pending, scope.Checks.Other)
			addEvidenceGap(scope, "check_budget", "GitHub check details exceed the evidence budget. The report includes counts from the full response.")
		} else {
			data = fmt.Appendf(data, "Recorded GitHub checks: %s\n\n", checks)
		}
	}
	return data, nil
}

func reviewModelTargets(action string, models []string) ([]string, error) {
	if len(models) == 0 {
		return nil, nil
	}
	if action != operationReview || len(models) != 2 {
		return nil, fmt.Errorf("pr.review-models requires exactly two models and the review action")
	}
	targets := make([]string, 0, 2)
	identities := make([]string, 0, 2)
	for _, model := range models {
		selector := canonicalReviewModel(model)
		if selector == "" {
			return nil, fmt.Errorf("pr.review-models requires backend-qualified model selectors")
		}
		backend, modelID, _ := strings.Cut(selector, "/")
		identity, err := reviewModelIdentity(backend, modelID)
		if err != nil {
			return nil, fmt.Errorf("pr.review-models: %w", err)
		}
		targets = append(targets, selector)
		identities = append(identities, identity)
	}
	if identities[0] == identities[1] {
		return nil, fmt.Errorf("pr.review-models requires two distinct models: %q and %q both resolve to %s",
			models[0], models[1], identities[1])
	}
	return targets, nil
}

func canonicalReviewModel(model string) string {
	parts := reviewModel.FindStringSubmatch(model)
	if parts == nil || len(model) > 160 {
		return ""
	}
	backend := strings.ToLower(parts[1])
	if backend == "local" {
		backend = "ollama"
	}
	return backend + "/" + parts[2]
}

func evidenceIdentity(scope prScope) string {
	return fmt.Sprintf("GitHub PR %s at %s (base %s)\nAction: %s\nResponse language: %s\n", scope.URL, scope.HeadSHA, scope.BaseSHA, scope.Requested.Action, scope.ResponseLanguage)
}

// evidenceGapNotes renders the evidence gaps once per part. A review in another
// language also names the exact gap_labels keys the runtime will accept, so the
// reviewer does not derive them from the English descriptions or borrow a
// limitation kind such as missing_context.
func evidenceGapNotes(scope prScope) string {
	var notes strings.Builder
	if len(scope.Gaps) > 0 {
		notes.WriteString("\nEvidence gaps:\n- " + strings.Join(scope.Gaps, "\n- ") + "\n")
	}
	if effectiveResponseLanguage(scope) != "en" {
		if kinds := gapLabelKinds(scope.GapFacts); len(kinds) > 0 {
			notes.WriteString("gap_labels keys (one entry per key, no other keys): " + strings.Join(kinds, ", ") + "\n")
		} else {
			notes.WriteString("\ngap_labels keys: none. Omit gap_labels.\n")
		}
	}
	return notes.String()
}

// gapLabelKinds lists each distinct gap kind once, in first-seen order.
func gapLabelKinds(facts []evidenceGap) []string {
	var kinds []string
	seen := make(map[string]bool, len(facts))
	for _, fact := range facts {
		if !seen[fact.Kind] {
			seen[fact.Kind] = true
			kinds = append(kinds, fact.Kind)
		}
	}
	return kinds
}

func writeEvidence(workspace string, scope prScope, parts []string, models []string, changes []changedFile) (result, error) {
	if len(models) == 0 {
		models = []string{""}
	}
	scope.EvidenceParts = len(parts)
	limit := maxEvidenceBytes
	if scope.Requested.Action == operationReview {
		limit = maxReviewPartBytes
	}
	masked := false
	for index, part := range parts {
		if scope.Requested.Action != operationReview {
			redacted := utils.RedactSecrets(part)
			masked = masked || redacted != part
			parts[index] = redacted
		}
	}
	if masked {
		addEvidenceGap(&scope, "evidence_redaction", "Recognizable credentials were masked before publication.")
	}
	gapNotes := evidenceGapNotes(scope)
	for index, part := range parts {
		if len(part)+len(gapNotes) > limit {
			return result{}, fmt.Errorf("PR evidence part exceeds the %d-byte publication limit", limit)
		}
		parts[index] = part + gapNotes
	}
	artifacts := make([]artifact, 0, len(parts)+2)
	items := make([]map[string]any, 0, len(parts)*len(models))
	for index, part := range parts {
		path := "github-pr-evidence.txt"
		key := fmt.Sprintf("%s#%d", scope.Requested.Repository, scope.Requested.Number)
		if len(parts) > 1 {
			path = fmt.Sprintf("github-pr-evidence-%02d.txt", index+1)
			key = fmt.Sprintf("%s/part-%d", key, index+1)
		}
		evidence, err := writeArtifact(workspace, path, "github_pr_evidence", "GitHub PR task evidence", []byte(part))
		if err != nil {
			return result{}, fmt.Errorf("write PR evidence: %w", err)
		}
		artifacts = append(artifacts, evidence)
		coverage := tools.ArtifactReadCoverage{
			ArtifactID: evidence.ID, SHA256: evidence.SHA256, ByteSize: int64(evidence.Bytes),
			Ranges: []tools.ArtifactByteRange{{Start: 0, End: int64(evidence.Bytes)}},
		}
		for modelIndex, model := range models {
			modelKey := key
			if model != "" {
				modelKey = fmt.Sprintf("%s/model-%d", key, modelIndex+1)
			}
			items = append(items, map[string]any{
				"key": modelKey,
				"bindings": map[string]string{
					"pr_url": scope.URL, "pr_action": scope.Requested.Action, "review_model": model,
					"evidence_part": evidencePartBinding(index+1, len(parts)),
				},
				"inputs":         []artifact{evidence},
				"required_reads": []tools.ArtifactReadCoverage{coverage},
			})
		}
	}
	manifest, err := json.Marshal(map[string]any{"schema_version": 2, "items": items})
	if err != nil {
		return result{}, err
	}
	workset, err := writeArtifact(workspace, "github-pr-workset.json", "workset_manifest", "GitHub PR workset", manifest)
	if err != nil {
		return result{}, fmt.Errorf("write PR review workset: %w", err)
	}
	output := result{Outputs: map[string]any{"scope": scope}, Artifacts: append(artifacts, workset)}
	if scope.Requested.Action == operationReview {
		ref, err := writeFrozenChanges(workspace, scope, changes)
		if err != nil {
			return result{}, err
		}
		output.Outputs["frozen_changes"] = ref
		output.Artifacts = append(output.Artifacts, ref)
	}
	return output, nil
}

func writeArtifact(workspace, path, kind, description string, data []byte) (artifact, error) {
	if err := os.WriteFile(filepath.Join(workspace, path), data, 0o600); err != nil {
		return artifact{}, err
	}
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	return artifact{ID: "sha256-" + digest, Path: path, Kind: kind, Description: description, SHA256: digest, Bytes: len(data)}, nil
}

type boundedOutput struct {
	data bytes.Buffer
}

func (b *boundedOutput) Write(p []byte) (int, error) {
	if len(p) > maxGitHubBytes-b.data.Len() {
		return 0, fmt.Errorf("GitHub response exceeds %d bytes", maxGitHubBytes)
	}
	return b.data.Write(p)
}

func runGitHub(ctx context.Context, workspace string, args []string) ([]byte, error) {
	return runGitHubInput(ctx, workspace, args, nil)
}

func runGitHubInput(ctx context.Context, workspace string, args []string, stdin io.Reader) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "gh", args...)
	cmd.Dir = workspace
	cmd.Env = append(os.Environ(), "GH_PROMPT_DISABLED=1")
	cmd.Stdin = stdin
	var stdout boundedOutput
	cmd.Stdout = &stdout
	var logs jobLog
	logRequest := strings.HasSuffix(args[len(args)-1], "/logs")
	if logRequest {
		cmd.Stdout = &logs
	}
	var diagnostics statusOutput
	cmd.Stderr = &diagnostics
	if err := processutil.RunContextCommand(cmd, 500*time.Millisecond); err != nil {
		err = fmt.Errorf("GitHub CLI request failed; verify gh installation, GitHub authentication and PR access: %w", err)
		// A status line from --include is exact. The diagnostics cover requests without it.
		status := responseStatus(stdout.data.Bytes())
		if status == 0 {
			status = diagnostics.httpStatus()
		}
		return nil, githubRequestError(err, status)
	}
	if logRequest {
		return logs.excerpt(), nil
	}
	return stdout.data.Bytes(), nil
}
