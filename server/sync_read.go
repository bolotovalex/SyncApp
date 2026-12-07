package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

func migrateSyncReads(ctx context.Context, tx *sql.Tx) error {
	for _, query := range []string{
		`CREATE TABLE sync_state (
			singleton INTEGER PRIMARY KEY CHECK(singleton=1), secret BLOB NOT NULL,
			auth_generation INTEGER NOT NULL, journal_floor INTEGER NOT NULL,
			retention_days INTEGER NOT NULL CHECK(retention_days BETWEEN 1 AND 3650)
		)`,
		"INSERT INTO sync_state VALUES(1,randomblob(32),0,0,30)",
		"CREATE INDEX change_log_resource_sequence ON change_log(resource,sequence)",
		"CREATE INDEX change_log_committed_time ON change_log(committed_at,sequence)",
		"PRAGMA user_version=20",
	} {
		if _, err := tx.ExecContext(ctx, query); err != nil {
			return err
		}
	}
	for _, table := range []string{"user_grants", "group_grants", "group_members"} {
		for _, action := range []string{"INSERT", "UPDATE", "DELETE"} {
			query := "CREATE TRIGGER sync_scope_" + table + "_" + action + " AFTER " + action + " ON " + table +
				" BEGIN UPDATE sync_state SET auth_generation=auth_generation+1 WHERE singleton=1; END"
			if _, err := tx.ExecContext(ctx, query); err != nil {
				return err
			}
		}
	}
	return nil
}

type syncCursor struct {
	Kind       string `json:"kind"`
	Sequence   int64  `json:"sequence"`
	Generation int64  `json:"generation"`
	Path       string `json:"path,omitempty"`
}

type syncReadScope struct {
	cipher     cipher.AEAD
	associated []byte
	generation int64
	high       int64
	floor      int64
}

func syncScope(ctx context.Context, tx *sql.Tx, accountID int64, resource string) (syncReadScope, error) {
	var scope syncReadScope
	var secret []byte
	var days int
	err := tx.QueryRowContext(ctx, `SELECT secret,auth_generation,journal_floor,retention_days,
		COALESCE((SELECT seq FROM sqlite_sequence WHERE name='change_log'),0) FROM sync_state WHERE singleton=1`).
		Scan(&secret, &scope.generation, &scope.floor, &days, &scope.high)
	if err != nil {
		return scope, err
	}
	scope.floor, err = syncExpiryFloor(ctx, tx, time.Now(), days, scope.floor, scope.high)
	if err != nil {
		return scope, err
	}
	block, err := aes.NewCipher(secret)
	if err != nil {
		return scope, err
	}
	scope.cipher, err = cipher.NewGCMWithRandomNonce(block)
	scope.associated = []byte(strconv.FormatInt(accountID, 10) + "/" + resource)
	return scope, err
}

func (s syncReadScope) encode(kind string, sequence int64, path string) (string, error) {
	payload, err := json.Marshal(syncCursor{kind, sequence, s.generation, path})
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(s.cipher.Seal(nil, nil, payload, s.associated)), nil
}

func (s syncReadScope) decode(raw, kind string) (syncCursor, int) {
	var cursor syncCursor
	if len(raw) > 40000 {
		return cursor, http.StatusBadRequest
	}
	bytes, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return cursor, http.StatusBadRequest
	}
	payload, err := s.cipher.Open(nil, nil, bytes, s.associated)
	if err != nil || json.Unmarshal(payload, &cursor) != nil || cursor.Kind != kind {
		return cursor, http.StatusBadRequest
	}
	if cursor.Generation != s.generation || (kind == "snapshot" && cursor.Sequence != s.high) {
		return cursor, http.StatusConflict
	}
	if cursor.Sequence < s.floor {
		return cursor, http.StatusGone
	}
	if cursor.Sequence > s.high {
		return cursor, http.StatusConflict
	}
	return cursor, http.StatusOK
}

