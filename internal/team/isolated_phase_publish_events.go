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
	Revision                                               int
	Writers                                                []contributionEvidence
	Reviews                                                map[string]string
	Occurrences                                            map[string]int
}

type phasePublishRecord struct {
	ID        string
	Intent    *phasePublishIntent `json:",omitempty"`
	Candidate string              `json:",omitempty"`
}

func (i *phasePublishIntent) id() string {
	body, _ := json.Marshal(i)
	return sha256HexBytes(body)
}

func (i *phasePublishIntent) valid() bool {
	if i.Version != 1 || i.Branch == "" || i.Run == "" || i.Phase == "" || i.Workspace == "" ||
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

func decodePhasePublish(ev RunEvent) (phasePublishRecord, error) {
	var r phasePublishRecord
	if json.Unmarshal(ev.Payload, &r) != nil || ev.Actor != "runtime" || ev.BranchID == "" || ev.RunID == "" || !validCollectionDigest(r.ID) || ev.IdempotencyKey != ev.Type+":"+r.ID {
		return r, errContributionEvidence
	}
	if ev.Type == string(EventPhasePublished) {
		if r.Intent != nil || !validCollectionDigest(r.Candidate) {
			return r, errContributionEvidence
		}
	} else if i := r.Intent; i == nil || r.Candidate != "" || !i.valid() || i.id() != r.ID || i.Run != ev.RunID || i.Branch != ev.BranchID {
		return r, errContributionEvidence
	}
	return r, nil
}

func (c *Coordinator) recordPhasePublish(ctx context.Context, i *phasePublishIntent, published bool) error {
	kind := EventPhasePublishIntent
	r := phasePublishRecord{ID: i.id(), Intent: i}
	if published {
		kind = EventPhasePublished
		r.Intent = nil
		r.Candidate = i.Candidate
	}
	body, err := json.Marshal(r)
	if err != nil {
		return err
	}
	ev, err := c.EventJournal().Append(ctx, RunEvent{Type: string(kind), Actor: "runtime", BranchID: i.Branch, IdempotencyKey: string(kind) + ":" + r.ID, Payload: body})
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
		case EventPhasePublishIntent, EventPhasePublished:
			r, err := decodePhasePublish(ev)
			if err != nil {
				return nil, err
			}
			p := groups[r.ID]
			if r.Intent != nil {
				if p != nil {
					return nil, errContributionEvidence
				}
				groups[r.ID] = &phasePublication{r.Intent, false, map[string]bool{}}
			} else {
				if p == nil || p.published || p.Branch != ev.BranchID || p.Candidate != r.Candidate {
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
