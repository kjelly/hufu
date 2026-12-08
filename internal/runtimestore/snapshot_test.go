package runtimestore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"
)

type sizedSnapshotInfo struct {
	os.FileInfo
	size int64
}

func (i sizedSnapshotInfo) Size() int64 { return i.size }

func TestRuntimeSnapshotTimeoutScalesWithBothPassesAndIsBounded(t *testing.T) {
	for _, tc := range []struct {
		name  string
		sizes []int64
		want  time.Duration
	}{
		{name: "absent WAL and empty database", sizes: []int64{0, -1}, want: 5 * time.Second},
		{name: "small database", sizes: []int64{1}, want: 6 * time.Second},
		{name: "database copy and verification", sizes: []int64{64 << 20}, want: 21 * time.Second},
		{name: "WAL also copied and verified", sizes: []int64{64 << 20, 32 << 20}, want: 29 * time.Second},
		{name: "large stable history", sizes: []int64{256 << 20}, want: 69 * time.Second},
		{name: "maximum budget", sizes: []int64{2 << 30}, want: 2 * time.Minute},
		{name: "size cannot overflow duration", sizes: []int64{1<<63 - 1}, want: 2 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := make([]snapshotFile, len(tc.sizes))
			for i, size := range tc.sizes {
				if size >= 0 {
					files[i].info = sizedSnapshotInfo{size: size}
				}
			}
			if got := runtimeSnapshotTimeout(files); got != tc.want {
				t.Fatalf("snapshot budget = %s, want %s", got, tc.want)
			}
		})
	}
}

func runtimeFileContents(t *testing.T, workspace string) map[string]string {
	t.Helper()
	contents := make(map[string]string)
	for _, name := range dirNames(t, workspace) {
		data, err := os.ReadFile(filepath.Join(workspace, name))
		if err != nil {
			t.Fatal(err)
		}
		contents[name] = string(data)
	}
	return contents
}

