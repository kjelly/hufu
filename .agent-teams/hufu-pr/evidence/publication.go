package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kjelly/hufu/internal/actionstate"
	"github.com/kjelly/hufu/internal/utils"
)

type publication struct {
	Published   bool                `json:"published"`
	Kind        string              `json:"kind,omitempty"`
	URL         string              `json:"url,omitempty"`
	Unconfirmed *publicationAttempt `json:"unconfirmed,omitempty"`
}

// An unconfirmed create is evidence of an attempt, not of publication.
// The verifier may only look for the exact submitted body at this destination.
type publicationAttempt struct {
	Kind       string `json:"kind"`
	Login      string `json:"login"`
	BodySHA256 string `json:"body_sha256"`
}

type reviewReport struct {
	Scope       prScope            `json:"scope"`
	Status      string             `json:"report_status"`
	Report      string             `json:"report"`
	Findings    []finding          `json:"findings"`
	Limitations []reviewLimitation `json:"limitations"`
}

func (report *reviewReport) decode(contractID string, raw json.RawMessage) error {
	// Legacy reports carried plain strings. Only the verified completion
	// is published, but decode each input using its own wire format.
	if contractID == "schemas/pr-report-v2.json" {
		return json.Unmarshal(raw, report)
	}
	var legacy struct {
		Scope       prScope   `json:"scope"`
		Status      string    `json:"report_status"`
		Report      string    `json:"report"`
		Findings    []finding `json:"findings"`
		Limitations []string  `json:"limitations"`
	}
	if err := json.Unmarshal(raw, &legacy); err != nil {
		return err
	}
	*report = reviewReport{Scope: legacy.Scope, Status: legacy.Status, Report: legacy.Report, Findings: legacy.Findings}
	for _, text := range legacy.Limitations {
		report.Limitations = append(report.Limitations, reviewLimitation{Kind: "other", Impact: text})
	}
	return nil
}

type reviewCompletion struct {
	Passed bool   `json:"passed"`
	Report string `json:"report"`
}

