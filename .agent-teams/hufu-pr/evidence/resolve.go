package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/kjelly/hufu/internal/processutil"
	"github.com/kjelly/hufu/internal/utils"
)

const (
	resolverVersion    = "3"
	maxSearchChoices   = 8
	explicitTargetHint = "provide a https://github.com/owner/repo/pull/123 URL or owner/repo#123"
)

var searchTerm = regexp.MustCompile(`^[\p{L}\p{N}]+(?:[-_][\p{L}\p{N}]+)*$`)

type lookupIntent struct {
	Action      string   `json:"action"`
	Repository  string   `json:"repository"`
	Number      *int     `json:"number"`
	SearchTerms []string `json:"search_terms"`
}

type lookupChoice struct {
	Value       target `json:"value"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

func resolve(ctx context.Context, req request, run githubCommand) resolverResult {
	if req.InputName == "pr.target-language" && req.ResolverID == "github-pr-language-v1" {
		return resolveReportLanguage(req)
	}
	if req.InputName != "pr.target" || req.ResolverID != "github-pr-v3" {
		return rejectedLookup("invalid", "unsupported PR resolver request")
	}
	if len(req.ExplicitValue) > 0 && string(req.ExplicitValue) != "null" {
		var pr target
		if err := decodeLookupValue(req.ExplicitValue, &pr); err != nil {
			return rejectedLookup("invalid", explicitTargetHint)
		}
		if diagnostic := publicationConflict(req, pr.Action); diagnostic != "" {
			return rejectedLookup("invalid", diagnostic)
		}
		return resolveNumber(ctx, req, pr, run)
	}
	if req.Preview {
		return resolverResult{Status: "no_match"}
	}
	var intent lookupIntent
	if len(req.CandidateValue) == 0 || string(req.CandidateValue) == "null" {
		return rejectedLookup("invalid", "could not resolve one read-only PR request; "+explicitTargetHint)
	}
	if err := decodeLookupValue(req.CandidateValue, &intent); err != nil {
		return rejectedLookup("invalid", explicitTargetHint)
	}
	if err := validateAction(intent.Action); err != nil {
		return rejectedLookup("invalid", err.Error())
	}
	if diagnostic := publicationConflict(req, intent.Action); diagnostic != "" {
		return rejectedLookup("invalid", diagnostic)
	}
	if !validLookupSelector(intent) {
		return rejectedLookup("invalid", "choose one PR number or supply a title fragment or description; "+explicitTargetHint)
	}
	if intent.Repository == "" {
		repository, diagnostic := checkoutRepository(ctx, req.InvocationDir)
		if diagnostic != "" {
			return rejectedLookup("invalid", diagnostic+"; "+explicitTargetHint)
		}
		intent.Repository = repository
	}
	if !validRepository(intent.Repository) {
		return rejectedLookup("invalid", explicitTargetHint)
	}
	if intent.Number != nil {
		return resolveNumber(ctx, req, target{Action: intent.Action, Repository: intent.Repository, Number: *intent.Number}, run)
	}
	return searchPullRequests(ctx, req.InvocationDir, intent, run)
}

func resolveReportLanguage(req request) resolverResult {
	language := bytes.TrimSpace(req.CandidateValue)
	if len(language) == 0 || bytes.Equal(language, []byte("null")) {
		language = bytes.TrimSpace(req.ExplicitValue)
	}
	if len(language) == 0 || bytes.Equal(language, []byte("null")) {
		return resolverResult{Status: "no_match"}
	}
	var tag string
	if err := decodeLookupValue(language, &tag); err != nil || tag == "" || !validResponseLanguage(tag) {
		return rejectedLookup("invalid", "provide a valid response language tag")
	}
	return resolverResult{Status: "matched", Version: "1", Value: language}
}

// The embedded Go action runtime exposes encoding/json v1.
func decodeLookupValue(raw json.RawMessage, dst any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if !json.Valid(raw) {
		return fmt.Errorf("expected one JSON value")
	}
	return decoder.Decode(dst)
}

func validLookupSelector(intent lookupIntent) bool {
	if intent.Number != nil {
		return *intent.Number > 0 && *intent.Number <= 2147483647 && len(intent.SearchTerms) == 0
	}
	if len(intent.SearchTerms) == 0 || len(intent.SearchTerms) > 5 {
		return false
	}
	for _, term := range intent.SearchTerms {
		if len([]rune(term)) > 40 || !searchTerm.MatchString(term) {
			return false
		}
	}
	return true
}

func resolveNumber(ctx context.Context, req request, pr target, run githubCommand) resolverResult {
	if err := pr.validate(); err != nil {
		return rejectedLookup("invalid", err.Error())
	}
	if !req.Preview {
		if _, err := readPR(ctx, pr, req.InvocationDir, run); err != nil {
			return rejectedLookup("invalid", fmt.Sprintf("could not verify PR #%d in %s; check the PR number and GitHub access; %s", pr.Number, pr.Repository, explicitTargetHint))
		}
	}
	value, err := json.Marshal(pr)
	if err != nil {
		return rejectedLookup("invalid", "could not encode the verified PR target")
	}
	return resolverResult{Status: "matched", Version: resolverVersion, Value: value}
}

// publicationConflict rejects a publication request for an action other than
// review before the resolver reads the checkout or calls GitHub.
func publicationConflict(req request, action string) string {
	raw, ok := req.ContextInputs["pr.publish-review"]
	if !ok {
		return ""
	}
	var publish bool
	if err := json.Unmarshal(raw, &publish); err != nil {
		return "pr.publish-review must be a boolean"
	}
	if publish && action != operationReview {
		return "pr.publish-review requires the review action; use review or omit pr.publish-review"
	}
	return ""
}

func rejectedLookup(status, diagnostic string) resolverResult {
	return resolverResult{Status: status, Diagnostic: diagnostic}
}

func checkoutRepository(ctx context.Context, dir string) (string, string) {
	if !filepath.IsAbs(dir) {
		return "", "no usable GitHub checkout in the invocation directory"
	}
	cmd := exec.CommandContext(ctx, "git", "config", "--local", "--null", "--get-regexp", `^remote\..*\.url$`)
	cmd.Dir = dir
	var output boundedOutput
	cmd.Stdout = &output
	if err := processutil.RunContextCommand(cmd, 500*time.Millisecond); err != nil {
		return "", "no usable GitHub checkout in the invocation directory"
	}
	var selected string
	for _, entry := range strings.Split(output.data.String(), "\x00") {
		_, remote, ok := strings.Cut(entry, "\n")
		if !ok {
			continue
		}
		repository := githubRemoteRepository(remote)
		if repository == "" {
			continue
		}
		if selected != "" && !strings.EqualFold(repository, selected) {
			return "", "the invocation checkout has multiple GitHub repositories"
		}
		selected = repository
	}
	if selected == "" {
		return "", "the invocation checkout has no GitHub.com remote"
	}
	return selected, ""
}

func githubRemoteRepository(remote string) string {
	repository, scp := strings.CutPrefix(remote, "git@github.com:")
	if !scp {
		parsed, err := url.Parse(remote)
		if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http" && parsed.Scheme != "ssh" && parsed.Scheme != "git") ||
			!strings.EqualFold(parsed.Host, "github.com") || parsed.RawQuery != "" || parsed.Fragment != "" {
			return ""
		}
		repository = strings.TrimPrefix(parsed.Path, "/")
	}
	repository = strings.TrimSuffix(strings.TrimSuffix(repository, "/"), ".git")
	if !validRepository(repository) {
		return ""
	}
	return repository
}

type searchItem struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	URL    string `json:"html_url"`
}

type searchResults struct {
	Incomplete bool         `json:"incomplete_results"`
	Items      []searchItem `json:"items"`
}

func searchPullRequests(ctx context.Context, dir string, intent lookupIntent, run githubCommand) resolverResult {
	found, err := queryPullRequests(ctx, dir, intent.Repository, intent.SearchTerms, run)
	if err != nil {
		return rejectedLookup("invalid", err.Error()+"; "+explicitTargetHint)
	}
	// Translated descriptions can contain a useful term alongside words GitHub
	// did not index. Try up to three individual terms after an empty query.
	if len(found) == 0 && len(intent.SearchTerms) > 1 {
		for index, term := range intent.SearchTerms {
			if index == 3 {
				break
			}
			items, err := queryPullRequests(ctx, dir, intent.Repository, []string{term}, run)
			if err != nil {
				return rejectedLookup("invalid", err.Error()+"; "+explicitTargetHint)
			}
			found = append(found, items...)
		}
	}
	if len(found) == 0 {
		return rejectedLookup("invalid", "no matching PR was found in "+intent.Repository+"; "+explicitTargetHint)
	}
	choices := make([]lookupChoice, 0, maxSearchChoices)
	seen := make(map[int]bool)
	for _, item := range found {
		pr := target{Action: intent.Action, Repository: intent.Repository, Number: item.Number}
		expectedURL := fmt.Sprintf("https://github.com/%s/pull/%d", pr.Repository, pr.Number)
		if pr.validate() != nil || !strings.EqualFold(item.URL, expectedURL) {
			return rejectedLookup("invalid", "GitHub search returned a PR outside the requested scope; "+explicitTargetHint)
		}
		if seen[item.Number] || len(choices) == maxSearchChoices {
			continue
		}
		seen[item.Number] = true
		title := []rune(cleanLookupText(item.Title))
		if len(title) > 80 {
			title = title[:80]
		}
		choices = append(choices, lookupChoice{
			Value: pr, Label: fmt.Sprintf("#%d %s (%s)", pr.Number, string(title), expectedURL),
			Description: bodyExcerpt(item.Body, intent.SearchTerms),
		})
	}
	return resolverResult{Status: "choices", Version: resolverVersion, Choices: choices}
}

func queryPullRequests(ctx context.Context, dir, repository string, terms []string, run githubCommand) ([]searchItem, error) {
	var query strings.Builder
	fmt.Fprintf(&query, "repo:%s is:pr in:title,body", repository)
	for _, term := range terms {
		fmt.Fprintf(&query, " %q", term)
	}
	endpoint := "search/issues?" + url.Values{
		"q": {query.String()}, "per_page": {strconv.Itoa(maxSearchChoices)},
	}.Encode()
	raw, err := run(ctx, dir, []string{"api", "--hostname", "github.com", "--method", "GET", endpoint})
	if err != nil {
		return nil, fmt.Errorf("GitHub PR search failed; check GitHub access")
	}
	var found searchResults
	if err := json.Unmarshal(raw, &found); err != nil || found.Items == nil || len(found.Items) > maxSearchChoices {
		return nil, fmt.Errorf("GitHub returned invalid PR search results")
	}
	if found.Incomplete {
		return nil, fmt.Errorf("GitHub returned incomplete PR search results")
	}
	return found.Items, nil
}

func cleanLookupText(text string) string {
	text = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, utils.RedactSecrets(text))
	return strings.Join(strings.Fields(text), " ")
}

func bodyExcerpt(body string, terms []string) string {
	body = cleanLookupText(body)
	// Use a case-insensitive location in the original text so Unicode case
	// conversions cannot move the byte offset used to extract the excerpt.
	start := 0
	longest := 0
	for _, term := range terms {
		if len(term) <= longest {
			continue
		}
		match := regexp.MustCompile("(?i)" + regexp.QuoteMeta(term)).FindStringIndex(body)
		if match != nil {
			start = len([]rune(body[:match[0]]))
			longest = len(term)
		}
	}
	runes := []rune(body)
	if start > 120 {
		runes = runes[start-120:]
	}
	if len(runes) > 480 {
		runes = runes[:480]
	}
	return string(runes)
}
