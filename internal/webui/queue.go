package webui

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/kjelly/hufu/internal/utils"
)

var (
	errDuplicateID = errors.New("task ID was used for another request")
	errQueuePaused = errors.New("previous Web task may still be running; see the hufu serve recovery instructions")
	errQueueFull   = errors.New("web task queue is full")
	errJobNotFound = errors.New("web task not found")
)

type jobQueue struct {
	ctx      context.Context
	store    *jobStore
	executor Executor
	clock    Clock
	limits   Limits
	legacy   []Job
	wake     chan struct{}
	done     chan struct{}

	// The scheduler and HTTP handlers serialize state transitions here.
	// Child calls and workspace inspection run outside the mutex.
	mu     sync.Mutex
	active *activeJob
	err    error // published before done closes
}

func newJobQueue(ctx context.Context, opts Options) (*jobQueue, error) {
	if opts.StateDir == "" || opts.ProjectRoot == "" || opts.Commands.Executor == nil {
		return nil, errors.New("web jobs require a state directory, project root and executor")
	}
	if opts.Clock == nil {
		opts.Clock = utcClock{}
	}
	opts.Limits = Limits{
		MaxPendingJobs:      cmp.Or(opts.Limits.MaxPendingJobs, 100),
		MaxTerminalJobs:     cmp.Or(opts.Limits.MaxTerminalJobs, 200),
		MaxQuotaWaitsPerJob: cmp.Or(opts.Limits.MaxQuotaWaitsPerJob, 8),
		MaxTotalQuotaWait:   cmp.Or(opts.Limits.MaxTotalQuotaWait, 24*time.Hour),
		LeaseRetryInterval:  cmp.Or(opts.Limits.LeaseRetryInterval, 30*time.Second),
	}
	if opts.Limits.MaxPendingJobs < 0 || opts.Limits.MaxTerminalJobs < 0 ||
		opts.Limits.MaxQuotaWaitsPerJob < 0 || opts.Limits.MaxTotalQuotaWait < 0 || opts.Limits.LeaseRetryInterval < 0 {
		return nil, errors.New("web job limits must be nonnegative")
	}
	store, err := openJobStore(ctx, opts)
	if err != nil {
		return nil, err
	}
	queue := &jobQueue{
		ctx: ctx, store: store, executor: opts.Commands.Executor, clock: opts.Clock, limits: opts.Limits,
		wake: make(chan struct{}, 1), done: make(chan struct{}),
	}
	if err := queue.reconcile(ctx, filepath.Join(opts.StateDir, store.projectHash+".json"), opts.Acknowledge); err != nil {
		return nil, errors.Join(err, store.db.Close())
	}
	go queue.schedule()
	return queue, nil
}

func (q *jobQueue) list(ctx context.Context) ([]Job, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	stored, err := q.store.selectJobs(ctx, " ORDER BY seq DESC")
	if err != nil {
		return nil, err
	}
	items := make([]Job, 0, len(stored)+len(q.legacy))
	seen := make(map[string]bool, len(stored)+len(q.legacy))
	for _, entry := range stored {
		if q.active != nil && q.active.seq == entry.seq {
			entry.Progress = cmp.Or(q.active.progress, entry.Progress)
		}
		items = append(items, entry.Job)
		seen[entry.ID] = true
	}
	for _, job := range q.legacy {
		if !seen[job.ID] {
			items = append(items, projectLegacyJob(job))
			seen[job.ID] = true
		}
	}
	return items, nil
}

func (q *jobQueue) submit(ctx context.Context, input Job) (Job, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if err := q.ctx.Err(); err != nil {
		return Job{}, fmt.Errorf("submit Web job: %w", err)
	}
	var job Job
	var inserted bool
	hash := webRequestHash(input.Team, input.Prompt)
	err := q.store.write(ctx, func(tx *sql.Tx) error {
		existing, err := scanJob(tx.QueryRowContext(ctx, jobSelect+" AND id = ?", q.store.projectHash, input.ID))
		switch {
		case err == nil:
			job = existing.Job
			if q.active != nil && q.active.seq == existing.seq {
				job.Progress = cmp.Or(q.active.progress, job.Progress)
			}
			if existing.requestHash != hash {
				return errDuplicateID
			}
			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		if legacy, legacyHash, found := findLegacyJob(q.legacy, input.ID); found {
			job = legacy
			if legacyHash != hash {
				return errDuplicateID
			}
			return nil
		}
		if err := q.checkUnpaused(ctx, tx); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM web_jobs WHERE project_hash = ? AND state IN `+activeJobStates,
			q.store.projectHash).Scan(&count); err != nil {
			return fmt.Errorf("count active Web jobs: %w", err)
		}
		if count >= q.limits.MaxPendingJobs {
			return errQueueFull
		}
		job = input
		job.State, job.CreatedAt = queued, q.clock.Now().UTC()
		inserted = true
		return q.store.insert(ctx, tx, job, hash)
	})
	if err != nil {
		return Job{}, err
	}
	if inserted {
		q.notify()
	}
	return job, nil
}

type jobQueryRow interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (q *jobQueue) checkUnpaused(ctx context.Context, db jobQueryRow) error {
	if legacyInterrupted(q.legacy) {
		return errQueuePaused
	}
	var paused bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM web_jobs
		WHERE project_hash = ? AND state = 'interrupted' AND acknowledged = 0)`, q.store.projectHash).Scan(&paused); err != nil {
		return fmt.Errorf("check Web queue interruption: %w", err)
	}
	if paused {
		return errQueuePaused
	}
	return nil
}

func (q *jobQueue) cancel(ctx context.Context, id string) (Job, bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	entry, err := scanJob(q.store.db.QueryRowContext(ctx, jobSelect+" AND id = ?", q.store.projectHash, id))
	if errors.Is(err, sql.ErrNoRows) {
		if legacy, _, found := findLegacyJob(q.legacy, id); found {
			return legacy, false, nil
		}
		return Job{}, false, errJobNotFound
	}
	if err != nil {
		return Job{}, false, err
	}
	previous := entry.State
	switch previous {
	case queued, waiting:
		entry.State = cancelled
		entry.NotBefore = time.Time{}
	case running:
		entry.State = cancelling
		if q.active != nil && q.active.seq == entry.seq {
			q.active.apply(&entry)
		}
	default:
		return entry.Job, false, nil
	}
	applied, err := q.store.transition(ctx, entry, previous)
	if err != nil {
		return Job{}, false, err
	}
	if !applied {
		return Job{}, false, errors.New("web job changed before cancellation")
	}
	if previous == running && q.active != nil && q.active.seq == entry.seq {
		q.active.cancel()
	}
	q.notify()
	return entry.Job, previous == running, nil
}

func (q *jobQueue) notify() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func redactedJobResult(result string) string {
	result = utils.RedactSecrets(result)
	if len(result) > 64<<10 {
		return "The saved response is available in History."
	}
	return result
}
