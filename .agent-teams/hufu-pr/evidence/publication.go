package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/kjelly/hufu/internal/actionstate"
	"github.com/kjelly/hufu/internal/utils"
)

type publication struct {
	Published bool   `json:"published"`
	Kind      string `json:"kind,omitempty"`
	URL       string `json:"url,omitempty"`
}

type reviewReport struct {
	Scope    prScope `json:"scope"`
	Status   string  `json:"report_status"`
	Report   string  `json:"report"`
	Findings []struct {
		Path     string      `json:"path"`
		Line     json.Number `json:"line"`
		Side     string      `json:"side"`
		Severity string      `json:"severity"`
		Summary  string      `json:"summary"`
		Detail   string      `json:"detail"`
		Evidence []string    `json:"evidence"`
	} `json:"findings"`
	Limitations []string `json:"limitations"`
}

type reviewCompletion struct {
	Passed bool   `json:"passed"`
	Report string `json:"report"`
}

type publicationSource struct {
	ContractID      string `json:"contract_id"`
	VerifiedOutputs bool   `json:"verified_outputs"`
	VerifiedResult  bool   `json:"verified_result"`
	Workset         *struct {
		ID       string            `json:"workset_id"`
		Bindings map[string]string `json:"bindings"`
	} `json:"workset_binding"`
	Result struct {
		Outputs struct {
			Scope            prScope           `json:"scope"`
			Publication      *publication      `json:"publication"`
			ReviewCompletion *reviewCompletion `json:"review_completion"`
		} `json:"runtime_outputs"`
		Payload struct {
			Contract struct {
				ID string `json:"id"`
			} `json:"contract"`
			Value json.RawMessage `json:"value"`
		} `json:"structured_payload"`
	} `json:"typed_result"`
}

func readPublicationSources(ctx context.Context) ([]publicationSource, error) {
	raw, err := actionstate.ActionSources(ctx)
	if err != nil {
		return nil, fmt.Errorf("read verified PR review sources: %w", err)
	}
	var view struct {
		Version int                 `json:"version"`
		Tasks   []publicationSource `json:"tasks"`
	}
	if err := json.Unmarshal(raw, &view); err != nil || view.Version != 1 {
		return nil, fmt.Errorf("invalid PR review source view")
	}
	return view.Tasks, nil
}

func verifiedPublicationSource(sources []publicationSource, contract string) (publicationSource, error) {
	var selected *publicationSource
	for i := range sources {
		source := &sources[i]
		if source.ContractID != contract {
			continue
		}
		if selected != nil || !source.VerifiedOutputs {
			return publicationSource{}, fmt.Errorf("expected one verified %s source", contract)
		}
		selected = source
	}
	if selected == nil {
		return publicationSource{}, fmt.Errorf("missing verified %s source", contract)
	}
	return *selected, nil
}

type reviewPass struct {
	part  string
	model string
}

func verifiedReviewReports(pr target, sources []publicationSource) (prScope, []reviewPass, map[reviewPass]reviewReport, error) {
	source, err := verifiedPublicationSource(sources, "fetch-pr")
	if err != nil {
		return prScope{}, nil, nil, err
	}
	scope := source.Result.Outputs.Scope
	if !scope.PublishReview {
		return prScope{}, nil, nil, fmt.Errorf("the verified PR evidence was not collected for publication")
	}
	if !scope.Satisfied || scope.Requested != pr || !gitSHA.MatchString(scope.HeadSHA) || !gitSHA.MatchString(scope.BaseSHA) ||
		!strings.EqualFold(scope.URL, fmt.Sprintf("https://github.com/%s/pull/%d", pr.Repository, pr.Number)) {
		return prScope{}, nil, nil, fmt.Errorf("verified evidence does not match the requested PR")
	}
	models, err := reviewModelTargets(pr.Action, scope.ReviewModels)
	if err != nil {
		return prScope{}, nil, nil, err
	}
	if len(models) == 0 {
		models = []string{""}
	}
	if scope.EvidenceParts < 1 || scope.EvidenceParts > maxReviewParts {
		return prScope{}, nil, nil, fmt.Errorf("publication requires a valid evidence part count")
	}
	var passes []reviewPass
	for part := 1; part <= scope.EvidenceParts; part++ {
		for _, model := range models {
			passes = append(passes, reviewPass{part: evidencePartBinding(part, scope.EvidenceParts), model: model})
		}
	}
	reports := make(map[reviewPass]reviewReport, len(passes))
	worksetID := ""
	for _, source := range sources {
		if source.ContractID != "analyze-pr" {
			continue
		}
		payload := source.Result.Payload
		var report reviewReport
		if len(payload.Value) == 0 || json.Unmarshal(payload.Value, &report) != nil {
			return prScope{}, nil, nil, fmt.Errorf("publication requires verified reports for the same PR snapshot")
		}
		delivered := report.Status == "delivered" || (payload.Contract.ID == "schemas/pr-report-v2.json" && report.Status == "")
		if !source.VerifiedResult || source.Workset == nil || source.Workset.ID == "" ||
			(worksetID != "" && source.Workset.ID != worksetID) || !delivered || strings.TrimSpace(report.Report) == "" ||
			report.Scope.RequestedHash != scope.RequestedHash || report.Scope.ReviewModelsHash != scope.ReviewModelsHash ||
			report.Scope.PublishHash != scope.PublishHash || report.Scope.RequestedLanguageHash != scope.RequestedLanguageHash ||
			report.Scope.ResponseLanguage != scope.ResponseLanguage || report.Scope.EvidenceParts != scope.EvidenceParts ||
			report.Scope.URL != scope.URL || report.Scope.BaseSHA != scope.BaseSHA || report.Scope.HeadSHA != scope.HeadSHA {
			return prScope{}, nil, nil, fmt.Errorf("publication requires verified reports for the same PR snapshot")
		}
		worksetID = source.Workset.ID
		pass := reviewPass{part: source.Workset.Bindings["evidence_part"], model: source.Workset.Bindings["review_model"]}
		if _, duplicate := reports[pass]; duplicate {
			return prScope{}, nil, nil, fmt.Errorf("multiple reports for one PR review pass")
		}
		reports[pass] = report
	}
	for _, pass := range passes {
		if _, found := reports[pass]; !found || len(reports) != len(passes) {
			return prScope{}, nil, nil, fmt.Errorf("publication requires all verified PR review passes")
		}
	}
	return scope, passes, reports, nil
}

