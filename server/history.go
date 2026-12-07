package main

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"log"
	"math"
	"net/http"
	"time"

	"golang.org/x/sys/unix"
)

type historyPolicy struct {
	AgeDays int64 `json:"max_age_days"`
	Count   int64 `json:"max_previous_versions"`
}

func (s *state) listFileVersions(w http.ResponseWriter, r *http.Request) {
	resource, relative, ok := storageTarget(r)
	if !ok {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	type version struct {
		Revision     string `json:"revision"`
		Size         int64  `json:"size"`
		SupersededAt *int64 `json:"superseded_at,omitempty"`
		Current      bool   `json:"current"`
	}
	s.transaction(w, r, func(ctx context.Context, tx *sql.Tx, user account, _ *http.Request) (reply, error) {
		status, err := storageAccess(ctx, tx, user, resource, 1)
		if err != nil || status != http.StatusOK {
			return reply{status, nil}, err
		}
		rows, err := tx.QueryContext(ctx, `SELECT r.revision,r.size,r.superseded_at,
			EXISTS(SELECT 1 FROM indexed_files i WHERE i.resource=r.resource AND i.path=r.path AND i.revision=r.revision)
			FROM file_revisions r WHERE r.resource=? AND r.path=? ORDER BY r.rowid DESC LIMIT 100`, resource, relative)
		if err != nil {
			return reply{}, err
		}
		defer rows.Close()
		items := []version{}
		for rows.Next() {
			var item version
			if err := rows.Scan(&item.Revision, &item.Size, &item.SupersededAt, &item.Current); err != nil {
				return reply{}, err
			}
			items = append(items, item)
		}
		return reply{http.StatusOK, items}, rows.Err()
	}, true, false)
}

func migrateHistory(ctx context.Context, tx *sql.Tx) error {
	for _, query := range []string{
		"ALTER TABLE file_revisions ADD COLUMN superseded_at INTEGER",
		`CREATE INDEX change_log_by_file ON change_log(resource,path,sequence)`,
		`WITH history AS (
			SELECT revision, LEAD(committed_at) OVER(PARTITION BY resource,path ORDER BY sequence) AS ended
			FROM change_log
		)
		UPDATE file_revisions SET superseded_at=history.ended FROM history WHERE file_revisions.revision=history.revision`,
		`CREATE TABLE history_policy (
			singleton INTEGER PRIMARY KEY CHECK(singleton=1), max_age_days INTEGER NOT NULL,
			max_previous_versions INTEGER NOT NULL
		)`,
		"INSERT INTO history_policy VALUES (1,30,20)",
		"CREATE TABLE history_cleanup (revision TEXT PRIMARY KEY)",
		"PRAGMA user_version=6",
	} {
		if _, err := tx.ExecContext(ctx, query); err != nil {
			return err
		}
	}
	return nil
}

func loadHistoryPolicy(ctx context.Context, q accountQuery) (historyPolicy, error) {
	var policy historyPolicy
	err := q.QueryRowContext(ctx, "SELECT max_age_days,max_previous_versions FROM history_policy WHERE singleton=1").
		Scan(&policy.AgeDays, &policy.Count)
	return policy, err
}

func (s *state) readHistoryPolicy(w http.ResponseWriter, r *http.Request) {
	s.transaction(w, r, func(ctx context.Context, tx *sql.Tx, _ account, _ *http.Request) (reply, error) {
		policy, err := loadHistoryPolicy(ctx, tx)
		return reply{http.StatusOK, policy}, err
	}, true, true)
}

func (s *state) updateHistoryPolicy(w http.ResponseWriter, r *http.Request) {
	var input struct {
		AgeDays *int64 `json:"max_age_days"`
		Count   *int64 `json:"max_previous_versions"`
	}
	if !readJSON(w, r, &input) {
		return
	}
	if input.AgeDays == nil || input.Count == nil || *input.AgeDays < 0 || *input.AgeDays > math.MaxInt64/86400 || *input.Count < 0 {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	s.transaction(w, r, func(ctx context.Context, tx *sql.Tx, user account, _ *http.Request) (reply, error) {
		if _, err := tx.ExecContext(ctx, "UPDATE history_policy SET max_age_days=?,max_previous_versions=? WHERE singleton=1", *input.AgeDays, *input.Count); err != nil {
			return reply{}, err
		}
		return reply{http.StatusNoContent, nil}, audit(ctx, tx, user.ID, "history.policy_changed", nil)
	}, true, true)
}

func (s *state) maintainHistory(ctx context.Context) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		if err := s.cleanHistory(ctx, time.Now()); err != nil && ctx.Err() == nil {
			log.Print("version history cleanup did not finish")
		}
		if err := s.cleanSyncJournal(ctx, time.Now()); err != nil && ctx.Err() == nil {
			log.Print("sync journal cleanup did not finish")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *state) cleanHistory(ctx context.Context, now time.Time) error {
	for {
		count, err := s.queueExpiredHistory(ctx, now)
		if err != nil {
			return err
		}
		if err := s.removeExpiredHistory(ctx); err != nil {
			return err
		}
		if count == 0 {
			if err := s.removeExpiredTrashStaging(ctx); err != nil {
				return err
			}
			if err := s.cleanStagedTrees(ctx); err != nil {
				return err
			}
			if err := s.cleanCrossTreeStaging(ctx); err != nil {
				return err
			}
			return s.cleanCrossMoveStaging(ctx)
		}
	}
}

func (s *state) queueExpiredHistory(ctx context.Context, now time.Time) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	policy, err := loadHistoryPolicy(ctx, tx)
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO trash_stage_cleanup
		SELECT t.staged,r.digest,r.size FROM storage_trash t JOIN file_revisions r ON r.revision=t.revision
		WHERE t.staged<>'' AND t.deleted_at<=?-(SELECT max_age_days*86400 FROM trash_policy WHERE singleton=1)`, now.Unix()); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM storage_trash
		WHERE deleted_at <= ?-(SELECT max_age_days*86400 FROM trash_policy WHERE singleton=1)`, now.Unix()); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM folder_trash
		WHERE deleted_at <= ?-(SELECT max_age_days*86400 FROM trash_policy WHERE singleton=1)`, now.Unix()); err != nil {
		return 0, err
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO history_cleanup
		WITH ranked AS (
			SELECT revision,superseded_at,
				ROW_NUMBER() OVER(PARTITION BY resource,path ORDER BY rowid DESC) AS position
			FROM file_revisions WHERE superseded_at IS NOT NULL
		)
		SELECT revision FROM ranked WHERE (superseded_at<=? OR position>?)
			AND revision NOT IN (SELECT revision FROM indexed_files)
			AND revision NOT IN (SELECT revision FROM prepared_creates)
			AND revision NOT IN (SELECT revision FROM prepared_deletes)
			AND revision NOT IN (SELECT old_revision FROM prepared_replacements)
			AND revision NOT IN (SELECT old_revision FROM prepared_moves)
			AND revision NOT IN (SELECT revision FROM storage_trash)
			AND revision NOT IN (SELECT revision FROM tree_trash_members WHERE is_directory=0)
		LIMIT 256`, now.Unix()-policy.AgeDays*86400, policy.Count)
	if err != nil {
		return 0, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if count > 0 {
		if _, err := tx.ExecContext(ctx, "DELETE FROM file_revisions WHERE revision IN (SELECT revision FROM history_cleanup)"); err != nil {
			return 0, err
		}
	}
	return count, tx.Commit()
}

