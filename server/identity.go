package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"time"
)

func migrateIdentity(ctx context.Context, tx *sql.Tx) error {
	statements := []string{
		`CREATE TABLE users (
			id INTEGER PRIMARY KEY,
			username TEXT NOT NULL UNIQUE COLLATE NOCASE,
			salt BLOB NOT NULL CHECK (length(salt) = 16),
			password_hash BLOB NOT NULL CHECK (length(password_hash) = 32),
			admin INTEGER NOT NULL DEFAULT 0 CHECK (admin IN (0,1)),
			quota_bytes INTEGER CHECK (quota_bytes >= 0),
			totp BLOB,
			pending_totp BLOB,
			last_totp_step INTEGER NOT NULL DEFAULT -1
		)`,
		`INSERT INTO users (username,salt,password_hash,admin)
		 SELECT username,salt,password_hash,1 FROM bootstrap_admin`,
		`DROP TABLE bootstrap_admin`,
		`CREATE TABLE invitations (
			digest BLOB PRIMARY KEY, username TEXT NOT NULL COLLATE NOCASE, expires INTEGER NOT NULL
		)`,
		`CREATE TABLE sessions (
			digest BLOB PRIMARY KEY, user_id INTEGER NOT NULL REFERENCES users(id), expires INTEGER NOT NULL,
			id TEXT NOT NULL UNIQUE, device TEXT NOT NULL
		)`,
		`CREATE TABLE recovery_codes (
			user_id INTEGER NOT NULL REFERENCES users(id), digest BLOB NOT NULL, PRIMARY KEY(user_id,digest)
		)`,
		`CREATE TABLE groups (id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE COLLATE NOCASE)`,
		`CREATE TABLE group_members (
			group_id INTEGER NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
			user_id INTEGER NOT NULL REFERENCES users(id), PRIMARY KEY(group_id,user_id)
		)`,
		`CREATE TABLE user_grants (
			resource TEXT NOT NULL, user_id INTEGER NOT NULL REFERENCES users(id),
			permission INTEGER NOT NULL CHECK (permission BETWEEN 1 AND 3), PRIMARY KEY(resource,user_id)
		)`,
		`CREATE TABLE group_grants (
			resource TEXT NOT NULL, group_id INTEGER NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
			permission INTEGER NOT NULL CHECK (permission BETWEEN 1 AND 3), PRIMARY KEY(resource,group_id)
		)`,
		`CREATE TABLE audit_log (
			id INTEGER PRIMARY KEY, actor INTEGER REFERENCES users(id), event TEXT NOT NULL,
			subject INTEGER, occurred INTEGER NOT NULL
		)`,
		`PRAGMA user_version = 3`,
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

type account struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
	Admin    bool   `json:"admin"`
	Quota    *int64 `json:"quota_bytes"`
	totp     []byte
}

func validPassword(password string) bool {
	return len(password) >= 12 && len(password) <= 512 && !strings.ContainsAny(password, "\r\n\x00")
}

func (s *state) checkPassword(ctx context.Context, username, password string) (account, bool, error) {
	var user account
	salt, hash := make([]byte, 16), make([]byte, 32)
	err := s.db.QueryRowContext(ctx, "SELECT id,username,admin,quota_bytes,totp,salt,password_hash FROM users WHERE username=?", username).
		Scan(&user.ID, &user.Username, &user.Admin, &user.Quota, &user.totp, &salt, &hash)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return user, false, err
	}
	candidate := derivePassword(password, salt)
	defer clear(candidate)
	return user, subtle.ConstantTimeCompare(candidate, hash) == 1 && err == nil, nil
}

type passwordGate struct {
	mu    sync.Mutex
	retry time.Time
}

func (g *passwordGate) enter() bool {
	if !g.mu.TryLock() {
		return false
	}
	if time.Now().Before(g.retry) {
		g.mu.Unlock()
		return false
	}
	return true
}

func (g *passwordGate) leave(success bool) {
	if !success {
		g.retry = time.Now().Add(time.Second)
	}
	g.mu.Unlock()
}

func secretDigest(secret string) []byte {
	digest := sha256.Sum256([]byte(secret))
	return digest[:]
}

func audit(ctx context.Context, tx *sql.Tx, actor any, event string, subject any) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO audit_log(actor,event,subject,occurred) VALUES (?,?,?,?)", actor, event, subject, time.Now().Unix())
	return err
}