type publicationSourceReader func(context.Context) ([]publicationSource, error)

func verifiedFindingReview(sources []publicationSource) (string, error) {
	source, err := verifiedPublicationSource(sources, "finish-finding-review")
	if err != nil {
		return "", err
	}
	completion := source.Result.Outputs.ReviewCompletion
	if completion == nil || !completion.Passed || strings.TrimSpace(completion.Report) == "" {
		return "", fmt.Errorf("publication requires a verified finding review report")
	}
	return utils.RedactSecrets(strings.TrimSpace(completion.Report)), nil
}

// publishReviewAction reads no sources and runs no gh command when
// publication is disabled, so ordinary analysis stays read-only.
func publishReviewAction(ctx context.Context, pr target, enabled bool, workspace string, read publicationSourceReader, run githubInputCommand) (result, error) {
	var published publication
	if enabled {
		sources, err := read(ctx)
		if err != nil {
			return result{}, err
		}
		scope, _, _, err := verifiedReviewReports(pr, sources)
		if err != nil {
			return result{}, err
		}
		body, err := verifiedFindingReview(sources)
		if err != nil {
			return result{}, err
		}
		// The patch inventory takes the room the report left, which is at
		// least enough to say how many paths it does not list.
		room := maxBodyChars - utf8.RuneCountInString(reviewMarker(pr.Number)+"\n\n") - utf8.RuneCountInString(body)
		body += missingPatchSection(scope.UnavailableFiles, room)
		published, err = publishReview(ctx, scope, body, workspace, run)
		if err != nil {
			return result{}, err
		}
	}
	return result{Outputs: map[string]any{"publication": published}}, nil
}

const missingPatchHeading = "\n\n## Missing or incomplete patches\n\n"

func missingPatchOmission(count int) string {
	return fmt.Sprintf("\nPaths omitted from this list: %d (size budget reached).\n", count)
}

// missingPatchSection lists the files without a complete patch in at most
// budget characters. The complete list is used when it fits; otherwise it
// keeps the most leading paths that fit beside a notice of how many it leaves
// out. It is publication-only text, so only its length in characters matters.
func missingPatchSection(files []string, budget int) string {
	if len(files) == 0 {
		return ""
	}
	lines := make([]string, len(files))
	// sizes[k] is the length of the heading and the first k lines.
	sizes := make([]int, len(files)+1)
	sizes[0] = len(missingPatchHeading)
	for i, path := range files {
		lines[i] = "    " + escapePath(utils.RedactSecrets(path)) + "\n"
		sizes[i+1] = sizes[i] + utf8.RuneCountInString(lines[i])
	}
	if sizes[len(files)] <= budget {
		return missingPatchHeading + strings.Join(lines, "")
	}
	for kept := len(files) - 1; kept >= 0; kept-- {
		omission := missingPatchOmission(len(files) - kept)
		if sizes[kept]+len(omission) <= budget {
			return missingPatchHeading + strings.Join(lines[:kept], "") + omission
		}
	}
	return ""
}

