// Package runtimestore owns runtime.sqlite, the authoritative per-workspace
// store for hufu's event journal and runtime state. Memory stays in
// context.sqlite. A writable open creates and migrates the database; a
// read-only open never changes a source file, runs a migration, or enables WAL
// on the source. It captures validated private files for SQLite to read.
// VACUUM, PRAGMA optimize, and checkpoints are never run
// (docs/architecture/sqlite-maintenance-policy.md).
package runtimestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/kjelly/hufu/internal/sqlmigrate"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

// File is the database file name at the workspace root.
const File = "runtime.sqlite"

// Files lists the database, SQLite sidecars, and initialization lock.
// Snapshot, export, and tool-ignore lists exclude all of them.
var Files = []string{File, File + "-wal", File + "-shm", File + "-journal", File + ".init.lock"}

var (
	// ErrNotFound reports that a read-only open found no database. It wraps
	// os.ErrNotExist so callers that treat a missing log as empty keep working.
	ErrNotFound = fmt.Errorf("runtime store not found: %w", os.ErrNotExist)
	// ErrLegacyWorkspace reports a workspace written by a hufu that kept its
	// event journal and runtime state in files. Such workspaces are not
	// opened; convert it with `hufu workspace convert-storage` or remove it
	// with `hufu workspace delete`.
	ErrLegacyWorkspace = errors.New("workspace uses the retired file-based event log and runtime state; convert it with `hufu workspace convert-storage`, or remove it with `hufu workspace delete`")
	// ErrReplaced reports that the database path no longer names the file a
	// store opened. Writes through the open connection would reach a file no
	// later reader sees.
	ErrReplaced = errors.New("runtime store file was replaced or removed")
)

// legacyMarkers are files only a file-based workspace contains.
var legacyMarkers = []string{filepath.Join("logs", "event_store.jsonl"), "session.json"}

// Path returns the database path of workspace.
func Path(workspace string) string {
	return filepath.Join(workspace, File)
}

// ArtifactRoot returns the content-addressed artifact directory of workspace.
func ArtifactRoot(workspace string) string {
	return filepath.Join(workspace, "logs", "artifacts")
}

// Store is an open runtime.sqlite handle.
type Store struct {
	db         *sql.DB
	path       string
	readOnly   bool
	shared     *sharedHandle
	sharedSnap *sharedSnapshot
	// cleanup removes a private read-only snapshot after its connection closes.
	cleanup      func() error
	snapshotPath string
}

// sharedSnapshot lets an active ReadSession reuse one private read-only
// snapshot across multiple OpenRead calls until an in-process write opens the
// store or the session closes.
type sharedSnapshot struct {
	db           *sql.DB
	cleanup      func() error
	snapshotPath string
	refs         int
}

type readSessionState struct {
	sessions int
	snapshot *sharedSnapshot
	writable *sharedHandle
	inflight chan struct{}
}

// ReadSession keeps a process-local read view of one workspace's runtime.sqlite
// open across multiple OpenRead calls. Callers must Close the session.
type ReadSession struct {
	mu     sync.Mutex
	path   string
	closed bool
}

// sharedHandle lets every writable open of one workspace in a process share
// a single connection, so the event journal and runtime documents serialize
// on it instead of contending as separate writers.
type sharedHandle struct {
	db   *sql.DB
	refs int
	// file identifies the database file the connection opened.
	file os.FileInfo
	// retired marks a connection closed because its file was replaced or
	// removed; its remaining users fail on their next statement.
	retired bool
}

var (
	sharedMu     sync.Mutex
	handles      = make(map[string]*sharedHandle)
	readSessions = make(map[string]*readSessionState)
)

