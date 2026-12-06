package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"math"
	"net/http"
	"os"
	"time"
)

func migrateTrash(ctx context.Context, tx *sql.Tx) error {
	for _, query := range []string{
		`CREATE TABLE storage_trash (
			revision TEXT PRIMARY KEY REFERENCES file_revisions(revision),
			resource TEXT NOT NULL, path TEXT NOT NULL, deleted_at INTEGER NOT NULL
		)`,
		`CREATE INDEX storage_trash_listing ON storage_trash(resource,deleted_at DESC,revision)`,
		`ALTER TABLE change_log RENAME TO previous_change_log`,
		`CREATE TABLE change_log (
			sequence INTEGER PRIMARY KEY AUTOINCREMENT, resource TEXT NOT NULL, path TEXT NOT NULL,
			revision TEXT NOT NULL, actor INTEGER REFERENCES users(id), committed_at INTEGER NOT NULL,
			kind TEXT NOT NULL DEFAULT 'upsert' CHECK(kind IN ('upsert','delete'))
		)`,
		`INSERT INTO change_log(sequence,resource,path,revision,actor,committed_at)
		 SELECT sequence,resource,path,revision,actor,committed_at FROM previous_change_log ORDER BY sequence`,
		`DROP TABLE previous_change_log`,
		`CREATE INDEX change_log_by_file ON change_log(resource,path,sequence)`,
		`PRAGMA user_version=7`,
	} {
		if _, err := tx.ExecContext(ctx, query); err != nil {
			return err
		}
	}
	return nil
}

func migrateExternalTracking(ctx context.Context, tx *sql.Tx) error {
	for _, query := range []string{
		"ALTER TABLE file_revisions ADD COLUMN source_fingerprint TEXT NOT NULL DEFAULT ''",
		`CREATE TABLE trash_policy (
			singleton INTEGER PRIMARY KEY CHECK(singleton=1), max_age_days INTEGER CHECK(max_age_days >= 0)
		)`,
		"INSERT INTO trash_policy VALUES (1,30)",
		"PRAGMA user_version=8",
	} {
		if _, err := tx.ExecContext(ctx, query); err != nil {
			return err
		}
	}
	return nil
}

type trashPolicy struct {
	AgeDays *int64 `json:"max_age_days"`
}

func (s *state) readTrashPolicy(w http.ResponseWriter, r *http.Request) {
	s.transaction(w, r, func(ctx context.Context, tx *sql.Tx, _ account, _ *http.Request) (reply, error) {
		var policy trashPolicy
		err := tx.QueryRowContext(ctx, "SELECT max_age_days FROM trash_policy WHERE singleton=1").Scan(&policy.AgeDays)
		return reply{http.StatusOK, policy}, err
	}, true, true)
}

func (s *state) updateTrashPolicy(w http.ResponseWriter, r *http.Request) {
	var input struct {
		AgeDays json.RawMessage `json:"max_age_days"`
	}
	if !readJSON(w, r, &input) {
		return
	}
	var days *int64
	if json.Unmarshal(input.AgeDays, &days) != nil || (days != nil && (*days < 0 || *days > math.MaxInt64/86400)) {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	s.transaction(w, r, func(ctx context.Context, tx *sql.Tx, user account, _ *http.Request) (reply, error) {
		if _, err := tx.ExecContext(ctx, "UPDATE trash_policy SET max_age_days=? WHERE singleton=1", days); err != nil {
			return reply{}, err
		}
		return reply{http.StatusNoContent, nil}, audit(ctx, tx, user.ID, "trash.policy_changed", nil)
	}, true, true)
}

type indexedPath struct {
	resource, relative, revision string
	fingerprint                  string
}

func (s *state) maintainExternalChanges(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	var hints <-chan struct{}
	watcher, err := startExternalWatcher(ctx)
	if err == nil {
		defer watcher.close()
		hints = watcher.hints
	}
	for {
		watcher.watch(s.storage.data)
		if err := s.reconcileExternalChanges(ctx); err != nil && ctx.Err() == nil {
			log.Print("external change reconciliation did not finish")
		}
		if err := s.reconcileMissingFolders(ctx); err != nil && ctx.Err() == nil {
			log.Print("external folder deletion reconciliation did not finish")
		}
		if err := s.discoverExternalFiles(ctx, watcher); err != nil && ctx.Err() == nil {
			log.Print("external file discovery did not finish")
		}
		watcher.finishSweep()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-hints:
			debounce := time.NewTimer(500 * time.Millisecond)
			select {
			case <-ctx.Done():
				debounce.Stop()
				return
			case <-debounce.C:
			}
			select {
			case <-hints:
			default:
			}
		}
	}
}