// missingPatchReserve is the room a report leaves for the missing-patch list:
// the complete list when it is short, and otherwise the notice that none of
// its paths are listed.
func missingPatchReserve(files []string) int {
	if len(files) == 0 {
		return 0
	}
	complete := utf8.RuneCountInString(missingPatchSection(files, 1<<30))
	if notice := len(missingPatchHeading) + len(missingPatchOmission(len(files))); notice < complete {
		return notice
	}
	return complete
}

func verifyPublicationAction(ctx context.Context, pr target, enabled bool, read publicationSourceReader) (result, error) {
	sources, err := read(ctx)
	if err != nil {
		return result{}, err
	}
	published, err := verifiedPublication(pr, sources, enabled)
	if err != nil {
		return result{}, err
	}
	return result{Outputs: map[string]any{"verified": true, "publication": published}}, nil
}

func verifiedPublication(pr target, sources []publicationSource, enabled bool) (*publication, error) {
	source, err := verifiedPublicationSource(sources, "publish-pr-review")
	if err != nil {
		return nil, err
	}
	published := source.Result.Outputs.Publication
	if published == nil || published.Published != enabled || (enabled && published.URL == "") {
		return nil, fmt.Errorf("the GitHub publication result does not match the request for PR #%d", pr.Number)
	}
	return published, nil
}

type githubInputCommand func(context.Context, string, []string, io.Reader) ([]byte, error)

type githubPublication struct {
	ID     int64  `json:"id"`
	Number int    `json:"number"`
	URL    string `json:"html_url"`
}

type publicationDestination struct {
	Kind     string
	List     string
	Create   string
	Existing string
}

func destinationForPR(pr target, merged bool, login string) publicationDestination {
	issues := "repos/" + pr.Repository + "/issues"
	if merged {
		return publicationDestination{"issue", issues + "?state=all&per_page=100&creator=" + url.QueryEscape(login), issues, issues + "/"}
	}
	comments := fmt.Sprintf("%s/%d/comments", issues, pr.Number)
	return publicationDestination{"pr_comment", comments + "?per_page=100", comments, issues + "/comments/"}
}

// reviewMarker is the first line of a published review; it identifies the
// review of one PR when a publication is looked up or updated.
func reviewMarker(number int) string {
	return fmt.Sprintf("<!-- hufu-pr-review:%d -->", number)
}

func publishReview(ctx context.Context, scope prScope, body, workspace string, run githubInputCommand) (publication, error) {
	pr := scope.Requested
	// The lookup matches the marker without its line ending, because GitHub
	// can store a body edited in the web UI with CRLF line endings.
	marker := reviewMarker(pr.Number)
	body = marker + "\n\n" + body
	if utf8.RuneCountInString(body) > 65536 {
		return publication{}, fmt.Errorf("the review exceeds GitHub's 65536-character body limit")
	}
	read := func(ctx context.Context, workspace string, args []string) ([]byte, error) {
		return run(ctx, workspace, args, nil)
	}
	var actor struct {
		Login string `json:"login"`
	}
	raw, err := read(ctx, workspace, []string{"api", "--hostname", "github.com", "user"})
	if err != nil {
		return publication{}, fmt.Errorf("identify the GitHub CLI account: %w", err)
	}
	if err := json.Unmarshal(raw, &actor); err != nil || actor.Login == "" {
		return publication{}, fmt.Errorf("GitHub returned an invalid CLI account")
	}
	merged, err := publicationPRState(ctx, scope, workspace, read)
	if err != nil {
		return publication{}, err
	}
	destination := destinationForPR(pr, merged, actor.Login)
	existing, err := findPublication(ctx, workspace, destination, actor.Login, marker, read)
	if err != nil {
		return publication{}, err
	}
	// The review and lookup can outlast a merge. Recheck the destination
	// immediately before writing and switch to the issue path if it merged.
	latestMerged, err := publicationPRState(ctx, scope, workspace, read)
	if err != nil {
		return publication{}, err
	}
	if latestMerged != merged {
		destination = destinationForPR(pr, latestMerged, actor.Login)
		existing, err = findPublication(ctx, workspace, destination, actor.Login, marker, read)
		if err != nil {
			return publication{}, err
		}
	}
	return writePublication(ctx, scope, workspace, destination, existing, body, run)
}

func publicationPRState(ctx context.Context, scope prScope, workspace string, read githubCommand) (bool, error) {
	pr, err := readPRFields(ctx, scope.Requested, workspace, read, "number,url,baseRefOid,headRefOid,state")
	if err != nil {
		return false, err
	}
	if pr.State != "OPEN" && pr.State != "CLOSED" && pr.State != "MERGED" {
		return false, fmt.Errorf("GitHub returned an unknown PR state")
	}
	merged := pr.State == "MERGED"
	if pr.HeadSHA != scope.HeadSHA || (!merged && pr.BaseSHA != scope.BaseSHA) {
		return false, fmt.Errorf("PR revision changed after evidence collection; start a new review")
	}
	return merged, nil
}