// OpenReadSession scopes a process-local read session for workspace so
// repeated OpenRead calls share at most one read-only snapshot until an
// in-process write opens the store, after which reads share that writable
// connection for the remainder of the session. OpenReadSession never creates
// or touches workspace files; callers must Close the returned session.
func OpenReadSession(workspace string) (*ReadSession, error) {
	path, err := resolvePath(workspace)
	if err != nil {
		return nil, err
	}
	sharedMu.Lock()
	defer sharedMu.Unlock()
	state := readSessions[path]
	if state == nil {
		state = &readSessionState{}
		readSessions[path] = state
	}
	state.sessions++
	if state.writable == nil {
		if handle := currentHandleLocked(path); handle != nil {
			handle.refs++
			state.writable = handle
		}
	}
	return &ReadSession{path: path}, nil
}

// Close releases this ReadSession reference. When the last session for the
// workspace closes, any cached read-only snapshot or promoted writable
// connection reference held by the session is released.
func (rs *ReadSession) Close() error {
	if rs == nil {
		return nil
	}
	rs.mu.Lock()
	if rs.closed {
		rs.mu.Unlock()
		return nil
	}
	rs.closed = true
	path := rs.path
	rs.mu.Unlock()

	var snapToClose *sharedSnapshot
	sharedMu.Lock()
	state := readSessions[path]
	var closeErr error
	if state != nil {
		state.sessions--
		if state.sessions <= 0 {
			delete(readSessions, path)
			if state.snapshot != nil {
				snap := state.snapshot
				state.snapshot = nil
				snap.refs--
				if snap.refs == 0 {
					snapToClose = snap
				}
			}
			if state.writable != nil {
				w := state.writable
				state.writable = nil
				closeErr = releaseSharedHandleLocked(path, w)
			}
		}
	}
	sharedMu.Unlock()
	if snapToClose != nil {
		closeErr = errors.Join(closeErr, closeSharedSnapshot(snapToClose))
	}
	return closeErr
}

// Open opens workspace's runtime.sqlite for writing, creating and migrating
// it when missing. Callers must Close the store.
func Open(ctx context.Context, workspace string) (*Store, error) {
	path, err := resolvePath(workspace)
	if err != nil {
		return nil, err
	}
	var releasedSnap *sharedSnapshot
	defer func() {
		if releasedSnap != nil {
			_ = closeSharedSnapshot(releasedSnap)
		}
	}()
	sharedMu.Lock()
	defer sharedMu.Unlock()
	if handle := currentHandleLocked(path); handle != nil {
		handle.refs++
		releasedSnap = promoteReadSessionLocked(path, handle)
		return &Store{db: handle.db, path: path, shared: handle}, nil
	}
	if err := refuseLegacy(workspace, path); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("open runtime store: create workspace: %w", err)
	}
	// sharedMu only serializes this process. Independent openers must also
	// serialize file creation, the connection's WAL pragmas, and migrations.
	lock, err := lockInitialization(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("open runtime store: acquire initialization lock: %w", err)
	}
	defer func() { _ = lock.Close() }()
	if err := createPrivate(path); err != nil {
		return nil, fmt.Errorf("open runtime store: %w", err)
	}
	db, err := sql.Open("sqlite", writableDSN(path))
	if err != nil {
		return nil, fmt.Errorf("open runtime store: %w", err)
	}
	db.SetMaxOpenConns(1)
	if err := sqlmigrate.Apply(ctx, db, "runtime store", migrations, nil); err != nil {
		return nil, errors.Join(fmt.Errorf("open runtime store: %w", err), db.Close())
	}
	if err := restrictSidecars(path); err != nil {
		return nil, errors.Join(fmt.Errorf("open runtime store: %w", err), db.Close())
	}
	file, err := os.Stat(path)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("open runtime store: %w", err), db.Close())
	}
	handle := &sharedHandle{db: db, refs: 1, file: file}
	handles[path] = handle
	releasedSnap = promoteReadSessionLocked(path, handle)
	return &Store{db: db, path: path, shared: handle}, nil
}

