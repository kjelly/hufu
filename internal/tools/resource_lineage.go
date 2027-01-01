//go:build linux || darwin

package tools

import (
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/kjelly/hufu/internal/lineage"
)

type resourceLineageKey struct{}

// The invocation may share observations across delegates. These are possible
// inputs, never proof that a model used only these inputs. Model-produced
// outputs therefore keep the conservative zero labels even on overflow.
type resourceLineage struct {
	store  lineage.Store
	mu     sync.Mutex
	inputs []lineage.Version
}

func WithResourceLineage(ctx context.Context, store lineage.Store) context.Context {
	return context.WithValue(ctx, resourceLineageKey{}, &resourceLineage{store: store})
}

func resources(ctx context.Context) *resourceLineage {
	r, _ := ctx.Value(resourceLineageKey{}).(*resourceLineage)
	return r
}

func (r *resourceLineage) remember(v lineage.Version) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !slices.Contains(r.inputs, v) && len(r.inputs) < lineage.MaxSources {
		r.inputs = append(r.inputs, v)
	}
}

func trackResourceInputs(ctx context.Context) bool {
	return resources(ctx) != nil && OperationPolicyEnabled(ctx)
}

func observeResource(ctx context.Context, kind lineage.Kind, id string, digest [sha256.Size]byte) {
	if !trackResourceInputs(ctx) {
		return
	}
	r := resources(ctx)
	if v, err := r.store.Version(kind, id, digest); err == nil {
		r.remember(v)
	}
}

// RecordManagedResult is called by trusted adapters after the actual write,
// before hooks or model text can reinterpret its outcome.
func RecordManagedResult(ctx context.Context, kind lineage.Kind, id string, digest [sha256.Size]byte, outcome lineage.Outcome) error {
	if !trackResourceInputs(ctx) || outcome == lineage.Denied {
		return nil
	}
	r := resources(ctx)
	target, err := r.store.Version(kind, id, digest)
	if err == nil {
		r.mu.Lock()
		sources := slices.Clone(r.inputs)
		r.mu.Unlock()
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		err = r.store.Record(writeCtx, lineage.Result{Target: target, Outcome: outcome, Sources: sources})
	}
	if err != nil {
		return errors.New("operation_lineage_error")
	}
	if outcome == lineage.Confirmed {
		r.remember(target)
	}
	return nil
}

func recordFileResult(ctx context.Context, path, content string, partial bool) error {
	if !trackResourceInputs(ctx) {
		return nil
	}
	outcome := lineage.Confirmed
	if partial {
		outcome = lineage.Partial
	}
	return RecordManagedResult(ctx, lineage.File, canonicalPathForAuthorization(path), sha256.Sum256([]byte(content)), outcome)
}
