package main

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/kjelly/hufu/internal/utils"
)

var shaPattern = regexp.MustCompile("^[a-f0-9]{40}$")

type revision struct {
	Number          int    `json:"number"`
	URL             string `json:"url"`
	Base            string `json:"baseRefOid"`
	Head            string `json:"headRefOid"`
	State           string `json:"state"`
	CrossRepository bool   `json:"isCrossRepository"`
	HeadRepository  struct {
		Name string `json:"name"`
	} `json:"headRepository"`
	HeadRepositoryOwner struct {
		Login string `json:"login"`
	} `json:"headRepositoryOwner"`
}

func (t target) readRevision(ctx context.Context) (revision, error) {
	var rev revision
	err := ghJSON(ctx, &rev, "pr", "view", strconv.Itoa(t.Number), "--repo", "github.com/"+t.Repository,
		"--json", "number,url,baseRefOid,headRefOid,state,isCrossRepository,headRepository,headRepositoryOwner")
	if err != nil {
		return rev, err
	}
	expectedURL := "https://github.com/" + t.Repository + "/pull/" + strconv.Itoa(t.Number)
	if rev.Number != t.Number || rev.URL != expectedURL || !shaPattern.MatchString(rev.Head) || !shaPattern.MatchString(rev.Base) {
		return rev, fmt.Errorf("GitHub returned a different or incomplete PR identity")
	}
	headRepository := rev.HeadRepositoryOwner.Login + "/" + rev.HeadRepository.Name
	if rev.State != "OPEN" || rev.CrossRepository || !strings.EqualFold(headRepository, t.Repository) {
		return rev, fmt.Errorf("local repair requires an open PR with a branch in %s", t.Repository)
	}
	return rev, nil
}

type feedbackComment struct {
	ID   string `json:"id"`
	URL  string `json:"url"`
	Body string `json:"body"`
}

type pageInfo struct {
	HasNextPage *bool  `json:"hasNextPage"`
	EndCursor   string `json:"endCursor"`
}

type feedbackItem struct {
	ID       string            `json:"id"`
	Kind     string            `json:"kind"`
	URL      string            `json:"url"`
	Path     string            `json:"path,omitempty"`
	Line     *int              `json:"line,omitempty"`
	Outdated bool              `json:"outdated,omitempty"`
	Comments []feedbackComment `json:"comments"`
}

const threadQuery = `query($owner:String!,$name:String!,$number:Int!,$cursor:String) {
 repository(owner:$owner,name:$name) { pullRequest(number:$number) {
 reviewThreads(first:30,after:$cursor) { pageInfo { hasNextPage endCursor } nodes {
 id path line isResolved isOutdated
 comments(first:100) { pageInfo { hasNextPage } nodes { id url body } }
 } } } } }`

type threadPage struct {
	Data struct {
		Repository struct {
			PullRequest *struct {
				ReviewThreads *struct {
					PageInfo *pageInfo
					Nodes    []struct {
						ID         string
						Path       string
						Line       *int
						IsResolved bool
						IsOutdated bool
						Comments   struct {
							PageInfo pageInfo
							Nodes    []feedbackComment
						}
					}
				}
			}
		}
	}
	Errors []json.RawMessage `json:"errors"`
}