func (s *state) removeExpiredTrashStaging(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, "SELECT staged,digest,size FROM trash_stage_cleanup")
	if err != nil {
		return err
	}
	defer rows.Close()
	var items []indexedRevision
	for rows.Next() {
		var item indexedRevision
		if err := rows.Scan(&item.Revision, &item.Digest, &item.Size); err != nil {
			return err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, item := range items {
		file, _, err := openStagedFile(s.storage.staging, item.Revision)
		if err == nil {
			verified := verifyRetained(ctx, file, item) == nil
			file.Close()
			if !verified {
				continue
			}
			err = unix.Unlinkat(int(s.storage.staging.Fd()), item.Revision, 0)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err := s.storage.staging.Sync(); err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, "DELETE FROM trash_stage_cleanup WHERE staged=?", item.Revision); err != nil {
			return err
		}
	}
	return nil
}

func (s *state) removeExpiredHistory(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, "SELECT revision FROM history_cleanup")
	if err != nil {
		return err
	}
	defer rows.Close()
	var revisions []string
	for rows.Next() {
		var revision string
		if err := rows.Scan(&revision); err != nil {
			return err
		}
		revisions = append(revisions, revision)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, revision := range revisions {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.storage.retained.Remove(revision); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if len(revisions) == 0 {
		return nil
	}
	dir, err := s.storage.retained.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, "DELETE FROM history_cleanup")
	return err
}
