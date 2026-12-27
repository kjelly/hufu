package runtimestore

import (
	"database/sql"
	"testing"

	"github.com/kjelly/hufu/internal/eventchain"
	"github.com/kjelly/hufu/internal/sqlmigrate"
)

func TestTaskAuthorizationMigration(t *testing.T) {
	ctx, workspace := t.Context(), t.TempDir()
	db, err := sql.Open("sqlite", Path(workspace))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if err := sqlmigrate.Apply(ctx, db, "runtime store", migrations[:6], nil); err != nil {
		t.Fatal(err)
	}
	original := eventchain.ComputeHash("", "old", "run_started", "", nil)
	if _, err := db.ExecContext(ctx, `INSERT INTO events(sequence,id,schema_version,type,hash) VALUES(1,'old',1,'run_started',?)`, original); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	legacy, err := OpenReadOnly(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	var version int
	if err := legacy.DB().QueryRowContext(ctx, "SELECT max(version) FROM schema_migrations").Scan(&version); err != nil || version != 6 {
		t.Fatalf("read-only version %d: %v", version, err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := Open(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	var hash string
	var count int
	if err := store.DB().QueryRowContext(ctx, `SELECT hash,(SELECT count(*) FROM task_authorizations) FROM events WHERE id='old'`).Scan(&hash, &count); err != nil || hash != original || count != 0 {
		t.Fatalf("migration hash=%q decisions=%d: %v", hash, count, err)
	}
}
