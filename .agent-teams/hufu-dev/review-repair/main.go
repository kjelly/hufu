package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
)

const (
	repository       = "kjelly/hufu"
	localOperation   = "local_development"
	repairOperation  = "repair_review"
	version          = "hufu-dev-review-v1"
	maxFeedback      = 64
	maxFeedbackBytes = 60 << 10
)

type request struct {
	Type           string          `json:"type"`
	CandidateValue json.RawMessage `json:"candidate_value"`
	ExplicitValue  json.RawMessage `json:"explicit_value"`
	Preview        bool            `json:"preview"`
	NoNet          bool            `json:"no_net"`
}

type target struct {
	Operation  string `json:"operation"`
	Repository string `json:"repository,omitempty"`
	Number     int    `json:"number,omitempty"`
}

func (t target) validate() error {
	switch t.Operation {
	case localOperation:
		if t.Repository == "" && t.Number == 0 {
			return nil
		}
	case repairOperation:
		if t.Repository == repository && t.Number > 0 && t.Number <= 2147483647 {
			return nil
		}
	}
	return fmt.Errorf("provide one kjelly/hufu PR number or GitHub PR URL to repair review feedback")
}

type lookupResult struct {
	Status     string         `json:"status"`
	Version    string         `json:"resolver_version"`
	Value      *reviewRequest `json:"value,omitempty"`
	Diagnostic string         `json:"diagnostic,omitempty"`
}

type reviewRequest struct {
	Operation  string          `json:"operation"`
	Repository string          `json:"repository,omitempty"`
	Number     int             `json:"number,omitempty"`
	Head       string          `json:"head,omitempty"`
	Base       string          `json:"base,omitempty"`
	Feedback   *[]feedbackItem `json:"feedback,omitempty"`
}

func resolve(ctx context.Context, req request, project string) lookupResult {
	explicit := len(req.ExplicitValue) != 0 && !bytes.Equal(req.ExplicitValue, []byte("null"))
	if req.Preview && !explicit {
		return lookupResult{Status: "no_match", Version: version}
	}
	input := req.ExplicitValue
	if !explicit {
		input = req.CandidateValue
	}
	var t target
	if err := json.Unmarshal(input, &t); err != nil {
		return lookupResult{Status: "invalid", Version: version, Diagnostic: "choose ordinary development or provide one PR to repair"}
	}
	if !explicit && t.Operation == repairOperation {
		if t.Repository == "" || strings.EqualFold(t.Repository, repository) {
			t.Repository = repository
		}
	}
	if err := t.validate(); err != nil {
		return lookupResult{Status: "invalid", Version: version, Diagnostic: err.Error()}
	}
	value := reviewRequest{Operation: t.Operation, Repository: t.Repository, Number: t.Number}
	if t.Operation == repairOperation && explicit {
		return lookupResult{Status: "invalid", Version: version, Diagnostic: "request review repair in the prompt so Hufu can verify the GitHub evidence"}
	}
	if t.Operation == repairOperation {
		if req.NoNet {
			return lookupResult{Status: "invalid", Version: version, Diagnostic: "review repair requires read access to GitHub"}
		}
		if err := value.collect(ctx, project, t); err != nil {
			return lookupResult{Status: "invalid", Version: version, Diagnostic: err.Error()}
		}
	}
	return lookupResult{Status: "matched", Version: version, Value: &value}
}

func (r *reviewRequest) collect(ctx context.Context, project string, t target) error {
	rev, err := t.readRevision(ctx)
	if err != nil {
		return err
	}
	if err := verifyCheckout(ctx, project, rev.Head); err != nil {
		return err
	}
	items, err := t.readFeedback(ctx)
	if err != nil {
		return err
	}
	current, err := t.readRevision(ctx)
	if err != nil {
		return err
	}
	if current != rev {
		return fmt.Errorf("the PR revision changed while collecting review feedback")
	}
	if err := verifyCheckout(ctx, project, rev.Head); err != nil {
		return err
	}
	r.Head, r.Base, r.Feedback = rev.Head, rev.Base, &items
	return nil
}

// Run resolves a model-selected operation and reads hosted evidence without modifying the checkout.
func Run(ctx context.Context, input io.Reader, output io.Writer) error {
	var req request
	if err := json.NewDecoder(input).Decode(&req); err != nil {
		return err
	}
	if req.Type != "resolve_run_input" {
		return fmt.Errorf("unsupported review repair request type %q", req.Type)
	}
	return json.NewEncoder(output).Encode(resolve(ctx, req, os.Getenv("HUFU_REPOSITORY")))
}