func (s *state) reconcileExternalChanges(ctx context.Context) error {
	var after indexedPath
	var sweepErr error
	for {
		batch, err := s.indexedPathsAfter(ctx, after)
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			return sweepErr
		}
		for _, candidate := range batch {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := s.reconcileExternalPath(ctx, candidate); err != nil {
				sweepErr = err
			}
		}
		after = batch[len(batch)-1]
	}
}

func (s *state) indexedPathsAfter(ctx context.Context, after indexedPath) ([]indexedPath, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT i.resource,i.path,i.revision,r.source_fingerprint
		FROM indexed_files i JOIN file_revisions r ON r.revision=i.revision
		WHERE (i.resource,i.path)>(?,?) ORDER BY i.resource,i.path LIMIT 256`, after.resource, after.relative)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var batch []indexedPath
	for rows.Next() {
		var item indexedPath
		if err := rows.Scan(&item.resource, &item.relative, &item.revision, &item.fingerprint); err != nil {
			return nil, err
		}
		batch = append(batch, item)
	}
	return batch, rows.Err()
}

func (item indexedPath) target() string {
	return resourceRoot(item.resource) + "/" + item.relative
}

func (s *state) reconcileExternalPath(ctx context.Context, item indexedPath) error {
	if !validStorageResource(item.resource) || !validStoragePath(item.relative) {
		return nil
	}
	file, stat, err := s.storage.openWorkingSource(item.target())
	if errors.Is(err, fs.ErrNotExist) && s.storage.originalMissing(item) {
		return s.reconcileExternalDelete(ctx, item)
	}
	if err != nil {
		return nil
	}
	file.Close()
	if sourceFingerprint(stat) == item.fingerprint {
		return nil
	}
	return s.reconcileExternalOverwrite(ctx, item)
}

func (s *state) reconcileExternalOverwrite(ctx context.Context, candidate indexedPath) error {
	select {
	case s.storage.indexing <- struct{}{}:
		defer func() { <-s.storage.indexing }()
	default:
		return nil
	}
	item, err := s.storage.retainSource(ctx, candidate.target())
	if errors.Is(err, errSourceChanged) || errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	publicationAttempted := false
	defer func() {
		if !publicationAttempted {
			_ = s.storage.retained.Remove(item.Revision)
		}
	}()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, err := currentRevision(ctx, tx, candidate.resource, candidate.relative)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if current.Revision != candidate.revision {
		return nil
	}
	pending, err := preparedConflict(ctx, tx, candidate.resource, candidate.relative)
	if err != nil || pending {
		return err
	}
	file, stat, err := s.storage.openWorkingSource(candidate.target())
	if err != nil {
		return nil
	}
	file.Close()
	if sourceFingerprint(stat) != item.sourceFingerprint {
		return nil
	}
	if current.Size == item.Size && current.Digest == item.Digest {
		if _, err := tx.ExecContext(ctx, "UPDATE file_revisions SET source_fingerprint=? WHERE revision=?",
			item.sourceFingerprint, current.Revision); err != nil {
			return err
		}
		return tx.Commit()
	}
	if err := publishIndex(ctx, tx, nil, candidate.resource, candidate.relative, item); err != nil {
		return err
	}
	publicationAttempted = true
	return tx.Commit()
}

func (s *fileStorage) originalMissing(item indexedPath) bool {
	if !validStorageResource(item.resource) || !validStoragePath(item.relative) {
		return false
	}
	dir, err := s.openWorkingDirectory(resourceRoot(item.resource))
	if err != nil {
		return false
	}
	defer dir.Close()
	file, _, err := s.openWorkingSource(item.target())
	if err == nil {
		file.Close()
		return false
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	// A missing or replaced resource root is ambiguous, not a series of file deletions.
	current, err := s.openWorkingDirectory(resourceRoot(item.resource))
	if err != nil {
		return false
	}
	defer current.Close()
	before, err := dir.Stat()
	if err != nil {
		return false
	}
	after, err := current.Stat()
	return err == nil && os.SameFile(before, after)
}

func (s *state) reconcileExternalDelete(ctx context.Context, candidate indexedPath) error {
	select {
	case s.storage.indexing <- struct{}{}:
		defer func() { <-s.storage.indexing }()
	default:
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, err := currentRevision(ctx, tx, candidate.resource, candidate.relative)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if current.Revision != candidate.revision {
		return nil
	}
	pending, err := preparedConflict(ctx, tx, candidate.resource, candidate.relative)
	if err != nil || pending {
		return err
	}
	retained, err := s.storage.retained.Open(current.Revision)
	if err != nil {
		return err
	}
	defer retained.Close()
	if err := verifyRetained(ctx, retained, current); err != nil {
		return err
	}
	if !s.storage.originalMissing(candidate) {
		return nil
	}
	if err := commitTrash(ctx, tx, candidate, current.Revision, nil, ""); err != nil {
		return err
	}
	return tx.Commit()
}

func commitTrash(ctx context.Context, tx *sql.Tx, candidate indexedPath, revision string, actor any, staged string) error {
	now := time.Now().Unix()
	if _, err := tx.ExecContext(ctx, "INSERT INTO storage_trash(revision,resource,path,deleted_at,staged) VALUES (?,?,?,?,?)",
		revision, candidate.resource, candidate.relative, now, staged); err != nil {
		return err
	}
	return retireIndex(ctx, tx, candidate, revision, actor, now)
}

func retireIndex(ctx context.Context, tx *sql.Tx, candidate indexedPath, revision string, actor any, now int64) error {
	for _, operation := range []struct {
		query string
		args  []any
	}{
		{"DELETE FROM file_owners WHERE resource=? AND path=?", []any{candidate.resource, candidate.relative}},
		{"DELETE FROM indexed_files WHERE resource=? AND path=?", []any{candidate.resource, candidate.relative}},
		{"UPDATE file_revisions SET superseded_at=? WHERE revision=?", []any{now, revision}},
		{`INSERT INTO change_log(resource,path,revision,actor,committed_at,kind)
		 VALUES (?,?,?,?,?,'delete')`, []any{candidate.resource, candidate.relative, revision, actor, now}},
	} {
		if _, err := tx.ExecContext(ctx, operation.query, operation.args...); err != nil {
			return err
		}
	}
	return touchAncestors(ctx, tx, candidate.resource, candidate.relative)
}

func (s *state) listTrash(w http.ResponseWriter, r *http.Request) {
	resource := r.PathValue("resource")
	if !validStorageResource(resource) {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	type trashEntry struct {
		Path      string `json:"path"`
		Revision  string `json:"revision"`
		DeletedAt int64  `json:"deleted_at"`
		Directory bool   `json:"is_directory"`
	}
	s.transaction(w, r, func(ctx context.Context, tx *sql.Tx, user account, _ *http.Request) (reply, error) {
		status, err := storageAccess(ctx, tx, user, resource, 1)
		if err != nil || status != http.StatusOK {
			return reply{status, nil}, err
		}
		rows, err := tx.QueryContext(ctx, `SELECT path,revision,deleted_at,0 FROM storage_trash WHERE resource=?
			UNION ALL SELECT path,revision,deleted_at,1 FROM folder_trash WHERE resource=?
			ORDER BY 3 DESC,2 LIMIT 100`, resource, resource)
		if err != nil {
			return reply{}, err
		}
		defer rows.Close()
		entries := make([]trashEntry, 0)
		for rows.Next() {
			var entry trashEntry
			if err := rows.Scan(&entry.Path, &entry.Revision, &entry.DeletedAt, &entry.Directory); err != nil {
				return reply{}, err
			}
			entries = append(entries, entry)
		}
		return reply{http.StatusOK, entries}, rows.Err()
	}, true, false)
}

func (s *state) removeTrashEntry(w http.ResponseWriter, r *http.Request) {
	resource, revision := r.PathValue("resource"), r.PathValue("revision")
	if !validStorageResource(resource) || revision == "" || len(revision) > 128 {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	s.transaction(w, r, func(ctx context.Context, tx *sql.Tx, user account, _ *http.Request) (reply, error) {
		status, err := storageAccess(ctx, tx, user, resource, 3)
		if err != nil || status != http.StatusOK {
			return reply{status, nil}, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO trash_stage_cleanup
			SELECT t.staged,r.digest,r.size FROM storage_trash t JOIN file_revisions r ON r.revision=t.revision
			WHERE t.resource=? AND t.revision=? AND t.staged<>''`, resource, revision); err != nil {
			return reply{}, err
		}
		files, err := tx.ExecContext(ctx, "DELETE FROM storage_trash WHERE resource=? AND revision=?", resource, revision)
		if err != nil {
			return reply{}, err
		}
		folders, err := tx.ExecContext(ctx, "DELETE FROM folder_trash WHERE resource=? AND revision=?", resource, revision)
		if err != nil {
			return reply{}, err
		}
		fileCount, err := files.RowsAffected()
		if err != nil {
			return reply{}, err
		}
		folderCount, err := folders.RowsAffected()
		if err != nil {
			return reply{}, err
		}
		if fileCount+folderCount == 0 {
			return reply{http.StatusNotFound, nil}, nil
		}
		return reply{http.StatusNoContent, nil}, audit(ctx, tx, user.ID, "trash.entry_removed", nil)
	}, true, false)
}