type syncEntry struct {
	Path      string  `json:"path"`
	Revision  string  `json:"revision"`
	Directory bool    `json:"directory"`
	Digest    *string `json:"digest,omitempty"`
	Size      *int64  `json:"size,omitempty"`
}

type syncChange struct {
	Path      string  `json:"path"`
	Revision  string  `json:"revision"`
	Directory bool    `json:"directory"`
	Kind      string  `json:"kind"`
	Sequence  int64   `json:"-"`
	Digest    *string `json:"digest,omitempty"`
	Size      *int64  `json:"size,omitempty"`
}

type syncSnapshotPage struct {
	Entries       []syncEntry `json:"entries"`
	Next          string      `json:"next,omitempty"`
	JournalCursor string      `json:"journal_cursor,omitempty"`
}

type syncJournalPage struct {
	Entries []syncChange `json:"entries"`
	Next    string       `json:"next"`
	HasMore bool         `json:"has_more"`
}

func (s *state) syncRead(w http.ResponseWriter, r *http.Request, kind string) {
	s.transaction(w, r, func(ctx context.Context, tx *sql.Tx, user account, r *http.Request) (reply, error) {
		resource := r.PathValue("resource")
		if !validStorageResource(resource) {
			return reply{http.StatusBadRequest, nil}, nil
		}
		status, err := storageAccess(ctx, tx, user, resource, 1)
		if status != http.StatusOK || err != nil {
			return reply{status, nil}, err
		}
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			return reply{http.StatusBadRequest, nil}, nil
		}
		limit := 100
		if values, exists := query["limit"]; exists {
			if len(values) != 1 {
				return reply{http.StatusBadRequest, nil}, nil
			}
			limit, err = strconv.Atoi(values[0])
			if err != nil || limit < 1 || limit > 500 {
				return reply{http.StatusBadRequest, nil}, nil
			}
		}
		cursors := query["cursor"]
		if len(cursors) > 1 || (len(cursors) == 1 && cursors[0] == "") || (kind == "journal" && len(cursors) == 0) {
			return reply{http.StatusBadRequest, nil}, nil
		}
		scope, err := syncScope(ctx, tx, user.ID, resource)
		if err != nil {
			return reply{}, err
		}
		var cursor syncCursor
		if len(cursors) == 1 {
			cursor, status = scope.decode(cursors[0], kind)
			if status != http.StatusOK {
				return reply{status, nil}, nil
			}
		}
		if kind == "snapshot" {
			page, err := readSnapshotPage(ctx, tx, scope, resource, cursor.Path, limit)
			return reply{http.StatusOK, page}, err
		}
		page, err := readJournalPage(ctx, tx, scope, resource, cursor.Sequence, limit)
		return reply{http.StatusOK, page}, err
	}, true, false)
}

func readSnapshotPage(ctx context.Context, tx *sql.Tx, scope syncReadScope, resource, after string, limit int) (syncSnapshotPage, error) {
	page := syncSnapshotPage{Entries: []syncEntry{}}
	rows, err := tx.QueryContext(ctx, `SELECT f.path,f.revision,1,NULL,NULL FROM folder_revisions f WHERE f.resource=? AND f.path>? AND f.path<>'.'
		UNION ALL SELECT i.path,i.revision,0,r.digest,r.size FROM indexed_files i JOIN file_revisions r ON r.revision=i.revision
		WHERE i.resource=? AND i.path>? ORDER BY 1 LIMIT ?`, resource, after, resource, after, limit+1)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	for rows.Next() {
		var entry syncEntry
		if err := rows.Scan(&entry.Path, &entry.Revision, &entry.Directory, &entry.Digest, &entry.Size); err != nil {
			return page, err
		}
		page.Entries = append(page.Entries, entry)
	}
	if err := rows.Err(); err != nil {
		return page, err
	}
	if len(page.Entries) > limit {
		page.Entries = page.Entries[:limit]
		page.Next, err = scope.encode("snapshot", scope.high, page.Entries[limit-1].Path)
	} else {
		page.JournalCursor, err = scope.encode("journal", scope.high, "")
	}
	return page, err
}