// promoteReadSessionLocked promotes an active ReadSession to share handle so
// subsequent OpenRead calls observe in-process writes without re-snapshotting.
// If the session owned a cached snapshot whose last ref is dropped, it is
// returned to be closed outside sharedMu. sharedMu must be held.
func promoteReadSessionLocked(path string, handle *sharedHandle) *sharedSnapshot {
	state := readSessions[path]
	if state == nil {
		return nil
	}
	if state.writable != handle {
		if state.writable != nil {
			_ = releaseSharedHandleLocked(path, state.writable)
		}
		handle.refs++
		state.writable = handle
	}
	snap := state.snapshot
	if snap == nil {
		return nil
	}
	state.snapshot = nil
	snap.refs--
	if snap.refs > 0 {
		return nil
	}
	return snap
}

func releaseSharedHandleLocked(path string, handle *sharedHandle) error {
	handle.refs--
	if handle.refs > 0 {
		return nil
	}
	if handles[path] == handle {
		delete(handles, path)
	}
	if handle.retired {
		return nil
	}
	return handle.db.Close()
}

func closeSharedSnapshot(snap *sharedSnapshot) error {
	if snap == nil {
		return nil
	}
	var err error
	if snap.db != nil {
		err = snap.db.Close()
		snap.db = nil
	}
	if snap.cleanup != nil {
		err = errors.Join(err, snap.cleanup())
		snap.cleanup = nil
	}
	return err
}

// createPrivate makes sure the database file exists with mode 0600 before
// SQLite opens it. SQLite creates the -wal, -shm, and -journal files with
// the database file's mode, so they stay private too regardless of umask.
func createPrivate(path string) error {
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		return file.Close()
	}
	if !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("create database: %w", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("restrict database permissions: %w", err)
	}
	return nil
}

// restrictSidecars tightens sidecars a previous connection left with a wider
// mode; SQLite reuses an existing sidecar's permissions.
func restrictSidecars(path string) error {
	for _, name := range Files[1:] {
		sidecar := filepath.Join(filepath.Dir(path), name)
		if err := os.Chmod(sidecar, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("restrict %s permissions: %w", name, err)
		}
	}
	return nil
}

// currentHandleLocked returns the shared handle for path when path still
// names the file it opened. A handle whose file was replaced or removed is
// retired first. sharedMu must be held.
func currentHandleLocked(path string) *sharedHandle {
	handle := handles[path]
	if handle == nil {
		return nil
	}
	if current, err := os.Stat(path); err == nil && os.SameFile(handle.file, current) {
		return handle
	}
	retireLocked(path, handle)
	return nil
}

// retireLocked stops sharing handle and closes its connection at once. The
// stale connection must close before any connection opens the path again:
// SQLite removes the WAL file by name when its last connection closes, which
// would discard a newer connection's uncheckpointed commits. sharedMu must be
// held.
func retireLocked(path string, handle *sharedHandle) {
	if handles[path] == handle {
		delete(handles, path)
	}
	if !handle.retired {
		handle.retired = true
		_ = handle.db.Close()
	}
}

// OpenReadOnly captures an existing runtime.sqlite and its WAL in a private
// snapshot without changing any source file. Reads see that snapshot; reopen
// to observe later commits. A changing source is retried a bounded number of
// times, then refused. A missing database returns ErrNotFound, or
// ErrLegacyWorkspace for a file-based workspace.
func OpenReadOnly(ctx context.Context, workspace string) (*Store, error) {
	path, err := resolvePath(workspace)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		if legacyErr := refuseLegacy(workspace, path); legacyErr != nil {
			return nil, legacyErr
		}
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("open read-only runtime store: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("open read-only runtime store: %q is not a regular file", path)
	}
	snapshotPath, cleanup, err := snapshotRuntimeStore(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("snapshot read-only runtime store: %w", err)
	}
	db, err := sql.Open("sqlite", readOnlyDSN(snapshotPath))
	if err != nil {
		return nil, errors.Join(fmt.Errorf("open read-only runtime store: %w", err), cleanup())
	}
	db.SetMaxOpenConns(1)
	if err := verifyReadOnlySchema(ctx, db); err != nil {
		return nil, errors.Join(fmt.Errorf("open read-only runtime store: %w", err), db.Close(), cleanup())
	}
	return &Store{db: db, path: path, readOnly: true, cleanup: cleanup, snapshotPath: snapshotPath}, nil
}

