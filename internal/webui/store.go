package webui

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"

	"github.com/kjelly/hufu/internal/sqlmigrate"
)

var webJobMigrations = []sqlmigrate.Migration{{
	Version: 1,
	Name:    "web jobs",
	SQL: `CREATE TABLE web_jobs (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	project_hash TEXT NOT NULL,
	project_root TEXT NOT NULL,
	id TEXT NOT NULL,
	request_sha256 TEXT NOT NULL,
	team TEXT NOT NULL,
	prompt TEXT NOT NULL,
	state TEXT NOT NULL CHECK(state IN ('queued','running','waiting','cancelling','finished','failed','cancelled','interrupted')),
	acknowledged INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	started_at TEXT NOT NULL DEFAULT '',
	not_before_utc TEXT NOT NULL DEFAULT '',
	wait_count INTEGER NOT NULL DEFAULT 0,
	total_wait_ms INTEGER NOT NULL DEFAULT 0,
	initial_invocation_id TEXT NOT NULL DEFAULT '',
	invocation_id TEXT NOT NULL DEFAULT '',
	run_id TEXT NOT NULL DEFAULT '',
	branch_id TEXT NOT NULL DEFAULT '',
	progress TEXT NOT NULL DEFAULT '',
	outcome TEXT NOT NULL DEFAULT '',
	result TEXT NOT NULL DEFAULT '',
	UNIQUE(project_hash, id)
);
CREATE INDEX web_jobs_project_seq ON web_jobs (project_hash, seq);
CREATE INDEX web_jobs_state_project ON web_jobs (state, project_hash);`,
}}

const (
	activeJobStates   = "('queued','running','waiting','cancelling')"
	retainedJobStates = "('finished','failed','cancelled')"
	jobSelect         = `SELECT seq, id, request_sha256, team, prompt, state, acknowledged,
		created_at, started_at, not_before_utc, wait_count, total_wait_ms,
		initial_invocation_id, invocation_id, run_id, branch_id, progress, outcome, result
		FROM web_jobs WHERE project_hash = ?`
)

type jobStore struct {
	db                *sql.DB
	projectHash, root string
	clock             Clock
	maxTerminal       int
}

type storedJob struct {
	Job
	seq         int64
	requestHash string
	totalWaitMS int64
}

func openJobStore(ctx context.Context, opts Options) (*jobStore, error) {
	if err := os.MkdirAll(opts.StateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create Web state directory: %w", err)
	}
	if err := os.Chmod(opts.StateDir, 0o700); err != nil {
		return nil, fmt.Errorf("secure Web state directory: %w", err)
	}
	path := filepath.Join(opts.StateDir, "jobs.sqlite")
	if err := prepareJobDatabase(path); err != nil {
		return nil, err
	}
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	params := uri.Query()
	params.Set("mode", "rw")
	params.Set("_txlock", "immediate")
	params.Add("_pragma", "busy_timeout(5000)")
	params.Add("_pragma", "journal_mode(WAL)")
	params.Add("_pragma", "synchronous(FULL)")
	uri.RawQuery = params.Encode()
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, fmt.Errorf("open Web jobs database: %w", err)
	}
	db.SetMaxOpenConns(1)
	if err := sqlmigrate.Apply(ctx, db, "web jobs", webJobMigrations, opts.Clock.Now); err != nil {
		return nil, errors.Join(fmt.Errorf("migrate Web jobs database: %w", err), db.Close())
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, errors.Join(fmt.Errorf("secure Web jobs database: %w", err), db.Close())
	}
	return &jobStore{
		db: db, projectHash: webProjectHash(opts.ProjectRoot), root: opts.ProjectRoot,
		clock: opts.Clock, maxTerminal: opts.Limits.MaxTerminalJobs,
	}, nil
}

func prepareJobDatabase(path string) (resultErr error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("prepare Web jobs database: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	if err := file.Chmod(0o600); err != nil {
		return fmt.Errorf("secure Web jobs database before opening: %w", err)
	}
	return nil
}

func webProjectHash(root string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(root)))
}

func webRequestHash(team, prompt string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(team+"\x00"+prompt)))
}

func jobTime(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.UTC().Format(time.RFC3339Nano)
}

