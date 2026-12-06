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
		Path     string   `json:"path"`
		Line     int      `json:"line"`
		Side     string   `json:"side"`
		Severity string   `json:"severity"`
		Summary  string   `json:"summary"`
		Detail   string   `json:"detail"`
		Evidence []string `json:"evidence"`
	} `json:"findings"`
	Limitations []string `json:"limitations"`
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
			Scope       prScope      `json:"scope"`
			ReviewParts *int         `json:"review_parts"`
			Publication *publication `json:"publication"`
		} `json:"runtime_outputs"`
		Payload struct {
			Value reviewReport `json:"value"`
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

func verifiedReviewReports(pr target, sources []publicationSource) (prScope, []string, map[string][]reviewReport, error) {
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
	partCount := 1
	legacy := source.Result.Outputs.ReviewParts == nil
	if !legacy {
		partCount = *source.Result.Outputs.ReviewParts
		if partCount < 1 || partCount > maxReviewParts {
			return prScope{}, nil, nil, fmt.Errorf("invalid verified PR review part count %d", partCount)
		}
	}
	type pass struct{ model, part string }
	passes := make(map[pass]reviewReport)
	worksetID := ""
	for _, source := range sources {
		if source.ContractID != "analyze-pr" {
			continue
		}
		report := source.Result.Payload.Value
		delivered := report.Status == "delivered" || (!legacy && report.Status == "")
		if !source.VerifiedResult || source.Workset == nil || source.Workset.ID == "" ||
			(worksetID != "" && source.Workset.ID != worksetID) || !delivered || strings.TrimSpace(report.Report) == "" ||
			report.Scope.RequestedHash != scope.RequestedHash || report.Scope.ReviewModelsHash != scope.ReviewModelsHash ||
			report.Scope.PublishHash != scope.PublishHash || report.Scope.RequestedLanguageHash != scope.RequestedLanguageHash ||
			report.Scope.URL != scope.URL || report.Scope.BaseSHA != scope.BaseSHA || report.Scope.HeadSHA != scope.HeadSHA {
			return prScope{}, nil, nil, fmt.Errorf("publication requires verified reports for the same PR snapshot")
		}
		worksetID = source.Workset.ID
		key := pass{source.Workset.Bindings["review_model"], source.Workset.Bindings["evidence_part"]}
		if legacy && key.part == "" {
			key.part = "1 of 1"
		}
		if _, duplicate := passes[key]; duplicate {
			return prScope{}, nil, nil, fmt.Errorf("multiple reports for one PR review pass")
		}
		passes[key] = report
	}
	if len(passes) != len(models)*partCount {
		return prScope{}, nil, nil, fmt.Errorf("publication requires all verified PR review passes")
	}
	reports := make(map[string][]reviewReport, len(models))
	for _, model := range models {
		for index := 1; index <= partCount; index++ {
			report, found := passes[pass{model, fmt.Sprintf("%d of %d", index, partCount)}]
			if !found {
				return prScope{}, nil, nil, fmt.Errorf("publication requires all verified PR review passes")
			}
			reports[model] = append(reports[model], report)
		}
	}
	return scope, models, reports, nil
}

type publicationSourceReader func(context.Context) ([]publicationSource, error)

// publishReviewAction reads no sources and runs no gh command when
// publication is disabled, so ordinary analysis stays read-only.
func publishReviewAction(ctx context.Context, pr target, enabled bool, workspace string, read publicationSourceReader, run githubInputCommand) (result, error) {
	var published publication
	if enabled {
		sources, err := read(ctx)
		if err != nil {
			return result{}, err
		}
		scope, models, reports, err := verifiedReviewReports(pr, sources)
		if err != nil {
			return result{}, err
		}
		published, err = publishReview(ctx, scope, renderReview(scope, models, reports), workspace, run)
		if err != nil {
			return result{}, err
		}
	}
	return result{Outputs: map[string]any{"publication": published}}, nil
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

func renderReview(scope prScope, models []string, reports map[string][]reviewReport) string {
	var body strings.Builder
	fmt.Fprintf(&body, "## Code review\n\nSource PR: %s\n\nReviewed head: `%s`  \nReviewed base: `%s`\n", scope.URL, scope.HeadSHA, scope.BaseSHA)
	for _, model := range models {
		if model != "" {
			fmt.Fprintf(&body, "\n### %s\n", model)
		}
		for i, report := range reports[model] {
			if len(reports[model]) > 1 {
				fmt.Fprintf(&body, "\n#### Evidence part %d of %d\n", i+1, len(reports[model]))
			}
			writeReviewReport(&body, report)
		}
	}
	return utils.RedactSecrets(body.String())
}

func writeReviewReport(body *strings.Builder, report reviewReport) {
	var details strings.Builder
	details.WriteString(strings.TrimSpace(report.Report))
	for _, finding := range report.Findings {
		location := finding.Path
		if finding.Line > 0 {
			location = fmt.Sprintf("%s:%d (%s)", location, finding.Line, finding.Side)
		}
		fmt.Fprintf(&details, "\n\n[%s] %s — %s\n%s\nEvidence: %s", finding.Severity, location, finding.Summary, finding.Detail, strings.Join(finding.Evidence, ", "))
	}
	if len(report.Limitations) > 0 {
		fmt.Fprintf(&details, "\n\nLimitations\n- %s", strings.Join(report.Limitations, "\n- "))
	}
	// Keep model text literal even if it contains Markdown, mentions, or HTML.
	literal := strings.ReplaceAll(strings.ReplaceAll(details.String(), "\r\n", "\n"), "\r", "\n")
	fmt.Fprintf(body, "\n    %s\n", strings.ReplaceAll(literal, "\n", "\n    "))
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

func publishReview(ctx context.Context, scope prScope, body, workspace string, run githubInputCommand) (publication, error) {
	pr := scope.Requested
	// The lookup matches the marker without its line ending, because GitHub
	// can store a body edited in the web UI with CRLF line endings.
	marker := fmt.Sprintf("<!-- hufu-pr-review:%d -->", pr.Number)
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