type publicationSource struct {
	ID              string   `json:"ID"`
	Status          string   `json:"Status"`
	EvidenceFrom    []string `json:"evidence_from"`
	ContractID      string   `json:"contract_id"`
	VerifiedOutputs bool     `json:"verified_outputs"`
	VerifiedResult  bool     `json:"verified_result"`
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

type publicationSources struct {
	Version    int                 `json:"version"`
	InputRunID string              `json:"input_run_id"`
	Tasks      []publicationSource `json:"tasks"`
}

func readPublicationSources(ctx context.Context) (publicationSources, error) {
	raw, err := actionstate.ActionSources(ctx)
	if err != nil {
		return publicationSources{}, fmt.Errorf("read verified PR review sources: %w", err)
	}
	var view publicationSources
	if err := json.Unmarshal(raw, &view); err != nil || view.Version != 1 {
		return publicationSources{}, fmt.Errorf("invalid PR review source view")
	}
	return view, nil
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
		if err := report.decode(payload.Contract.ID, payload.Value); err != nil {
			return prScope{}, nil, nil, fmt.Errorf("decode PR report: %w", err)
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

type publicationSourceReader func(context.Context) (publicationSources, error)

func verifiedFindingReview(sources []publicationSource, taskID string) (string, error) {
	// ActionSources includes failed occurrences for audit. Only the current
	// publisher's frozen evidence edge authorizes a report.
	var bound string
	var source *publicationSource
	for i := range sources {
		item := &sources[i]
		switch item.ContractID {
		case "publish-pr-review":
			if item.ID == taskID && taskID != "" && len(item.EvidenceFrom) == 1 {
				bound = item.EvidenceFrom[0]
			}
		case "finish-finding-review":
			if item.Status == "error" && !item.VerifiedOutputs {
				continue
			}
			if source != nil || !item.VerifiedOutputs {
				return "", fmt.Errorf("expected one verified finish-finding-review source")
			}
			source = item
		}
	}
	if source == nil || bound == "" || source.ID != bound {
		return "", fmt.Errorf("missing verified finish-finding-review source bound to publication")
	}
	completion := source.Result.Outputs.ReviewCompletion
	if completion == nil || !completion.Passed || strings.TrimSpace(completion.Report) == "" {
		return "", fmt.Errorf("publication requires a verified finding review report")
	}
	return utils.RedactSecrets(strings.TrimSpace(completion.Report)), nil
}

// publishReviewAction requires the verified local report before handling
// publication. A disabled publication runs no gh commands.
func publishReviewAction(ctx context.Context, pr target, enabled bool, workspace, taskID string, read publicationSourceReader, run githubInputCommand) (result, error) {
	view, err := read(ctx)
	if err != nil {
		return result{}, err
	}
	sources := view.Tasks
	body, err := verifiedFindingReview(sources, taskID)
	if err != nil {
		return result{}, err
	}
	var published publication
	if enabled {
		for _, source := range sources {
			if source.ContractID == "publish-pr-review" && source.Result.Outputs.Publication != nil && source.Result.Outputs.Publication.Unconfirmed != nil {
				return result{}, fmt.Errorf("a GitHub create is already unconfirmed; run publication verification instead")
			}
		}
		scope, _, _, err := verifiedReviewReports(pr, sources)
		if err != nil {
			return result{}, err
		}
		body, err = fitPublication(scope.Requested.Number, withMissingPatches(body, scope), view.InputRunID)
		if err != nil {
			return result{}, err
		}
		published, err = publishReview(ctx, scope, body, workspace, run)
		if err != nil {
			return result{}, err
		}
	}
	return result{Outputs: map[string]any{"publication": published}}, nil
}

func verifyPublicationAction(ctx context.Context, pr target, enabled bool, workspace string, read publicationSourceReader, run githubCommand) (result, error) {
	view, err := read(ctx)
	if err != nil {
		return result{}, err
	}
	sources := view.Tasks
	source, err := verifiedPublicationSource(sources, "publish-pr-review")
	if err != nil {
		return result{}, err
	}
	if initial := source.Result.Outputs.Publication; enabled && initial != nil && initial.Unconfirmed != nil {
		published, err := reconcilePublication(ctx, pr, *initial.Unconfirmed, workspace, run)
		if err != nil {
			return result{}, fmt.Errorf("GitHub publication needs operator attention: create response was unconfirmed and no publication could be verified: %w", err)
		}
		return result{Outputs: map[string]any{"verified": true, "publication": published}}, nil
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

// maxPublicationRunes is GitHub's limit for a comment or issue body.
const maxPublicationRunes = 65536

// Only interpolate a shell-safe runtime identity into the public command.
var publicationRunID = regexp.MustCompile(`^run-[A-Za-z0-9.-]+$`)

func publicationMarker(number int) string {
	return fmt.Sprintf("<!-- hufu-pr-review:%d -->", number)
}

// fitPublication returns report unchanged when it fits in a GitHub body with
// the marker publishReview adds. Otherwise it keeps the longest leading part
// that fits with a truncation notice. It cuts only before a line that starts
// a list item or a heading, so no finding is split, and the actionable
// findings near the start of the report are the last to be dropped.
func fitPublication(number int, report, inputRunID string) (string, error) {
	room := maxPublicationRunes - utf8.RuneCountInString(publicationMarker(number)+"\n\n")
	total := utf8.RuneCountInString(report)
	if total <= room {
		return report, nil
	}
	if !publicationRunID.MatchString(inputRunID) {
		return "", fmt.Errorf("cannot link a truncated publication without its original review run ID")
	}
	fullReportCommand := "hufu results final --team hufu-pr --all-branches --run " + inputRunID
	var cuts []int
	for offset := 0; offset < len(report); {
		if line := report[offset:]; offset > 0 && (strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "## ")) {
			cuts = append(cuts, offset)
		}
		next := strings.IndexByte(report[offset:], '\n')
		if next < 0 {
			break
		}
		offset += next + 1
	}
	for index := len(cuts) - 1; index >= 0; index-- {
		kept := strings.TrimRight(report[:cuts[index]], "\n")
		omitted := strings.Count("\n"+report[cuts[index]:], "\n- **")
		keptRunes := utf8.RuneCountInString(kept)
		notice := fmt.Sprintf("\n\n## Report truncated\n\nThis publication shows %d of %d characters of the review report and omits %d findings. "+
			"Read the full report with `%s`.\n", keptRunes, total, omitted, fullReportCommand)
		if keptRunes+utf8.RuneCountInString(notice) <= room {
			return kept + notice, nil
		}
	}
	// No cut fits; publishReview rejects the report as before.
	return report, nil
}

// missingPatchesSection lists the files whose patches the review could not
// read. renderFindingReview includes it in the saved report, and
// withMissingPatches appends it only when a legacy saved report omits it.
func missingPatchesSection(scope prScope) string {
	if len(scope.UnavailableFiles) == 0 {
		return ""
	}
	var section strings.Builder
	section.WriteString("\n\n## Missing or incomplete patches\n")
	for _, path := range scope.UnavailableFiles {
		section.WriteString("\n- ")
		section.WriteString(utils.RedactSecrets(path))
	}
	return section.String()
}

func withMissingPatches(body string, scope prScope) string {
	section := missingPatchesSection(scope)
	if section == "" || strings.HasSuffix(body, section) {
		return body
	}
	return body + section
}

type githubInputCommand func(context.Context, string, []string, io.Reader) ([]byte, error)

type githubPublication struct {
	ID     int64  `json:"id"`
	Number int    `json:"number"`
	URL    string `json:"html_url"`
	Body   string `json:"body"`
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

func publishReview(ctx context.Context, scope prScope, body, workspace string, run githubInputCommand) (publication, error) {
	pr := scope.Requested
	// The lookup matches the marker without its line ending, because GitHub
	// can store a body edited in the web UI with CRLF line endings.
	marker := publicationMarker(pr.Number)
	body = marker + "\n\n" + body
	if utf8.RuneCountInString(body) > maxPublicationRunes {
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
	return writePublication(ctx, scope, workspace, destination, existing, actor.Login, body, run)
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

func writePublication(ctx context.Context, scope prScope, workspace string, destination publicationDestination, existing githubPublication, login, body string, run githubInputCommand) (publication, error) {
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
	if method == "POST" {
		// Leave time under the action deadline to checkpoint an uncertain create.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	raw, err := run(ctx, workspace, []string{"api", "--hostname", "github.com", "--method", method, "--input", "-", endpoint}, bytes.NewReader(encoded))
	if err != nil {
		if method == "POST" {
			return publication{Unconfirmed: &publicationAttempt{Kind: destination.Kind, Login: login, BodySHA256: publicationBodyDigest(body)}}, nil
		}
		return publication{}, fmt.Errorf("publish the review to GitHub; check the PR or issues for a possible completed write before retrying: %w", err)
	}
	var created githubPublication
	if err := json.Unmarshal(raw, &created); err != nil || created.ID <= 0 || (existing.ID != 0 && existing.ID != created.ID) {
		return publication{}, fmt.Errorf("GitHub did not confirm the review publication identity")
	}
	return confirmedPublication(scope.Requested, destination.Kind, created)
}

func publicationBodyDigest(body string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(normalizeNewlines(body))))
}

func reconcilePublication(ctx context.Context, pr target, attempt publicationAttempt, workspace string, read githubCommand) (publication, error) {
	destination := destinationForPR(pr, attempt.Kind == "issue", attempt.Login)
	match, err := findPublication(ctx, workspace, destination, attempt.Login, publicationMarker(pr.Number), read)
	if err != nil {
		return publication{}, err
	}
	if match.ID == 0 {
		return publication{}, fmt.Errorf("no publication matches the original destination, account and marker")
	}
	id := match.ID
	if destination.Kind == "issue" {
		id = int64(match.Number)
	}
	raw, err := read(ctx, workspace, []string{"api", "--hostname", "github.com", "--method", "GET", destination.Existing + strconv.FormatInt(id, 10)})
	if err != nil {
		return publication{}, fmt.Errorf("read the matching GitHub publication: %w", err)
	}
	var item githubPublication
	if json.Unmarshal(raw, &item) != nil || item.ID != match.ID || (destination.Kind == "issue" && item.Number != match.Number) || publicationBodyDigest(item.Body) != attempt.BodySHA256 {
		return publication{}, fmt.Errorf("matching GitHub publication does not confirm the submitted body and identity")
	}
	return confirmedPublication(pr, destination.Kind, item)
}

func confirmedPublication(pr target, kind string, created githubPublication) (publication, error) {
	wantURL := fmt.Sprintf("https://github.com/%s/pull/%d#issuecomment-%d", pr.Repository, pr.Number, created.ID)
	if kind == "issue" {
		if created.Number <= 0 {
			return publication{}, fmt.Errorf("GitHub did not return the review issue number")
		}
		wantURL = fmt.Sprintf("https://github.com/%s/issues/%d", pr.Repository, created.Number)
	}
	if !strings.EqualFold(created.URL, wantURL) {
		return publication{}, fmt.Errorf("GitHub did not confirm the review publication URL")
	}
	return publication{Published: true, Kind: kind, URL: created.URL}, nil
}

func normalizeNewlines(text string) string {
	return strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
}

// literalBlock renders multi-line text as an indented code block, ending with a
// newline. An indented block has no closing line, so publication redaction
// cannot turn a closing fence into the value of a credential key such as
// "token:" at the end of the text and leave the rest of the report as code.
func literalBlock(text string) string {
	text = strings.TrimSpace(normalizeNewlines(text))
	return "    " + strings.ReplaceAll(text, "\n", "\n    ") + "\n"
}