func scanJob(row interface{ Scan(...any) error }) (storedJob, error) {
	var job storedJob
	var created, started, notBefore string
	if err := row.Scan(
		&job.seq, &job.ID, &job.requestHash, &job.Team, &job.Prompt, &job.State, &job.Acknowledged,
		&created, &started, &notBefore, &job.WaitCount, &job.totalWaitMS,
		&job.InitialInvocationID, &job.InvocationID, &job.RunID, &job.BranchID, &job.Progress, &job.Outcome, &job.Result,
	); err != nil {
		return storedJob{}, fmt.Errorf("scan Web job: %w", err)
	}
	for _, field := range []struct {
		raw    string
		target *time.Time
	}{{created, &job.CreatedAt}, {started, &job.StartedAt}, {notBefore, &job.NotBefore}} {
		if field.raw != "" {
			value, err := time.Parse(time.RFC3339Nano, field.raw)
			if err != nil {
				return storedJob{}, fmt.Errorf("parse Web job timestamp: %w", err)
			}
			*field.target = value
		}
	}
	return job, nil
}

// The suffix is always a fixed query fragment from the store and never request data.
func (s *jobStore) selectJobs(ctx context.Context, suffix string) ([]storedJob, error) {
	rows, err := s.db.QueryContext(ctx, jobSelect+suffix, s.projectHash)
	if err != nil {
		return nil, fmt.Errorf("select Web jobs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var jobs []storedJob
	for rows.Next() {
		job, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read Web jobs: %w", err)
	}
	return jobs, nil
}

func (s *jobStore) write(ctx context.Context, change func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin Web jobs transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := change(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit Web jobs transaction: %w", err)
	}
	return nil
}

func (s *jobStore) insert(ctx context.Context, tx *sql.Tx, job Job, hash string) error {
	now := jobTime(job.CreatedAt)
	if _, err := tx.ExecContext(ctx, `INSERT INTO web_jobs (
		project_hash, project_root, id, request_sha256, team, prompt, state, created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, 'queued', ?, ?)`, s.projectHash, s.root, job.ID, hash, job.Team, job.Prompt, now, now); err != nil {
		return fmt.Errorf("insert Web job: %w", err)
	}
	return nil
}

func (s *jobStore) transition(ctx context.Context, job storedJob, from jobState) (bool, error) {
	var applied bool
	err := s.write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE web_jobs SET
			state = ?, acknowledged = ?, updated_at = ?, started_at = ?, not_before_utc = ?,
			wait_count = ?, total_wait_ms = ?, initial_invocation_id = ?, invocation_id = ?,
			run_id = ?, branch_id = ?, progress = ?, outcome = ?, result = ?
			WHERE project_hash = ? AND seq = ? AND state = ?`,
			job.State, job.Acknowledged, jobTime(s.clock.Now()), jobTime(job.StartedAt), jobTime(job.NotBefore),
			job.WaitCount, job.totalWaitMS, job.InitialInvocationID, job.InvocationID,
			job.RunID, job.BranchID, job.Progress, job.Outcome, job.Result, s.projectHash, job.seq, from)
		if err != nil {
			return fmt.Errorf("update Web job: %w", err)
		}
		rows, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("confirm Web job transition: %w", err)
		}
		applied = rows == 1
		if applied && job.State.terminal() {
			return s.prune(ctx, tx)
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return applied, nil
}

func (s *jobStore) prune(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM web_jobs WHERE seq IN (
		SELECT seq FROM web_jobs WHERE project_hash = ? AND (state IN `+retainedJobStates+`
			OR (state = 'interrupted' AND acknowledged = 1))
		ORDER BY seq DESC LIMIT -1 OFFSET max(0, ? - (
			SELECT count(*) FROM web_jobs WHERE project_hash = ? AND state = 'interrupted' AND acknowledged = 0
		))
	)`, s.projectHash, s.maxTerminal, s.projectHash); err != nil {
		return fmt.Errorf("prune Web job history: %w", err)
	}
	return nil
}

func (s *jobStore) recordInvocation(ctx context.Context, seq int64, invocation string) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE web_jobs SET invocation_id = ?,
		initial_invocation_id = CASE WHEN initial_invocation_id = '' THEN ? ELSE initial_invocation_id END,
		updated_at = ? WHERE project_hash = ? AND seq = ? AND state IN ('running','cancelling')`,
		invocation, invocation, jobTime(s.clock.Now()), s.projectHash, seq); err != nil {
		return fmt.Errorf("record Web job invocation: %w", err)
	}
	return nil
}

func (s *jobStore) state(ctx context.Context, seq int64) (jobState, error) {
	var state jobState
	err := s.db.QueryRowContext(ctx, "SELECT state FROM web_jobs WHERE seq = ?", seq).Scan(&state)
	if err != nil {
		return "", fmt.Errorf("read Web job state: %w", err)
	}
	return state, nil
}