func (t target) readThreads(ctx context.Context) ([]feedbackItem, error) {
	owner, name, _ := strings.Cut(t.Repository, "/")
	var items []feedbackItem
	cursor := ""
	for pageIndex := 0; pageIndex < 20; pageIndex++ {
		args := []string{"api", "graphql", "--hostname", "github.com", "-f", "query=" + threadQuery,
			"-f", "owner=" + owner, "-f", "name=" + name, "-F", "number=" + strconv.Itoa(t.Number)}
		if cursor != "" {
			args = append(args, "-f", "cursor="+cursor)
		}
		var page threadPage
		if err := ghJSON(ctx, &page, args...); err != nil {
			return nil, err
		}
		pr := page.Data.Repository.PullRequest
		if len(page.Errors) != 0 || pr == nil || pr.ReviewThreads == nil || pr.ReviewThreads.PageInfo == nil ||
			pr.ReviewThreads.PageInfo.HasNextPage == nil || pr.ReviewThreads.Nodes == nil {
			return nil, fmt.Errorf("GitHub did not return complete review threads")
		}
		threads := pr.ReviewThreads
		for _, thread := range threads.Nodes {
			if thread.IsResolved {
				continue
			}
			hasMoreComments := thread.Comments.PageInfo.HasNextPage
			if thread.ID == "" || thread.Path == "" || len(thread.Comments.Nodes) == 0 || hasMoreComments == nil || *hasMoreComments {
				return nil, fmt.Errorf("review thread %q is missing complete comments", thread.ID)
			}
			for _, comment := range thread.Comments.Nodes {
				if comment.ID == "" || comment.URL == "" {
					return nil, fmt.Errorf("review thread %q contains incomplete comment identities", thread.ID)
				}
			}
			items = append(items, feedbackItem{ID: thread.ID, Kind: "thread", URL: thread.Comments.Nodes[0].URL,
				Path: thread.Path, Line: thread.Line, Outdated: thread.IsOutdated, Comments: thread.Comments.Nodes})
			if len(items) > maxFeedback {
				return nil, fmt.Errorf("review feedback exceeds %d items", maxFeedback)
			}
		}
		if !*threads.PageInfo.HasNextPage {
			return items, nil
		}
		if threads.PageInfo.EndCursor == "" || threads.PageInfo.EndCursor == cursor {
			return nil, fmt.Errorf("review thread pagination lost its cursor")
		}
		cursor = threads.PageInfo.EndCursor
	}
	return nil, fmt.Errorf("review thread pagination exceeded its limit")
}

type reviewSummary struct {
	ID    string `json:"node_id"`
	URL   string `json:"html_url"`
	Body  string
	State string
}

func (t target) readFeedback(ctx context.Context) ([]feedbackItem, error) {
	threads, err := t.readThreads(ctx)
	if err != nil {
		return nil, err
	}
	var pages [][]reviewSummary
	path := "repos/" + t.Repository + "/pulls/" + strconv.Itoa(t.Number) + "/reviews?per_page=100"
	if err := ghJSON(ctx, &pages, "api", "--hostname", "github.com", "--paginate", "--slurp", path); err != nil {
		return nil, err
	}
	if len(pages) == 0 {
		return nil, fmt.Errorf("GitHub did not return a review page")
	}
	items := append([]feedbackItem{}, threads...)
	for _, page := range pages {
		if page == nil {
			return nil, fmt.Errorf("GitHub returned an incomplete review page")
		}
		for _, review := range page {
			if strings.TrimSpace(review.Body) == "" || review.State == "PENDING" || review.State == "DISMISSED" {
				continue
			}
			items = append(items, feedbackItem{ID: review.ID, Kind: "review", URL: review.URL,
				Comments: []feedbackComment{{ID: review.ID, URL: review.URL, Body: review.Body}}})
		}
	}
	seen := make(map[string]bool)
	for _, item := range items {
		if item.ID == "" || item.URL == "" || seen[item.ID] {
			return nil, fmt.Errorf("GitHub returned missing or duplicate feedback identities")
		}
		seen[item.ID] = true
	}
	body, err := json.Marshal(items)
	if err != nil || len(items) > maxFeedback || len(body) > maxFeedbackBytes {
		return nil, fmt.Errorf("complete review feedback exceeds the repair input limit")
	}
	// Run input hashes and event storage must see the same credential-free value.
	redacted := utils.RedactSecrets(string(body))
	if len(redacted) > maxFeedbackBytes {
		return nil, fmt.Errorf("cannot safely redact review feedback")
	}
	if err := json.Unmarshal([]byte(redacted), &items); err != nil {
		return nil, fmt.Errorf("cannot restore redacted review feedback: %w", err)
	}
	return items, nil
}
