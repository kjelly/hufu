// Package lineage keeps bounded provenance for managed resource versions.
// It accepts results from trusted adapters only. No record grants authority.
package lineage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/kjelly/hufu/internal/runtimestore"
)

type Kind uint8

const (
	File Kind = iota + 1
	Artifact
	Summary
)

// Version identifies exact bytes at a canonical resource in one workspace.
// Only opaque identifiers and the kind are persisted.
type Version struct {
	Workspace [sha256.Size]byte
	Kind      Kind
	ID        [sha256.Size]byte
}

type Trust uint8

const (
	Untrusted Trust = iota
	Trusted
)

type Sensitivity uint8

const (
	Sensitive Sensitivity = iota
	Public
)

// Labels has a conservative zero value. Each dimension tightens independently.
type Labels struct {
	Trust       Trust
	Sensitivity Sensitivity
}

func (l Labels) merge(other Labels) Labels {
	return Labels{min(l.Trust, other.Trust), min(l.Sensitivity, other.Sensitivity)}
}

type Outcome uint8

const (
	Unknown Outcome = iota
	Partial
	Denied
	Confirmed
)

// Result describes one observed target. Supply all exact inputs for a
// derivation. Use zero Labels when their relationship is uncertain.
// A confirmed result can reconcile an earlier uncertain result.
type Result struct {
	Target  Version
	Outcome Outcome
	Labels  Labels
	Sources []Version
}

type State uint8

const (
	Missing State = iota
	Pending
	Verified
)

type Entry struct {
	State   State
	Labels  Labels
	Sources []Version
}

// Store is independent of session and task authorization. Recompute Version
// from freshly verified bytes before revalidation across sessions.
type Store interface {
	Version(kind Kind, canonicalID string, digest [sha256.Size]byte) (Version, error)
	Record(context.Context, Result) error
	Revalidate(context.Context, Version) (Entry, error)
	// Prune keeps the most recently recorded versions. Zero clears all.
	Prune(ctx context.Context, keep int) error
}

const (
	maxVersions = 256
	// MaxSources bounds the inputs retained per resource version.
	MaxSources = 16
)

var errInvalid = errors.New("invalid resource lineage")

type workspaceStore struct {
	db       *runtimestore.Store
	scope    [sha256.Size]byte
	document string
}

// New borrows the workspace's runtime store. A copied database must not
// provide evidence in a different workspace, even for identical bytes.
func New(db *runtimestore.Store) (Store, error) {
	path, err := filepath.EvalSymlinks(db.Path())
	if err != nil {
		return nil, fmt.Errorf("resolve lineage workspace: %w", err)
	}
	scope := sha256.Sum256([]byte(path))
	return &workspaceStore{db: db, scope: scope, document: fmt.Sprintf("resource_lineage/v1/%x", scope)}, nil
}

func (s *workspaceStore) Version(kind Kind, id string, digest [sha256.Size]byte) (Version, error) {
	if kind < File || kind > Summary || id == "" || digest == [sha256.Size]byte{} {
		return Version{}, errInvalid
	}
	// Fixed-width digest followed by the resource identifier.
	h := sha256.New()
	h.Write(digest[:])
	h.Write([]byte(id))
	return Version{Workspace: s.scope, Kind: kind, ID: [sha256.Size]byte(h.Sum(nil))}, nil
}

func (s *workspaceStore) valid(v Version) bool {
	return v.Workspace == s.scope && v.Kind >= File && v.Kind <= Summary && v.ID != [sha256.Size]byte{}
}

// A pending outcome fences any previous observation without inventing
// a successful write or discarding its restrictions.
type observation struct {
	Target    Version
	Pending   bool
	Confirmed *derivation
}

type derivation struct {
	Labels  Labels
	Sources []Version
}

type history []observation

func (s *workspaceStore) load(ctx context.Context, q runtimestore.Queryer) (history, error) {
	body, ok, err := runtimestore.GetDocument(ctx, q, s.document)
	if err != nil || !ok {
		return nil, err
	}
	var h history
	if json.Unmarshal(body, &h, json.RejectUnknownMembers(true)) != nil || h == nil || len(h) > maxVersions {
		return nil, errInvalid
	}
	seen := make(map[Version]bool, len(h))
	for _, o := range h {
		if !s.valid(o.Target) || seen[o.Target] || (!o.Pending && o.Confirmed == nil) {
			return nil, errInvalid
		}
		seen[o.Target] = true
		if d := o.Confirmed; d != nil && !s.validDerivation(*d) {
			return nil, errInvalid
		}
	}
	return h, nil
}