func readJournalPage(ctx context.Context, tx *sql.Tx, scope syncReadScope, resource string, after int64, limit int) (syncJournalPage, error) {
	page := syncJournalPage{Entries: []syncChange{}}
	rows, err := tx.QueryContext(ctx, `SELECT c.path,c.revision,c.is_directory,c.kind,c.sequence,r.digest,r.size
		FROM change_log c LEFT JOIN file_revisions r
		ON c.kind='upsert' AND c.is_directory=0 AND c.revision=r.revision
		WHERE c.resource=? AND c.sequence>? ORDER BY c.sequence LIMIT ?`, resource, after, limit+1)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	for rows.Next() {
		var change syncChange
		if err := rows.Scan(&change.Path, &change.Revision, &change.Directory, &change.Kind, &change.Sequence, &change.Digest, &change.Size); err != nil {
			return page, err
		}
		page.Entries = append(page.Entries, change)
	}
	if err := rows.Err(); err != nil {
		return page, err
	}
	checkpoint := scope.high
	if len(page.Entries) > limit {
		page.Entries = page.Entries[:limit]
		page.HasMore = true
		checkpoint = page.Entries[limit-1].Sequence
	}
	page.Next, err = scope.encode("journal", checkpoint, "")
	return page, err
}

func syncExpiryFloor(ctx context.Context, tx *sql.Tx, now time.Time, days int, floor, high int64) (int64, error) {
	var first sql.NullInt64
	err := tx.QueryRowContext(ctx, "SELECT MIN(sequence) FROM change_log WHERE committed_at>?",
		now.Add(-time.Duration(days)*24*time.Hour).Unix()).Scan(&first)
	if !first.Valid {
		return high, err
	}
	return max(floor, first.Int64-1), err
}

func (s *state) cleanSyncJournal(ctx context.Context, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var floor, high int64
	var days int
	err = tx.QueryRowContext(ctx, `SELECT journal_floor,retention_days,
		COALESCE((SELECT seq FROM sqlite_sequence WHERE name='change_log'),0) FROM sync_state WHERE singleton=1`).Scan(&floor, &days, &high)
	if err != nil {
		return err
	}
	expired, err := syncExpiryFloor(ctx, tx, now, days, floor, high)
	if err != nil {
		return err
	}
	if expired > floor {
		if _, err := tx.ExecContext(ctx, "DELETE FROM change_log WHERE sequence<=?", expired); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE sync_state SET journal_floor=? WHERE singleton=1", expired); err != nil {
			return err
		}
	}
	if err := cleanExpiredUploads(ctx, tx, now.Unix()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sync_mutations
		WHERE committed_at<=?-(SELECT retention_days*86400 FROM sync_state WHERE singleton=1)`, now.Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *state) syncPolicy(w http.ResponseWriter, r *http.Request) {
	type policy struct {
		Days int `json:"retention_days"`
	}
	var body policy
	if r.Method == http.MethodPut && !readJSON(w, r, &body) {
		return
	}
	s.transaction(w, r, func(ctx context.Context, tx *sql.Tx, _ account, r *http.Request) (reply, error) {
		if r.Method == http.MethodGet {
			err := tx.QueryRowContext(ctx, "SELECT retention_days FROM sync_state WHERE singleton=1").Scan(&body.Days)
			return reply{http.StatusOK, body}, err
		}
		if body.Days < 1 || body.Days > 3650 {
			return reply{http.StatusBadRequest, nil}, nil
		}
		_, err := tx.ExecContext(ctx, "UPDATE sync_state SET retention_days=? WHERE singleton=1", body.Days)
		return reply{http.StatusNoContent, nil}, err
	}, true, true)
}