func TestReadOnlySnapshotsDuringConcurrentWrites(t *testing.T) {
	workspace := t.TempDir()
	writer, err := Open(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	write := func(value string) error {
		return writer.WithTx(t.Context(), func(tx *sql.Tx) error {
			if err := PutDocument(t.Context(), tx, DocumentSession, []byte(value)); err != nil {
				return err
			}
			return PutDocument(t.Context(), tx, DocumentSessionHistory, []byte(value))
		})
	}
	if err := write("0"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	started := make(chan struct{})
	writeErrors := make(chan error, 1)
	wg.Go(func() {
		close(started)
		for i := range 100 {
			if err := write(strconv.Itoa(i + 1)); err != nil {
				writeErrors <- err
				return
			}
		}
	})
	<-started
	successfulReads := 0
	for range 20 {
		reader, err := OpenReadOnly(t.Context(), workspace)
		if err != nil {
			t.Errorf("concurrent snapshot: %v", err)
			break
		}
		first, exists, firstErr := reader.GetDocument(t.Context(), DocumentSession)
		second, secondExists, secondErr := reader.GetDocument(t.Context(), DocumentSessionHistory)
		if firstErr != nil || secondErr != nil || !exists || !secondExists || string(first) != string(second) {
			t.Errorf("snapshot split an atomic commit: %q/%q, exists %v/%v, errors %v/%v", first, second, exists, secondExists, firstErr, secondErr)
		}
		if err := reader.Close(); err != nil {
			t.Error(err)
		}
		successfulReads++
	}
	wg.Wait()
	select {
	case err := <-writeErrors:
		t.Fatalf("concurrent writer: %v", err)
	default:
	}
	if successfulReads != 20 {
		t.Fatalf("local writer interrupted snapshots: %d of 20 succeeded", successfulReads)
	}
}

func TestReadOnlySnapshotWaitsForLocalWriterAndCancelsWithoutLeaking(t *testing.T) {
	workspace := t.TempDir()
	writer, err := Open(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	if err := writer.PutDocument(t.Context(), DocumentSession, []byte("before")); err != nil {
		t.Fatal(err)
	}
	db := writer.DB()
	connection, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = connection.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	reader, err := OpenReadOnly(ctx, workspace)
	if reader != nil {
		_ = reader.Close()
		t.Fatal("snapshot bypassed an in-flight local writer connection")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("queued snapshot cancellation = %v", err)
	}
	if err := connection.Close(); err != nil {
		t.Fatal(err)
	}
	reader, err = OpenReadOnly(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	if err := writer.PutDocument(t.Context(), DocumentSession, []byte("after")); err != nil {
		t.Fatal(err)
	}
	if body, exists, err := reader.GetDocument(t.Context(), DocumentSession); err != nil || !exists || string(body) != "before" {
		t.Fatalf("private snapshot changed after releasing the writer: %q, %v, %v", body, exists, err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.PingContext(t.Context()); err == nil {
		t.Fatal("cancelled or completed snapshot leaked the writable store reference")
	}
}

func TestOpenReadOnlySnapshotIncludesWALAndSurvivesLaterWriter(t *testing.T) {
	workspace := t.TempDir()
	writer, err := Open(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.PutDocument(t.Context(), DocumentSession, []byte(`before`)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	before := runtimeFileContents(t, workspace)
	reader, err := OpenReadOnly(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	if after := runtimeFileContents(t, workspace); !reflect.DeepEqual(before, after) {
		t.Fatal("opening a quiescent reader changed source files")
	}
	writer, err = Open(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	if err := writer.PutDocument(t.Context(), DocumentSession, []byte(`in WAL`)); err != nil {
		t.Fatal(err)
	}
	if body, exists, err := reader.GetDocument(t.Context(), DocumentSession); err != nil || !exists || string(body) != "before" {
		t.Fatalf("original snapshot = %q, %v, %v", body, exists, err)
	}
	before = runtimeFileContents(t, workspace)
	liveReader, err := OpenReadOnly(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	privateDir := filepath.Dir(liveReader.snapshotPath)
	if liveReader.Path() != Path(workspace) {
		t.Fatal("the snapshot changed the logical store path")
	}
	if body, exists, err := liveReader.GetDocument(t.Context(), DocumentSession); err != nil || !exists || string(body) != "in WAL" {
		t.Fatalf("reopened snapshot omitted WAL commit: %q, %v, %v", body, exists, err)
	}
	if _, err := liveReader.DB().ExecContext(t.Context(), `DELETE FROM runtime_documents`); err == nil {
		t.Fatal("the read-only snapshot accepted a direct SQL write")
	}
	if err := liveReader.Close(); err != nil {
		t.Fatal(err)
	}
	if err := liveReader.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(privateDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("snapshot directory remained after Close: %v", err)
	}
	if after := runtimeFileContents(t, workspace); !reflect.DeepEqual(before, after) {
		t.Fatal("reading or closing a live-WAL snapshot changed source files")
	}
}

func TestCopyRuntimeSnapshotRejectsConcurrentChanges(t *testing.T) {
	for _, name := range []string{"WAL appears", "WAL grows", "writer closes", "database replaced", "same metadata"} {
		t.Run(name, func(t *testing.T) {
			workspace := t.TempDir()
			writer, err := Open(t.Context(), workspace)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = writer.Close() })
			if err := writer.PutDocument(t.Context(), DocumentSession, []byte(`before`)); err != nil {
				t.Fatal(err)
			}
			if name != "WAL grows" && name != "writer closes" {
				if err := writer.Close(); err != nil {
					t.Fatal(err)
				}
			}
			path := Path(workspace)
			copyFile := func(ctx context.Context, source, target string, size int64) ([sha256.Size]byte, error) {
				digest, err := copySnapshotFile(ctx, source, target, size)
				if err != nil || source != path {
					return digest, err
				}
				switch name {
				case "WAL appears", "WAL grows":
					if name == "WAL appears" {
						writer, err = Open(ctx, workspace)
						if err != nil {
							t.Fatal(err)
						}
					}
					if err := writer.PutDocument(ctx, DocumentSession, []byte(`after`)); err != nil {
						t.Fatal(err)
					}
				case "writer closes":
					if err := writer.Close(); err != nil {
						t.Fatal(err)
					}
				case "database replaced":
					replaceDatabase(t, workspace, "after")
				case "same metadata":
					info, err := os.Stat(path)
					if err != nil {
						t.Fatal(err)
					}
					data, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					data[len(data)-1] ^= 1
					if err := os.WriteFile(path, data, info.Mode().Perm()); err != nil {
						t.Fatal(err)
					}
					if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
						t.Fatal(err)
					}
				}
				return digest, nil
			}
			if err := copyRuntimeSnapshot(t.Context(), path, t.TempDir(), copyFile); !errors.Is(err, errSnapshotChanged) {
				t.Fatalf("copy accepted a changing source: %v", err)
			}
		})
	}
}

func TestRuntimeSnapshotFailsClosedAndCleansUp(t *testing.T) {
	workspace := t.TempDir()
	writer, err := Open(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", t.TempDir())
	assertNoSnapshot := func() {
		t.Helper()
		if entries := dirNames(t, os.TempDir()); len(entries) != 0 {
			t.Fatalf("failed open leaked snapshots: %v", entries)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := OpenReadOnly(ctx, workspace); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled open = %v", err)
	}
	assertNoSnapshot()
	if err := os.WriteFile(Path(workspace)+"-journal", []byte("unfinished rollback"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenReadOnly(t.Context(), workspace); !errors.Is(err, errSnapshotChanged) {
		t.Fatalf("open ignored a rollback journal: %v", err)
	}
	assertNoSnapshot()
	if err := os.Remove(Path(workspace) + "-journal"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(Path(workspace), []byte("not SQLite"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenReadOnly(t.Context(), workspace); err == nil {
		t.Fatal("open accepted a malformed snapshot")
	}
	assertNoSnapshot()
}

func TestReadSessionReusesSnapshotAndPromotesOnWrite(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	emptyWorkspace := t.TempDir()
	emptySession, err := OpenReadSession(emptyWorkspace)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenRead(t.Context(), emptyWorkspace); !errors.Is(err, ErrNotFound) {
		t.Fatalf("OpenRead on empty workspace = %v, want ErrNotFound", err)
	}
	if entries := dirNames(t, emptyWorkspace); len(entries) != 0 {
		t.Fatalf("OpenReadSession/OpenRead created files in empty workspace: %v", entries)
	}
	if err := emptySession.Close(); err != nil {
		t.Fatal(err)
	}

	workspace := t.TempDir()
	writer, err := Open(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.PutDocument(t.Context(), DocumentSession, []byte(`{"step":1}`)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	beforeFiles := runtimeFileContents(t, workspace)
	baseSnapshots := SnapshotCount(workspace)

	outer, err := OpenReadSession(workspace)
	if err != nil {
		t.Fatal(err)
	}
	inner, err := OpenReadSession(workspace)
	if err != nil {
		t.Fatal(err)
	}

	heldReader, err := OpenRead(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	snapDir := filepath.Dir(heldReader.snapshotPath)
	secondReader, err := OpenRead(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	if got := SnapshotCount(workspace) - baseSnapshots; got != 1 {
		t.Fatalf("snapshot count inside ReadSession = %d, want 1", got)
	}
	for _, r := range []*Store{heldReader, secondReader} {
		body, ok, err := r.GetDocument(t.Context(), DocumentSession)
		if err != nil || !ok || string(body) != `{"step":1}` {
			t.Fatalf("cached snapshot document = %q, %v, %v", body, ok, err)
		}
	}
	if diag, err := secondReader.Diagnose(t.Context()); err != nil || diag.Documents != 1 {
		t.Fatalf("Diagnose on cached ReadSession store = %+v, %v", diag, err)
	}
	if err := secondReader.Close(); err != nil {
		t.Fatal(err)
	}
	if afterFiles := runtimeFileContents(t, workspace); !reflect.DeepEqual(beforeFiles, afterFiles) {
		t.Fatal("ReadSession reads modified workspace files")
	}

	// Closing one nested session keeps the shared session active.
	if err := inner.Close(); err != nil {
		t.Fatal(err)
	}
	if err := inner.Close(); err != nil {
		t.Fatal(err)
	}
	thirdReader, err := OpenRead(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	if got := SnapshotCount(workspace) - baseSnapshots; got != 1 {
		t.Fatalf("snapshot count after closing nested ReadSession = %d, want 1", got)
	}
	if err := thirdReader.Close(); err != nil {
		t.Fatal(err)
	}

	// An in-process write promotes the session to the shared writable handle.
	writer, err = Open(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.PutDocument(t.Context(), DocumentSession, []byte(`{"step":2}`)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	// Previously borrowed snapshot reader stays readable until closed, then cleans up.
	if body, ok, err := heldReader.GetDocument(t.Context(), DocumentSession); err != nil || !ok || string(body) != `{"step":1}` {
		t.Fatalf("held snapshot reader after promotion = %q, %v, %v", body, ok, err)
	}
	if err := heldReader.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(snapDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("promoted snapshot dir remained after last reader closed: %v", err)
	}

	postWriteReader, err := OpenRead(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	if got := SnapshotCount(workspace) - baseSnapshots; got != 1 {
		t.Fatalf("snapshot count after in-process write = %d, want 1", got)
	}
	body, ok, err := postWriteReader.GetDocument(t.Context(), DocumentSession)
	if err != nil || !ok || string(body) != `{"step":2}` {
		t.Fatalf("post-write read in session = %q, %v, %v", body, ok, err)
	}
	if err := postWriteReader.Close(); err != nil {
		t.Fatal(err)
	}
	if err := outer.Close(); err != nil {
		t.Fatal(err)
	}
	if entries := dirNames(t, os.TempDir()); len(entries) != 0 {
		t.Fatalf("ReadSession leaked snapshot temp dirs: %v", entries)
	}
}

func TestReadSessionConcurrentReadsAndWrite(t *testing.T) {
	workspace := t.TempDir()
	writer, err := Open(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.PutDocument(t.Context(), DocumentSession, []byte("0")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	baseSnapshots := SnapshotCount(workspace)
	session, err := OpenReadSession(workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close() }()

	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for range 4 {
		wg.Go(func() {
			for range 15 {
				r, err := OpenRead(t.Context(), workspace)
				if err != nil {
					errs <- err
					return
				}
				if _, _, err := r.GetDocument(t.Context(), DocumentSession); err != nil {
					_ = r.Close()
					errs <- err
					return
				}
				if err := r.Close(); err != nil {
					errs <- err
					return
				}
			}
		})
	}
	wg.Go(func() {
		for i := 1; i <= 5; i++ {
			w, err := Open(t.Context(), workspace)
			if err != nil {
				errs <- err
				return
			}
			if err := w.PutDocument(t.Context(), DocumentSession, []byte(strconv.Itoa(i))); err != nil {
				_ = w.Close()
				errs <- err
				return
			}
			if err := w.Close(); err != nil {
				errs <- err
				return
			}
		}
	})
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent ReadSession error: %v", err)
		}
	}
	if got := SnapshotCount(workspace) - baseSnapshots; got > 1 {
		t.Fatalf("concurrent ReadSession took %d snapshots, want <= 1", got)
	}
	r, err := OpenRead(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	body, ok, err := r.GetDocument(t.Context(), DocumentSession)
	if err != nil || !ok || string(body) != "5" {
		t.Fatalf("final ReadSession value = %q, %v, %v; want 5", body, ok, err)
	}
}
