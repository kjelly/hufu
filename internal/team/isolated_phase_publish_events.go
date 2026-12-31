package team

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/kjelly/hufu/internal/workspace/versionstore"
)

// The event store authenticates the handoff across restarts. Store hashes of
// the accepted checks and reviews, never verifier output or workspace bytes.
type phasePublishIntent struct {
	Version                                                int
	Subject, Workspace, World, Delta, Manifest             string
	Run, Branch, Baseline, Candidate, Contract, Acceptance string
	Phase                                                  Phase
	Revision, Changes                                      int
	Writers                                                []contributionEvidence
	Reviews                                                map[string]string
	Occurrences                                            map[string]int
}

type phasePublishRecord struct {
	ID        string
	Position  int                 `json:",omitempty"`
	Intent    *phasePublishIntent `json:",omitempty"`
	Candidate string              `json:",omitempty"`
}

func (i *phasePublishIntent) id() string {
	body, _ := json.Marshal(i)
	return sha256HexBytes(body)
}

func (i *phasePublishIntent) valid() bool {
	if i.Version != 1 || i.Changes < 0 || i.Changes > attemptWorkspaceMaxChanges || i.Branch == "" || i.Run == "" || i.Phase == "" || i.Workspace == "" ||
		!filepath.IsLocal(i.World) || filepath.Base(i.World) != i.World || i.World == "." || len(i.Writers) == 0 ||
		len(i.Occurrences) != len(i.Writers)+len(i.Reviews) {
		return false
	}
	for _, d := range []string{i.Subject, i.Delta, i.Manifest, i.Baseline, i.Candidate, i.Contract, i.Acceptance} {
		if !validCollectionDigest(d) {
			return false
		}
	}
	last := ""
	for _, w := range i.Writers {
		if w.TaskID <= last || w.BranchID != i.Branch || w.RunID == "" || w.Attempt < 1 || i.Occurrences[w.TaskID] < 1 || i.Reviews[w.TaskID] != "" {
			return false
		}
		last = w.TaskID
	}
	for id, d := range i.Reviews {
		if i.Occurrences[id] < 1 || !validCollectionDigest(d) {
			return false
		}
	}
	return true
}

func (r phasePublishRecord) key(kind string) string {
	key := kind + ":" + r.ID
	if r.Position > 0 {
		key += fmt.Sprintf(":%d", r.Position)
	}
	return key
}

func decodePhasePublish(ev RunEvent) (phasePublishRecord, error) {
	var r phasePublishRecord
	if json.Unmarshal(ev.Payload, &r) != nil || ev.Actor != "runtime" || ev.BranchID == "" || ev.RunID == "" || !validCollectionDigest(r.ID) || ev.IdempotencyKey != r.key(ev.Type) {
		return r, errContributionEvidence
	}
	if ev.Type == string(EventPhasePathStarted) {
		if r.Position < 1 || r.Intent != nil || r.Candidate != "" {
			return r, errContributionEvidence
		}
	} else if r.Position != 0 {
		return r, errContributionEvidence
	} else if ev.Type == string(EventPhasePublished) {
		if r.Intent != nil || !validCollectionDigest(r.Candidate) {
			return r, errContributionEvidence
		}
	} else if i := r.Intent; i == nil || r.Candidate != "" || !i.valid() || i.id() != r.ID || i.Run != ev.RunID || i.Branch != ev.BranchID {
		return r, errContributionEvidence
	}
	return r, nil
}

func (c *Coordinator) recordPhasePublish(ctx context.Context, i *phasePublishIntent, kind EventType, position int) error {
	r := phasePublishRecord{ID: i.id(), Position: position}
	switch kind {
	case EventPhasePublishIntent:
		r.Intent = i
	case EventPhasePublished:
		r.Candidate = i.Candidate
	}
	body, err := json.Marshal(r)
	if err != nil {
		return err
	}
	ev, err := c.EventJournal().Append(ctx, RunEvent{Type: string(kind), Actor: "runtime", BranchID: i.Branch, IdempotencyKey: r.key(string(kind)), Payload: body})
	if err != nil {
		return err
	}
	stored, err := decodePhasePublish(ev)
	if err != nil || ev.Type != string(kind) || ev.BranchID != i.Branch || !sameCanonicalEvidence(stored, r) {
		return ErrEventBatchConflict
	}
	return nil
}