func findPublication(ctx context.Context, workspace string, destination publicationDestination, login, marker string, read githubCommand) (githubPublication, error) {
	query := fmt.Sprintf(`.[] | select(.user.login == %q and .pull_request == null and ((.body // "") | startswith(%q))) | {id, number} | @json`, login, marker)
	raw, err := read(ctx, workspace, []string{"api", "--hostname", "github.com", "--method", "GET", "--paginate", "--jq", query, destination.List})
	if err != nil {
		return githubPublication{}, fmt.Errorf("look up the existing GitHub review publication: %w", err)
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return githubPublication{}, nil
	}
	var existing githubPublication
	matches := 0
	for _, line := range bytes.Split(raw, []byte{'\n'}) {
		var match githubPublication
		if err := json.Unmarshal(line, &match); err != nil || match.ID <= 0 || (destination.Kind == "issue" && match.Number <= 0) {
			return githubPublication{}, fmt.Errorf("GitHub returned an invalid existing review publication")
		}
		existing = match
		matches++
	}
	if matches > 1 {
		return githubPublication{}, fmt.Errorf("multiple existing GitHub review publications match this PR and CLI account; keep one matching publication before retrying")
	}
	return existing, nil
}

func writePublication(ctx context.Context, scope prScope, workspace string, destination publicationDestination, existing githubPublication, body string, run githubInputCommand) (publication, error) {
	method, endpoint := "POST", destination.Create
	payload := map[string]string{"body": body}
	if existing.ID != 0 {
		method = "PATCH"
		if destination.Kind == "issue" {
			endpoint = destination.Existing + strconv.Itoa(existing.Number)
		} else {
			endpoint = destination.Existing + strconv.FormatInt(existing.ID, 10)
		}
	} else if destination.Kind == "issue" {
		payload["title"] = fmt.Sprintf("Code review follow-up for PR #%d", scope.Requested.Number)
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return publication{}, fmt.Errorf("encode the GitHub review publication: %w", err)
	}
	raw, err := run(ctx, workspace, []string{"api", "--hostname", "github.com", "--method", method, "--input", "-", endpoint}, bytes.NewReader(encoded))
	if err != nil {
		return publication{}, fmt.Errorf("publish the review to GitHub; check the PR or issues for a possible completed write before retrying: %w", err)
	}
	var created githubPublication
	if err := json.Unmarshal(raw, &created); err != nil || created.ID <= 0 || (existing.ID != 0 && existing.ID != created.ID) {
		return publication{}, fmt.Errorf("GitHub did not confirm the review publication identity")
	}
	wantURL := fmt.Sprintf("%s#issuecomment-%d", scope.URL, created.ID)
	if destination.Kind == "issue" {
		if created.Number <= 0 {
			return publication{}, fmt.Errorf("GitHub did not return the review issue number")
		}
		wantURL = fmt.Sprintf("https://github.com/%s/issues/%d", scope.Requested.Repository, created.Number)
	}
	if !strings.EqualFold(created.URL, wantURL) {
		return publication{}, fmt.Errorf("GitHub did not confirm the review publication URL")
	}
	return publication{Published: true, Kind: destination.Kind, URL: created.URL}, nil
}

func normalizeNewlines(text string) string {
	return strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
}

// longestRun returns the longest run of char in text.
func longestRun(text string, char rune) int {
	longest, run := 0, 0
	for _, r := range text {
		if r == char {
			run++
			if run > longest {
				longest = run
			}
		} else {
			run = 0
		}
	}
	return longest
}

// literalBlock renders multi-line text so no line of it can end or restyle the
// block, using the cheapest of a backtick fence, a tilde fence, or an indented
// code block. It ends with a newline.
func literalBlock(text string) string {
	return literalRaw(strings.TrimSpace(normalizeNewlines(text)))
}

// literalRaw is literalBlock without trimming, so edge whitespace is kept.
func literalRaw(text string) string {
	fenced, indented := fencedLiteral(text), indentedLiteral(text)
	if reportCost(indented) < reportCost(fenced) {
		return indented
	}
	return fenced
}

// fenceWidth is the width and character of the cheapest safe fence for text.
func fenceWidth(text string) (string, int) {
	back, tilde := longestRun(text, '`')+1, longestRun(text, '~')+1
	if back < 3 {
		back = 3
	}
	if tilde < 3 {
		tilde = 3
	}
	if tilde < back {
		return "~", tilde
	}
	return "`", back
}

func indentedLiteral(text string) string {
	return "    " + strings.ReplaceAll(text, "\n", "\n    ") + "\n"
}

func fencedLiteral(text string) string {
	fence, width := fenceWidth(text)
	rule := strings.Repeat(fence, width)
	return rule + "text\n" + text + "\n" + rule + "\n"
}