// OpenRead opens workspace's runtime.sqlite for reading without creating or
// changing any source file. It shares this process's writable connection when one is
// open, so reads see that connection's commits without another connection;
// otherwise it reuses an active ReadSession's snapshot or captures a fresh
// read-only snapshot. Writes through the returned store fail.
func OpenRead(ctx context.Context, workspace string) (*Store, error) {
	path, err := resolvePath(workspace)
	if err != nil {
		return nil, err
	}
	for {
		sharedMu.Lock()
		if handle := currentHandleLocked(path); handle != nil {
			handle.refs++
			sharedMu.Unlock()
			return &Store{db: handle.db, path: path, readOnly: true, shared: handle}, nil
		}
		state := readSessions[path]
		if state != nil && state.snapshot != nil {
			snap := state.snapshot
			snap.refs++
			sharedMu.Unlock()
			return &Store{db: snap.db, path: path, readOnly: true, sharedSnap: snap, snapshotPath: snap.snapshotPath}, nil
		}
		if state == nil {
			sharedMu.Unlock()
			return OpenReadOnly(ctx, workspace)
		}
		if wait := state.inflight; wait != nil {
			sharedMu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		done := make(chan struct{})
		state.inflight = done
		sharedMu.Unlock()

		store, err := OpenReadOnly(ctx, workspace)
		if err != nil {
			sharedMu.Lock()
			if state.inflight == done {
				state.inflight = nil
			}
			promoted := errors.Is(err, errSnapshotChanged) && currentHandleLocked(path) != nil
			sharedMu.Unlock()
			close(done)
			if promoted {
				continue
			}
			return nil, err
		}

		sharedMu.Lock()
		if state.inflight == done {
			state.inflight = nil
		}
		if handle := currentHandleLocked(path); handle != nil {
			handle.refs++
			sharedMu.Unlock()
			close(done)
			_ = store.Close()
			return &Store{db: handle.db, path: path, readOnly: true, shared: handle}, nil
		}
		if current := readSessions[path]; current == state && state.snapshot == nil {
			snap := &sharedSnapshot{db: store.db, cleanup: store.cleanup, snapshotPath: store.snapshotPath, refs: 2}
			state.snapshot = snap
			sharedMu.Unlock()
			close(done)
			return &Store{db: snap.db, path: path, readOnly: true, sharedSnap: snap, snapshotPath: snap.snapshotPath}, nil
		}
		if current := readSessions[path]; current == state && state.snapshot != nil {
			snap := state.snapshot
			snap.refs++
			sharedMu.Unlock()
			close(done)
			_ = store.Close()
			return &Store{db: snap.db, path: path, readOnly: true, sharedSnap: snap, snapshotPath: snap.snapshotPath}, nil
		}
		sharedMu.Unlock()
		close(done)
		return store, nil
	}
}

// Exists reports whether workspace has a runtime.sqlite.
func Exists(workspace string) bool {
	info, err := os.Lstat(Path(workspace))
	return err == nil && info.Mode().IsRegular()
}

// DB returns the underlying handle. Writable handles open transactions with
// BEGIN IMMEDIATE, so busy_timeout applies to a contended write.
func (s *Store) DB() *sql.DB { return s.db }

// Path returns the database path.
func (s *Store) Path() string { return s.path }

// CheckCurrent fails with ErrReplaced when the database path no longer names
// the file this store's shared connection opened. The stale connection is
// then retired, so the next Open reaches the file the path names. Stores with
// their own read-only connection always pass. Every write entry point checks
// it: a write through a stale connection would report success for data no
// later reader sees.
func (s *Store) CheckCurrent() error {
	if s.shared == nil {
		return nil
	}
	sharedMu.Lock()
	defer sharedMu.Unlock()
	if s.shared.retired {
		return fmt.Errorf("%w: %s", ErrReplaced, s.path)
	}
	current, err := os.Stat(s.path)
	if err == nil && os.SameFile(s.shared.file, current) {
		return nil
	}
	retireLocked(s.path, s.shared)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrReplaced, err)
	}
	return fmt.Errorf("%w: %s", ErrReplaced, s.path)
}

