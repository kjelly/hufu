package team

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/kjelly/hufu/internal/toolpolicy"
)

var (
	ErrTaskAuthorization      = errors.New("invalid task authorization or transition")
	ErrTaskAuthorizationIndex = errors.New("task authorization index disagrees with journal")
)

type TaskAuthorizationAction string

const (
	TaskGrant           TaskAuthorizationAction = "grant"
	TaskRefusal         TaskAuthorizationAction = "refuse"
	TaskApproval        TaskAuthorizationAction = "approve_once"
	TaskRevocation      TaskAuthorizationAction = "revoke"
	TaskConsumption     TaskAuthorizationAction = "consume"
	taskPending         TaskAuthorizationAction = "dispatch"
	taskSettled         TaskAuthorizationAction = "settle"
	taskEvaluationError TaskAuthorizationAction = "evaluation_error"
)

// TaskAuthorizationTarget comes from the trusted adapter. Family is stable
// across attempts. Trace IDs and model identity never select a decision.
type TaskAuthorizationTarget struct {
	Family    string
	Operation toolpolicy.Operation
}

// authorizationWorkspace identifies the workspace by the database file its
// path resolves to. An alias must not hide a refusal or an imported grant.
func authorizationWorkspace(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("resolve authorization workspace: %w", err)
	}
	return authorizationDigest(resolved), nil
}

func (es *EventStore) authorizationScope(target TaskAuthorizationTarget) (string, error) {
	op := target.Operation
	scope := op.Scope()
	for _, field := range []string{target.Family, scope.Subject, scope.LogicalTool, scope.PolicyVersion} {
		if strings.TrimSpace(field) == "" {
			return "", ErrTaskAuthorization
		}
	}
	workspace, err := authorizationWorkspace(es.path)
	if err != nil {
		return "", err
	}
	// Fingerprint already includes subject and policy. Frame each additional
	// component at fixed width so arbitrary identifiers cannot alias.
	targetDigest := authorizationDigest(authorizationDigest(target.Family) + fmt.Sprintf("%x", op.Fingerprint()))
	return workspace + ":" + targetDigest, nil
}

// Only the trusted adapter in this package can select an issuer. Neither
// deserializing a change nor a caller outside team can supply this field.
type authorizationIssuer uint8

const (
	operatorSetting authorizationIssuer = iota + 1
	trustedApproval
	runtimeSpend
)

func (issuer authorizationIssuer) source() string {
	switch issuer {
	case operatorSetting:
		return "operator"
	case trustedApproval:
		return "approval"
	case runtimeSpend:
		return "runtime"
	}
	return ""
}

// TaskAuthorizationChange is trusted input, never a model-facing schema.
// ID identifies the original decision, including on consume and revoke.
// The caller must authenticate the source and reuse its stable ID on retry.
type TaskAuthorizationChange struct {
	ID      string
	Action  TaskAuthorizationAction
	issuer  authorizationIssuer
	Expires time.Time
}

type taskAuthorization struct {
	Version  int                     `json:"version"`
	Scope    string                  `json:"scope"`
	Decision string                  `json:"decision"`
	Action   TaskAuthorizationAction `json:"action"`
	Source   string                  `json:"source"`
	Reason   string                  `json:"reason"`
	Expires  time.Time               `json:"expires,omitzero"`
}

func authorizationDigest(id string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(id))) }

func (es *EventStore) RecordTaskAuthorization(ctx context.Context, target TaskAuthorizationTarget, change TaskAuthorizationChange) error {
	scope, err := es.authorizationScope(target)
	if err != nil {
		return err
	}
	if strings.TrimSpace(change.ID) == "" {
		return ErrTaskAuthorization
	}
	a := taskAuthorization{Version: 1, Scope: scope, Decision: authorizationDigest(change.ID), Action: change.Action, Source: change.issuer.source(), Expires: change.Expires.UTC()}
	return es.appendTaskAuthorization(ctx, a, nil)
}

func (es *EventStore) appendTaskAuthorization(ctx context.Context, a taskAuthorization, check func(context.Context, *sql.Tx) error) error {
	a.Reason = a.reasonCode()
	if a.Reason == "" {
		return ErrTaskAuthorization
	}
	payload, err := json.Marshal(a)
	if err != nil {
		return fmt.Errorf("encode task authorization: %w", err)
	}
	// No generic idempotency key: replay of a spend must fail, never
	// return the previous successful append to a second caller.
	event := RunEvent{Type: string(EventTaskAuthorization), Actor: "runtime", Payload: payload}
	_, err = es.appendEventsWithProjection(ctx, []RunEvent{event}, nil, check)
	return err
}

