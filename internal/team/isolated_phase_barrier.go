package team

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/kjelly/hufu/internal/fsutil"
	"github.com/kjelly/hufu/internal/workspace/versionstore"
)

// Project exclusion covers discovery through the end of the copy. A process
// crash releases the lock, so a durable barrier also fences later readers.
// Required mode already owns this lock for the lifetime of the invocation.
func (v WorkspaceVersionContext) phaseLock(subject, control string) (*versionstore.ProjectLock, error) {
	if !v.Active() || subject != v.SubjectRoot || control != v.ControlRoot || v.Required() && !v.HoldsProjectLock {
		return nil, versionstore.ErrVersionedWorkspaceUnresolved
	}
	if err := versionstore.CheckSubjectIdentity(subject, v.SubjectIdentity); err != nil {
		return nil, err
	}
	if v.Required() {
		return nil, nil
	}
	return versionstore.TryLockProject(v.StateDir, versionstore.LockOwner{WorkspaceID: v.WorkspaceID, Operation: "isolated phase"})
}

func (v WorkspaceVersionContext) phaseBarrierPath() string {
	return filepath.Join(versionstore.StorageRoot(v.StateDir), "phase-publish-"+versionstore.SubjectKey(v.SubjectRoot)+".json")
}

var errPhasePending = fmt.Errorf("%w: isolated phase publish pending", versionstore.ErrWorkspaceRecoveryRequired)

func (v WorkspaceVersionContext) checkPhaseBarrier() error {
	_, err := os.Lstat(v.phaseBarrierPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return errors.Join(errPhasePending, err)
}

func (c *Coordinator) phaseReadLock(subject, control string) (*versionstore.ProjectLock, error) {
	v := c.session.WorkspaceVersion
	lock, err := v.phaseLock(subject, control)
	if err != nil {
		return nil, err
	}
	if err := v.checkPhaseRead(c.eventStore); err != nil {
		return nil, errors.Join(err, lock.Close())
	}
	return lock, nil
}

// Only events can prove progress. A missing marker must not turn a
// partially applied subject into an admissible baseline or checkpoint.
func (v WorkspaceVersionContext) checkPhaseRead(store *EventStore) error {
	if err := v.checkPhaseBarrier(); err != nil || store == nil {
		return err
	}
	groups, err := storedPhasePublications(store)
	if err != nil {
		return errors.Join(errPhasePending, err)
	}
	for _, p := range groups {
		if !p.settled() {
			return errPhasePending
		}
	}
	return nil
}

func storedPhasePublications(store *EventStore) (map[string]*phasePublication, error) {
	// Avoid copying terminal payloads in ordinary sessions.
	events, err := store.QueryEvents(EventQuery{Types: []string{string(EventPhasePublishIntent), string(EventPhasePublished)}})
	if err != nil || len(events) == 0 {
		return nil, err
	}
	events, err = store.QueryEvents(EventQuery{Types: []string{string(EventPhasePublishIntent), string(EventPhasePathStarted), string(EventPhasePublished), string(EventTaskCompleted)}})
	if err != nil {
		return nil, err
	}
	return phasePublications(events)
}

type phaseBarrier struct {
	Intent string
}

func (b phaseBarrier) persist(v WorkspaceVersionContext) error {
	data, err := json.Marshal(b)
	if err != nil {
		return err
	}
	return fsutil.AtomicCreateFile(v.phaseBarrierPath(), data, 0600)
}

func (v WorkspaceVersionContext) readPhaseBarrier() (phaseBarrier, error) {
	var b phaseBarrier
	data, err := os.ReadFile(v.phaseBarrierPath())
	if err != nil {
		return b, err
	}
	if json.Unmarshal(data, &b) != nil || !validCollectionDigest(b.Intent) {
		return b, errContributionEvidence
	}
	return b, nil
}

func (v WorkspaceVersionContext) releasePhaseBarrier() error {
	if err := os.Remove(v.phaseBarrierPath()); err != nil {
		return err
	}
	return fsutil.SyncDir(versionstore.StorageRoot(v.StateDir))
}

func (c *Coordinator) reconcilePhasePublish(ctx context.Context) error {
	v := c.session.WorkspaceVersion
	if !v.Active() || v.checkPhaseBarrier() == nil {
		groups, err := storedPhasePublications(c.eventStore)
		if err != nil {
			return err
		}
		for _, p := range groups {
			if !p.settled() {
				return errPhasePending
			}
		}
		return nil
	}
	if !c.workspaceRecoveryMu.TryLock() {
		return versionstore.ErrVersionOperationInProgress
	}
	defer c.workspaceRecoveryMu.Unlock()
	lock, err := v.phaseLock(c.projectDir, c.session.Workspace)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	// Another process can have advanced the journal since this handle
	// opened. Refresh under exclusion before trusting a path position.
	if err := c.eventStore.VerifyHashChain(); err != nil {
		return errors.Join(errPhasePending, err)
	}
	groups, err := storedPhasePublications(c.eventStore)
	if err != nil {
		return errors.Join(errPhasePending, err)
	}
	b, err := v.readPhaseBarrier()
	if err != nil {
		return errors.Join(errPhasePending, err)
	}
	for id, p := range groups {
		if !p.settled() && id != b.Intent {
			return errPhasePending
		}
	}
	p := groups[b.Intent]
	if p == nil || p.Branch != c.activeBranchID() || p.Branch != effectiveBranchID(c.eventStore.BranchID()) || p.Subject != versionstore.SubjectKey(v.SubjectRoot) || p.Workspace != v.WorkspaceID {
		return errPhasePending
	}
	return c.finishPhasePublish(context.WithoutCancel(ctx), p)
}
