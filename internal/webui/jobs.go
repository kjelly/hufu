package webui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/kjelly/hufu/internal/fsutil"
)

const maxJobs = 50

var (
	errBusy        = errors.New("a Web task is already running")
	projectJournal = regexp.MustCompile(`^[a-f0-9]{64}\.json$`)
)

type Job struct {
	ID           string    `json:"id"`
	Team         string    `json:"team"`
	Prompt       string    `json:"prompt"`
	StartedAt    time.Time `json:"started_at"`
	State        string    `json:"state"`
	InvocationID string    `json:"invocation_id,omitempty"`
	Progress     string    `json:"progress,omitempty"`
	Outcome      string    `json:"outcome,omitempty"`
	Result       string    `json:"result,omitempty"`
}

type Update struct {
	InvocationID string
	Progress     string
}

type RunResult struct {
	InvocationID string
	Outcome      string
	Result       string
}

type Runner func(context.Context, Job, func(Update)) (RunResult, error)

type jobs struct {
	mu      sync.Mutex
	path    string
	runner  Runner
	ctx     context.Context
	items   []Job
	done    chan struct{}
	saveErr error
}

// checkOtherProjects must run while the server holds the state root's serve lock.
func checkOtherProjects(current string) error {
	dir := filepath.Dir(current)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == filepath.Base(current) || !projectJournal.MatchString(name) {
			continue
		}
		items, err := readJobsFile(filepath.Join(dir, name))
		if err != nil {
			return fmt.Errorf("check Web task recovery in %s: %w", name, err)
		}
		if len(items) > 0 && items[0].State == "running" {
			return fmt.Errorf("another project may still have an active Web task (%s); check that its Hufu process has stopped, then acknowledge the interruption from that project", name)
		}
	}
	return nil
}

func readJobsFile(path string) ([]Job, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	items := []Job{}
	if err := json.Unmarshal(data, &items); err != nil {
		return nil, fmt.Errorf("decode Web task history: %w", err)
	}
	return items, nil
}

func openJobs(ctx context.Context, path string, runner Runner, acknowledge bool) (*jobs, error) {
	store := &jobs{ctx: ctx, path: path, runner: runner, items: []Job{}}
	items, err := readJobsFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return store, nil
	}
	if err != nil {
		return nil, err
	}
	store.items = items
	if len(store.items) > 0 && store.items[0].State == "running" {
		if !acknowledge {
			store.saveErr = errors.New("previous Web task may still be running; see the hufu serve recovery instructions")
			return store, nil
		}
		store.items[0].State = "interrupted"
		return store, store.save(store.items)
	}
	return store, nil
}

func (j *jobs) save(items []Job) error {
	data, err := json.Marshal(items)
	if err != nil {
		return err
	}
	return fsutil.AtomicWriteFile(j.path, data, 0o600)
}

func (j *jobs) list() []Job {
	j.mu.Lock()
	defer j.mu.Unlock()
	items := slices.Clone(j.items)
	if len(items) > 0 && items[0].State == "running" && j.done == nil {
		items[0].State = "interrupted"
		items[0].Progress = j.saveErr.Error()
	}
	return items
}

func (j *jobs) start(job Job) (Job, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.ctx.Err(); err != nil {
		return Job{}, err
	}
	if existing := slices.IndexFunc(j.items, func(item Job) bool { return item.ID == job.ID }); existing >= 0 {
		item := j.items[existing]
		if item.Team != job.Team || item.Prompt != job.Prompt {
			return Job{}, errors.New("task ID was used for another request")
		}
		return item, nil
	}
	if j.saveErr != nil {
		return Job{}, j.saveErr
	}
	if j.done != nil {
		return Job{}, errBusy
	}
	job.State = "running"
	job.StartedAt = time.Now().UTC()
	items := append([]Job{job}, j.items...)
	items = items[:min(len(items), maxJobs)]
	if err := j.save(items); err != nil {
		return Job{}, err
	}
	j.items = items
	j.done = make(chan struct{})
	go j.run(job)
	return job, nil
}

func (j *jobs) run(job Job) {
	result, err := j.runner(j.ctx, job, func(update Update) {
		j.mu.Lock()
		defer j.mu.Unlock()
		item := &j.items[0]
		if update.Progress != "" {
			item.Progress = update.Progress
		}
		if update.InvocationID != "" && item.InvocationID != update.InvocationID {
			item.InvocationID = update.InvocationID
			// Persist the link as soon as the runtime emits it.
			j.saveErr = j.save(j.items)
		}
	})
	j.mu.Lock()
	defer j.mu.Unlock()
	item := &j.items[0]
	item.State = "finished"
	item.Outcome = result.Outcome
	item.Result = result.Result
	if result.InvocationID != "" {
		item.InvocationID = result.InvocationID
	}
	if err != nil && result.Outcome == "" {
		item.State = "failed"
		if j.ctx.Err() != nil {
			item.State = "interrupted"
		}
		item.Progress = err.Error()
	}
	j.saveErr = j.save(j.items)
	close(j.done)
	j.done = nil
}

func (j *jobs) wait() {
	j.mu.Lock()
	done := j.done
	j.mu.Unlock()
	if done != nil {
		<-done
	}
}
