package webui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/kjelly/hufu/internal/fsutil"
	"github.com/kjelly/hufu/internal/utils"
)

var projectJournal = regexp.MustCompile(`^[a-f0-9]{64}\.json$`)

func readLegacyJobs(path string) ([]Job, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read legacy Web job history: %w", err)
	}
	var items []Job
	if err := json.Unmarshal(data, &items); err != nil {
		return nil, fmt.Errorf("decode legacy Web job history: %w", err)
	}
	return items, nil
}

// The first running row is how the old format recorded an uncertain exit.
func legacyInterrupted(items []Job) bool {
	return len(items) > 0 && items[0].State == running
}

func checkOtherLegacyProjects(path string) error {
	dir := filepath.Dir(path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("list legacy Web job histories: %w", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == filepath.Base(path) || !projectJournal.MatchString(name) {
			continue
		}
		items, err := readLegacyJobs(filepath.Join(dir, name))
		if err != nil {
			return fmt.Errorf("check Web task recovery in %s: %w", name, err)
		}
		if legacyInterrupted(items) {
			return fmt.Errorf("another project may still have an active Web task (%s); check that its Hufu process has stopped, then acknowledge the interruption from that project", name)
		}
	}
	return nil
}

func acknowledgeLegacyJob(ctx context.Context, executor Executor, path string, items []Job) error {
	if err := verifyInterruptedLease(ctx, executor, items[0]); err != nil {
		return err
	}
	original, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read legacy Web history for acknowledgment: %w", err)
	}
	var records []json.RawMessage
	if err := json.Unmarshal(original, &records); err != nil {
		return fmt.Errorf("decode legacy Web history for acknowledgment: %w", err)
	}
	if len(records) == 0 {
		return errors.New("legacy Web interruption disappeared before acknowledgment")
	}
	var first map[string]json.RawMessage
	if err := json.Unmarshal(records[0], &first); err != nil {
		return fmt.Errorf("decode legacy Web job for acknowledgment: %w", err)
	}
	var state jobState
	if err := json.Unmarshal(first["state"], &state); err != nil {
		return fmt.Errorf("decode legacy Web job state: %w", err)
	}
	if state != running {
		return errors.New("legacy Web interruption changed before acknowledgment")
	}
	first["state"] = json.RawMessage(`"interrupted"`)
	records[0], err = json.Marshal(first)
	if err != nil {
		return fmt.Errorf("encode acknowledged legacy Web job: %w", err)
	}
	data, err := json.Marshal(records)
	if err != nil {
		return fmt.Errorf("encode acknowledged legacy Web history: %w", err)
	}
	if err := fsutil.AtomicWriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("acknowledge legacy Web interruption: %w", err)
	}
	items[0].State = interrupted
	return nil
}

func projectLegacyJob(job Job) Job {
	// In old history, interrupted means the job was already safe to leave
	// behind. An old running record requires explicit acknowledgment.
	job.Acknowledged = job.State == interrupted
	if job.State == running {
		job.State = interrupted
		job.Progress = "Previous Web task may still be running; see the hufu serve recovery instructions."
	}
	if job.CreatedAt.IsZero() {
		job.CreatedAt = job.StartedAt
	}
	job.Progress = utils.RedactSecrets(job.Progress)
	job.Result = redactedJobResult(job.Result)
	return job
}

func findLegacyJob(items []Job, id string) (Job, string, bool) {
	for _, job := range items {
		if job.ID == id {
			return projectLegacyJob(job), webRequestHash(job.Team, strings.TrimSpace(job.Prompt)), true
		}
	}
	return Job{}, "", false
}
