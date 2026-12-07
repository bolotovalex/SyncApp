package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/crypto/argon2"
	_ "modernc.org/sqlite"
)

type state struct {
	db               *sql.DB
	id               string
	passwordGate     passwordGate
	linkPasswordGate passwordGate
	storage          *fileStorage
	syncEventSlots   chan struct{}
	uploadBlockSlots chan struct{}
	shutdown         context.Context
}

func openState(ctx context.Context, root string) (*state, error) {
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, fmt.Errorf("create system directory: %w", err)
	}
	dsn := url.URL{Scheme: "file", Path: filepath.Join(root, "server.sqlite")}
	dsn.RawQuery = "_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=synchronous(FULL)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	id, err := initializeState(ctx, db)
	if err != nil {
		db.Close()
		return nil, err
	}
	return &state{
		db: db, id: id, shutdown: ctx,
		syncEventSlots: make(chan struct{}, syncEventConnectionLimit), uploadBlockSlots: make(chan struct{}, 8),
	}, nil
}

func initializeState(ctx context.Context, db *sql.DB) (string, error) {
	var mode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode = WAL").Scan(&mode); err != nil {
		return "", err
	}
	if mode != "wal" {
		return "", fmt.Errorf("SQLite journal mode is %q", mode)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var version int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return "", err
	}
	switch version {
	case 0:
		for _, statement := range []string{
			"CREATE TABLE server_identity (singleton INTEGER PRIMARY KEY CHECK (singleton = 1), id TEXT NOT NULL)",
			"CREATE TABLE bootstrap_admin (singleton INTEGER PRIMARY KEY CHECK (singleton = 1), username TEXT NOT NULL, salt BLOB NOT NULL CHECK (length(salt) = 16), password_hash BLOB NOT NULL CHECK (length(password_hash) = 32))",
			"PRAGMA user_version = 1",
		} {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return "", err
			}
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO server_identity VALUES (1, ?)", rand.Text()); err != nil {
			return "", err
		}
	case 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23:
	default:
		return "", fmt.Errorf("unsupported SQLite schema version %d", version)
	}
	if version < 2 {
		if _, err := tx.ExecContext(ctx, `CREATE TABLE tls_authority (
			singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
			certificate BLOB NOT NULL,
			private_key BLOB NOT NULL
		)`); err != nil {
			return "", err
		}
		if _, err := tx.ExecContext(ctx, "PRAGMA user_version = 2"); err != nil {
			return "", err
		}
	}
	if version < 3 {
		if err := migrateIdentity(ctx, tx); err != nil {
			return "", err
		}
	}
	if version < 4 {
		if err := migrateStorage(ctx, tx); err != nil {
			return "", err
		}
	}
	if version < 5 {
		if err := migrateCreation(ctx, tx); err != nil {
			return "", err
		}
	}
	if version < 6 {
		if err := migrateHistory(ctx, tx); err != nil {
			return "", err
		}
	}
	if version < 7 {
		if err := migrateTrash(ctx, tx); err != nil {
			return "", err
		}
	}
	if version < 8 {
		if err := migrateExternalTracking(ctx, tx); err != nil {
			return "", err
		}
	}
	if version < 9 {
		if err := migrateDeletion(ctx, tx); err != nil {
			return "", err
		}
	}
	if version < 10 {
		if err := migrateReplacement(ctx, tx); err != nil {
			return "", err
		}
	}
	if version < 11 {
		if err := migrateMove(ctx, tx); err != nil {
			return "", err
		}
	}
	if version < 12 {
		if err := migrateFolders(ctx, tx); err != nil {
			return "", err
		}
	}
	if version < 13 {
		if err := migrateFolderTrash(ctx, tx); err != nil {
			return "", err
		}
	}
	if version < 14 {
		if err := migrateRecursiveTrash(ctx, tx); err != nil {
			return "", err
		}
	}
	if version < 15 {
		if err := migrateTreeRestore(ctx, tx); err != nil {
			return "", err
		}
	}
	if version < 16 {
		if err := migrateTreeMoves(ctx, tx); err != nil {
			return "", err
		}
	}
	if version < 17 {
		if err := migrateMoveQuotas(ctx, tx); err != nil {
			return "", err
		}
	}
	if version < 18 {
		if err := migrateCrossMoves(ctx, tx); err != nil {
			return "", err
		}
	}
	if version < 19 {
		if err := migrateCrossTreeMoves(ctx, tx); err != nil {
			return "", err
		}
	}
	if version < 20 {
		if err := migrateSyncReads(ctx, tx); err != nil {
			return "", err
		}
	}
	if version < 21 {
		if err := migrateSyncTransfers(ctx, tx); err != nil {
			return "", err
		}
	}
	if version < 22 {
		if err := migrateSyncMutations(ctx, tx); err != nil {
			return "", err
		}
	}
	if version < 23 {
		if err := migratePublicLinks(ctx, tx); err != nil {
			return "", err
		}
	}
	var id string
	if err := tx.QueryRowContext(ctx, "SELECT id FROM server_identity WHERE singleton = 1").Scan(&id); err != nil {
		return "", err
	}
	return id, tx.Commit()
}

var validUsername = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$`)

func derivePassword(password string, salt []byte) []byte {
	return argon2.IDKey([]byte(password), salt, 3, 64*1024, 1, 32)
}

func (s *state) createAdmin(ctx context.Context, username string, input io.Reader) error {
	if !validUsername.MatchString(username) {
		return errors.New("invalid administrator username")
	}
	secret, err := io.ReadAll(io.LimitReader(input, 515))
	if err != nil {
		return errors.New("cannot read administrator password")
	}
	defer clear(secret)
	password := strings.TrimSuffix(strings.TrimSuffix(string(secret), "\n"), "\r")
	if !validPassword(password) {
		return errors.New("administrator password must be a single line of 12 to 512 bytes")
	}
	salt := make([]byte, 16)
	rand.Read(salt)
	hash := derivePassword(password, salt)
	defer clear(hash)
	result, err := s.db.ExecContext(ctx, "INSERT INTO users (username,salt,password_hash,admin) SELECT ?,?,?,1 WHERE NOT EXISTS (SELECT 1 FROM users)", username, salt, hash)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return errors.New("administrator already initialized")
	}
	return nil
}

func (s *state) authenticate(ctx context.Context, username, password string) (bool, error) {
	account, ok, err := s.checkPassword(ctx, username, password)
	return ok && account.Admin && len(account.totp) == 0, err
}