func (a taskAuthorization) reasonCode() string {
	if a.Source == "runtime" && a.Expires.IsZero() {
		switch a.Action {
		case TaskRefusal:
			return "policy_denied"
		case taskPending:
			return "outcome_pending"
		case taskSettled:
			return "outcome_known"
		case taskEvaluationError:
			return "evaluation_failed"
		case TaskConsumption:
			return "single_use"
		}
	}
	if a.Action == TaskRefusal && !a.Expires.IsZero() {
		return ""
	}
	switch a.Action {
	case TaskGrant, TaskRefusal, TaskApproval:
		switch a.Source {
		case "operator":
			return "explicit_setting"
		case "approval":
			return "trusted_response"
		}
	case TaskRevocation:
		if a.Source == "operator" && a.Expires.IsZero() {
			return "withdrawn"
		}
	}
	return ""
}

func decodeTaskAuthorization(event RunEvent) (taskAuthorization, error) {
	var a taskAuthorization
	if err := json.Unmarshal(event.Payload, &a, json.RejectUnknownMembers(true)); err != nil {
		return a, fmt.Errorf("%w: malformed payload", ErrTaskAuthorization)
	}
	workspace, target, _ := strings.Cut(a.Scope, ":")
	if event.SchemaVersion != eventStoreSchemaVersion || event.Actor != "runtime" || event.IdempotencyKey != "" ||
		a.Version != 1 || !historicalGrantSHA256(workspace) || !historicalGrantSHA256(target) || !historicalGrantSHA256(a.Decision) ||
		a.Reason == "" || a.Reason != a.reasonCode() {
		return a, ErrTaskAuthorization
	}
	if _, err := time.Parse(time.RFC3339Nano, event.Timestamp); err != nil {
		return a, ErrTaskAuthorization
	}
	return a, nil
}

type authorizationHead struct {
	taskAuthorization
	eventID, hash string
}

func (a taskAuthorization) active(at time.Time) bool {
	return a.Action != "" && a.Action != TaskConsumption && a.Action != TaskRevocation && a.Action != taskSettled && a.Action != taskEvaluationError && (a.Expires.IsZero() || at.Before(a.Expires))
}

type authorizationHistory struct {
	heads    map[string]authorizationHead
	issued   map[string]bool
	failures map[string]int
}

func newAuthorizationHistory() authorizationHistory {
	return authorizationHistory{heads: make(map[string]authorizationHead), issued: make(map[string]bool), failures: make(map[string]int)}
}

func replayTaskAuthorizations(events []RunEvent) (authorizationHistory, error) {
	h := newAuthorizationHistory()
	for _, event := range events {
		if event.Type == string(EventTaskAuthorization) {
			if _, err := h.apply(event); err != nil {
				return h, err
			}
		}
	}
	return h, nil
}

func (h authorizationHistory) apply(event RunEvent) (authorizationHead, error) {
	a, err := decodeTaskAuthorization(event)
	if err != nil {
		return authorizationHead{}, err
	}
	at, _ := time.Parse(time.RFC3339Nano, event.Timestamp)
	prior := h.heads[a.Scope]
	switch a.Action {
	case taskSettled:
		if prior.Action != taskPending || prior.Decision != a.Decision {
			return authorizationHead{}, ErrTaskAuthorization
		}
	case taskEvaluationError:
		if prior.active(at) || h.failures[a.Scope] >= maxOperationFailures {
			return authorizationHead{}, ErrTaskAuthorization
		}
		h.failures[a.Scope]++
	case TaskRevocation, TaskConsumption:
		if prior.Source == "runtime" {
			return authorizationHead{}, ErrTaskAuthorization
		}
		if prior.Decision != a.Decision || !prior.active(at) || (a.Action == TaskConsumption && prior.Action != TaskApproval) {
			return authorizationHead{}, ErrTaskAuthorization
		}
	default:
		// Refusal can narrow an existing grant. Replacing a live refusal
		// or issuing a second grant requires explicit revocation first.
		workspace, _, _ := strings.Cut(a.Scope, ":")
		key := workspace + ":" + a.Decision
		if h.issued[key] || !a.active(at) || !canIssueAuthorization(prior.taskAuthorization, a, at) {
			return authorizationHead{}, ErrTaskAuthorization
		}
		h.issued[key] = true
	}
	h.heads[a.Scope] = authorizationHead{a, event.ID, event.Hash}
	return h.heads[a.Scope], nil
}

func canIssueAuthorization(prior, next taskAuthorization, at time.Time) bool {
	if !prior.active(at) {
		return true
	}
	if next.Action != TaskRefusal || prior.Action == taskPending {
		return false
	}
	// A hard policy refusal can only tighten a previous human refusal.
	return prior.Action != TaskRefusal || (prior.Source == "approval" && next.Source == "runtime")
}