func (s *workspaceStore) validDerivation(d derivation) bool {
	if d.Labels.Trust > Trusted || d.Labels.Sensitivity > Public || len(d.Sources) > MaxSources {
		return false
	}
	for _, v := range d.Sources {
		if !s.valid(v) {
			return false
		}
	}
	return true
}

func (s *workspaceStore) update(ctx context.Context, keep int, change func(history) (history, error)) error {
	return s.db.WithTx(ctx, func(tx *sql.Tx) error {
		h, err := s.load(ctx, tx)
		if err != nil {
			return err
		}
		if change != nil {
			h, err = change(h)
			if err != nil {
				return err
			}
		}
		if keep == 0 {
			return runtimestore.DeleteDocument(ctx, tx, s.document)
		}
		if len(h) > keep {
			h = h.retain(keep)
		}
		body, err := json.Marshal(h)
		if err != nil {
			return err
		}
		return runtimestore.PutDocument(ctx, tx, s.document, body)
	})
}

// Freeze the restriction at each cut edge. A later observation of the
// evicted version cannot reconstruct the inputs that have been forgotten.
func (h history) retain(keep int) history {
	retained := h[len(h)-keep:]
	present := make(map[Version]bool, keep)
	for _, o := range retained {
		present[o.Target] = true
	}
	for _, o := range retained {
		if d := o.Confirmed; d != nil {
			for _, src := range d.Sources {
				if !present[src] {
					d.Labels = Labels{}
					break
				}
			}
		}
	}
	return retained
}

func (s *workspaceStore) Prune(ctx context.Context, keep int) error {
	if keep < 0 || keep > maxVersions {
		return errInvalid
	}
	return s.update(ctx, keep, nil)
}

func (s *workspaceStore) Record(ctx context.Context, r Result) error {
	if r.Outcome == Denied {
		return nil
	}
	if !s.valid(r.Target) || r.Outcome > Confirmed {
		return errInvalid
	}
	return s.update(ctx, maxVersions, func(h history) (history, error) {
		o := observation{Target: r.Target, Pending: r.Outcome != Confirmed}
		i := slices.IndexFunc(h, func(old observation) bool { return old.Target == r.Target })
		if i >= 0 {
			o.Confirmed = h[i].Confirmed
		}
		if !o.Pending {
			d := derivation{Labels: r.Labels, Sources: r.Sources}
			if !s.validDerivation(d) {
				return nil, errInvalid
			}
			d.Sources = slices.Clone(d.Sources)
			h.derive(&d, o)
			o.Confirmed = &d
		}
		if i >= 0 {
			h = slices.Delete(h, i, i+1)
		}
		return append(h, o), nil
	})
}

// Keep the strictest observed classification even if an input is later
// pruned or the same version is reported again with weaker labels.
func (h history) derive(d *derivation, o observation) {
	if o.Target.Kind == Summary && len(d.Sources) == 0 {
		d.Labels = Labels{}
	}
	if old := o.Confirmed; old != nil {
		d.Labels = d.Labels.merge(old.Labels)
		for _, v := range old.Sources {
			if !slices.Contains(d.Sources, v) {
				if len(d.Sources) == MaxSources {
					d.Labels = Labels{}
					break
				}
				d.Sources = append(d.Sources, v)
			}
		}
	}
	d.Labels = h.restrict(*d)
}

func (s *workspaceStore) Revalidate(ctx context.Context, v Version) (Entry, error) {
	if !s.valid(v) {
		return Entry{}, errInvalid
	}
	if err := s.db.CheckCurrent(); err != nil {
		return Entry{}, err
	}
	h, err := s.load(ctx, s.db.DB())
	if err != nil {
		return Entry{}, err
	}
	for _, o := range h {
		if o.Target != v {
			continue
		}
		if o.Pending {
			return Entry{State: Pending}, nil
		}
		d := o.Confirmed
		return Entry{State: Verified, Labels: h.restrict(*d), Sources: d.Sources}, nil
	}
	return Entry{}, nil
}

// Walk the retained edges as well as the saved labels. A source may have
// become pending, more restricted, or unavailable since the derivation.
func (h history) restrict(d derivation) Labels {
	if len(d.Sources) == 0 {
		return d.Labels
	}
	byVersion := make(map[Version]observation, len(h))
	for _, o := range h {
		byVersion[o.Target] = o
	}
	seen := make(map[Version]bool)
	stack := slices.Clone(d.Sources)
	for len(stack) > 0 {
		last := len(stack) - 1
		src := stack[last]
		stack = stack[:last]
		if seen[src] {
			continue
		}
		seen[src] = true
		o, ok := byVersion[src]
		if !ok || o.Pending {
			return Labels{}
		}
		d.Labels = d.Labels.merge(o.Confirmed.Labels)
		stack = append(stack, o.Confirmed.Sources...)
	}
	return d.Labels
}