type phasePublication struct {
	*phasePublishIntent
	published bool
	started   int
	completed map[string]bool
}

func (p *phasePublication) settled() bool {
	return p.published && len(p.completed) == len(p.Writers)
}

// Read globally before branch filtering or orphan removal. A fork cannot
// inherit permission to finish the original branch's mutation.
func phasePublications(events []RunEvent) (map[string]*phasePublication, error) {
	groups := map[string]*phasePublication{}
	for _, ev := range events {
		switch EventType(ev.Type) {
		case EventPhasePublishIntent, EventPhasePathStarted, EventPhasePublished:
			r, err := decodePhasePublish(ev)
			if err != nil {
				return nil, err
			}
			p := groups[r.ID]
			if r.Intent != nil {
				if p != nil {
					return nil, errContributionEvidence
				}
				groups[r.ID] = &phasePublication{phasePublishIntent: r.Intent, completed: map[string]bool{}}
			} else if p == nil || p.published || p.Branch != ev.BranchID {
				return nil, errContributionEvidence
			} else if r.Position > 0 {
				if r.Position != p.started+1 || r.Position > p.Changes {
					return nil, errContributionEvidence
				}
				p.started = r.Position
			} else {
				if p.started != p.Changes || p.Candidate != r.Candidate {
					return nil, errContributionEvidence
				}
				p.published = true
			}
		case EventTaskCompleted:
			if len(groups) == 0 {
				continue
			}
			var terminal struct {
				ID      string            `json:"phase_publish_id"`
				Receipt *ExecutionReceipt `json:"execution_receipt"`
			}
			if json.Unmarshal(ev.Payload, &terminal) != nil || terminal.ID == "" {
				continue
			}
			p := groups[terminal.ID]
			if p == nil || !p.published || p.Branch != effectiveEventBranchID(ev) || terminal.Receipt == nil {
				return nil, errContributionEvidence
			}
			raw, err := json.Marshal(terminal.Receipt)
			if err != nil {
				return nil, err
			}
			for _, w := range p.Writers {
				if ev.TaskID == w.TaskID && sha256HexBytes(raw) == w.ReceiptSHA256 {
					p.completed[w.TaskID] = true
				}
			}
			if !p.completed[ev.TaskID] {
				return nil, errContributionEvidence
			}
		}
	}
	return groups, nil
}

func (c *Coordinator) phaseWriter(item *TodoItem) bool {
	if item == nil || item.SideEffect != SideEffectWorkspaceWrite || c.session == nil {
		return false
	}
	if item.WorkerWorkspace != nil && item.WorkerWorkspace.Integrate == integrateOnPhaseVerified {
		return true
	}
	spec := workerWorkspaceSpecFor(c.session, sessionAgentDef(c.session, item.Agent))
	return spec != nil && spec.Integrate == integrateOnPhaseVerified
}

// Check both the ordinary terminal transition and the final outcome. A
// replayed done status alone is insufficient evidence of a group publish.
func (c *Coordinator) requirePhasePublication(ctx context.Context, items []*TodoItem, publishID string) error {
	var groups map[string]*phasePublication
	for _, item := range items {
		if !c.phaseWriter(item) {
			continue
		}
		if groups == nil {
			if c.eventStore == nil {
				return errContributionEvidence
			}
			events, err := c.eventStore.ReadEvents()
			if err != nil {
				return err
			}
			groups, err = phasePublications(events)
			if err != nil {
				return err
			}
		}
		stage, err := c.lookupContribution(ctx, item)
		if err != nil || stage == nil {
			return errors.Join(errContributionEvidence, err)
		}
		found := false
		for _, p := range groups {
			if !p.published || p.Branch != c.activeBranchID() || p.Subject != versionstore.SubjectKey(c.projectDir) || p.Workspace != c.session.WorkspaceVersion.WorkspaceID || p.Phase != item.Phase {
				continue
			}
			if publishID != "" && publishID != p.id() || publishID == "" && (!p.settled() || item.Status != TaskDone) {
				continue
			}
			for _, w := range p.Writers {
				if w == stage.contributionEvidence {
					if err := c.checkPublishMembers(ctx, p); err != nil {
						return err
					}
					found = true
				}
			}
		}
		if !found {
			return fmt.Errorf("phase writer %s lacks a durable publication: %w", item.ID, errContributionEvidence)
		}
	}
	return nil
}
