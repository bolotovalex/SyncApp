package main

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestSQLiteWALAfterProcessExit(t *testing.T) {
	const abruptExit = 77
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if path := os.Getenv("PERSONAL_DRIVE_WAL_TEST_DB"); path != "" {
		db, err := sql.Open("sqlite", path)
		requireSuccess(t, err)
		var mode string
		requireSuccess(t, db.QueryRowContext(ctx, "PRAGMA journal_mode = WAL").Scan(&mode))
		if mode != "wal" {
			t.Fatalf("journal mode = %q, want wal", mode)
		}
		_, err = db.ExecContext(ctx, "CREATE TABLE changes (id INTEGER PRIMARY KEY)")
		requireSuccess(t, err)
		_, err = db.ExecContext(ctx, "INSERT INTO changes VALUES (1)")
		requireSuccess(t, err)
		tx, err := db.BeginTx(ctx, nil)
		requireSuccess(t, err)
		_, err = tx.ExecContext(ctx, "INSERT INTO changes VALUES (2)")
		requireSuccess(t, err)
		os.Exit(abruptExit)
	}

	path := filepath.Join(t.TempDir(), "abrupt.sqlite")
	executable, err := os.Executable()
	requireSuccess(t, err)
	child := exec.CommandContext(ctx, executable, "-test.run=^TestSQLiteWALAfterProcessExit$")
	child.Env = append(os.Environ(), "PERSONAL_DRIVE_WAL_TEST_DB="+path)
	output, err := child.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != abruptExit {
		t.Fatalf("test subprocess did not reach abrupt exit: %v\n%s", err, output)
	}
	_, err = os.Stat(path + "-wal")
	requireSuccess(t, err)

	db, err := sql.Open("sqlite", path)
	requireSuccess(t, err)
	defer db.Close()
	requireCount(t, db.QueryRowContext(ctx, "SELECT count(*) FROM changes"), 1)
	var id int
	requireSuccess(t, db.QueryRowContext(ctx, "SELECT id FROM changes").Scan(&id))
	if id != 1 {
		t.Fatalf("recovered row ID = %d, want 1", id)
	}
}
