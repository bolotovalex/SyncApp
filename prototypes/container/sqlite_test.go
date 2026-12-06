package main

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func TestSQLiteWAL(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "probe.sqlite")
	db, err := sql.Open("sqlite", path)
	requireSuccess(t, err)
	defer db.Close()
	db.SetMaxOpenConns(2)

	var mode string
	requireSuccess(t, db.QueryRowContext(ctx, "PRAGMA journal_mode = WAL").Scan(&mode))
	if mode != "wal" {
		t.Fatalf("journal mode = %q, want wal", mode)
	}
	_, err = db.ExecContext(ctx, "CREATE TABLE changes (id INTEGER PRIMARY KEY)")
	requireSuccess(t, err)
	_, err = db.ExecContext(ctx, "INSERT INTO changes VALUES (1)")
	requireSuccess(t, err)

	reader, err := db.BeginTx(ctx, nil)
	requireSuccess(t, err)
	defer reader.Rollback()
	requireCount(t, reader.QueryRowContext(ctx, "SELECT count(*) FROM changes"), 1)

	writer, err := db.BeginTx(ctx, nil)
	requireSuccess(t, err)
	defer writer.Rollback()
	_, err = writer.ExecContext(ctx, "INSERT INTO changes VALUES (2)")
	requireSuccess(t, err)
	requireSuccess(t, writer.Commit())
	requireCount(t, reader.QueryRowContext(ctx, "SELECT count(*) FROM changes"), 1)
	requireSuccess(t, reader.Commit())
	requireCount(t, db.QueryRowContext(ctx, "SELECT count(*) FROM changes"), 2)

	aborted, err := db.BeginTx(ctx, nil)
	requireSuccess(t, err)
	defer aborted.Rollback()
	_, err = aborted.ExecContext(ctx, "INSERT INTO changes VALUES (3)")
	requireSuccess(t, err)
	requireSuccess(t, aborted.Rollback())
	requireSuccess(t, db.Close())

	reopened, err := sql.Open("sqlite", path)
	requireSuccess(t, err)
	defer reopened.Close()
	requireSuccess(t, reopened.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode))
	if mode != "wal" {
		t.Fatalf("journal mode after reopen = %q, want wal", mode)
	}
	requireCount(t, reopened.QueryRowContext(ctx, "SELECT count(*) FROM changes"), 2)
}

func requireCount(t *testing.T, row *sql.Row, want int) {
	t.Helper()
	var got int
	requireSuccess(t, row.Scan(&got))
	if got != want {
		t.Fatalf("row count = %d, want %d", got, want)
	}
}

func requireSuccess(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