// ReadOnly reports whether the store was opened read-only.
func (s *Store) ReadOnly() bool { return s.readOnly }

// Close releases the store. The shared writable connection or cached
// ReadSession snapshot closes with its last user.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	if s.sharedSnap != nil {
		var snapToClose *sharedSnapshot
		sharedMu.Lock()
		snap := s.sharedSnap
		s.db, s.sharedSnap = nil, nil
		snap.refs--
		if snap.refs == 0 {
			snapToClose = snap
		}
		sharedMu.Unlock()
		if snapToClose != nil {
			return closeSharedSnapshot(snapToClose)
		}
		return nil
	}
	if s.shared == nil {
		err := s.db.Close()
		s.db = nil
		if s.cleanup != nil {
			err = errors.Join(err, s.cleanup())
			s.cleanup = nil
		}
		return err
	}
	sharedMu.Lock()
	defer sharedMu.Unlock()
	handle := s.shared
	s.db, s.shared = nil, nil
	return releaseSharedHandleLocked(s.path, handle)
}

func resolvePath(workspace string) (string, error) {
	if strings.TrimSpace(workspace) == "" {
		return "", fmt.Errorf("open runtime store: empty workspace")
	}
	path, err := filepath.Abs(Path(workspace))
	if err != nil {
		return "", fmt.Errorf("open runtime store: resolve path: %w", err)
	}
	return path, nil
}

// refuseLegacy fails for a workspace that has file-based state but no
// database. It runs only when the database does not exist yet.
func refuseLegacy(workspace, path string) error {
	if _, err := os.Lstat(path); err == nil {
		return nil
	}
	for _, marker := range legacyMarkers {
		if _, err := os.Lstat(filepath.Join(workspace, marker)); err == nil {
			return fmt.Errorf("%w (%s)", ErrLegacyWorkspace, workspace)
		}
	}
	return nil
}

// writableDSN applies the durability pragmas to every pooled connection:
// WAL so read-only CLIs can read during a run, synchronous=FULL so a commit
// is on disk, and IMMEDIATE transactions so busy_timeout covers writes.
func writableDSN(path string) string {
	uri := &url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	query := uri.Query()
	query.Set("mode", "rwc")
	query.Set("_txlock", "immediate")
	query.Add("_pragma", "busy_timeout(5000)")
	query.Add("_pragma", "foreign_keys(1)")
	query.Add("_pragma", "journal_mode(WAL)")
	query.Add("_pragma", "synchronous(FULL)")
	uri.RawQuery = query.Encode()
	return uri.String()
}

// readOnlyDSN is only for a private snapshot. Its files cannot change, so a
// missing WAL safely permits immutable mode. A copied WAL uses normal SQLite
// recovery and locking; any sidecars it creates stay in the private directory.
func readOnlyDSN(path string) string {
	uri := &url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	query := uri.Query()
	query.Set("mode", "ro")
	if _, err := os.Stat(path + "-wal"); errors.Is(err, os.ErrNotExist) {
		query.Set("immutable", "1")
	}
	query.Add("_pragma", "query_only(1)")
	query.Add("_pragma", "busy_timeout(5000)")
	uri.RawQuery = query.Encode()
	return uri.String()
}
