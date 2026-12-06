package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"net/http"
	"os"
	"path"
	"strconv"

	"golang.org/x/sys/unix"
)

func migrateReplacement(ctx context.Context, tx *sql.Tx) error {
	for _, query := range []string{
		`CREATE TABLE prepared_replacements (
			resource TEXT NOT NULL, path TEXT NOT NULL,
			old_revision TEXT NOT NULL REFERENCES file_revisions(revision),
			old_device TEXT NOT NULL, old_inode TEXT NOT NULL,
			revision TEXT NOT NULL UNIQUE, digest TEXT NOT NULL, size INTEGER NOT NULL,
			device TEXT NOT NULL, inode TEXT NOT NULL, actor INTEGER NOT NULL REFERENCES users(id),
			owner INTEGER NOT NULL REFERENCES users(id), reservation INTEGER NOT NULL,
			PRIMARY KEY(resource,path)
		)`,
		"CREATE INDEX replacement_reservations_by_owner ON prepared_replacements(owner)",
		"PRAGMA user_version=10",
	} {
		if _, err := tx.ExecContext(ctx, query); err != nil {
			return err
		}
	}
	return nil
}

type preparedReplacement struct {
	preparedCreate
	old                 indexedRevision
	oldDevice, oldInode string
	owner, reservation  int64
}

func quotaUsage(ctx context.Context, tx *sql.Tx, owner int64, ignoreRevision string) (int64, error) {
	var usage int64
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(size),0) FROM (
		SELECT r.size FROM file_owners o
		JOIN indexed_files i ON i.resource=o.resource AND i.path=o.path
		JOIN file_revisions r ON r.revision=i.revision WHERE o.owner=?
		UNION ALL SELECT size FROM prepared_creates WHERE actor=? AND revision<>?
		UNION ALL SELECT reservation FROM prepared_replacements WHERE owner=? AND revision<>?
		UNION ALL SELECT reservation FROM prepared_tree_restores WHERE owner=? AND revision<>?
		UNION ALL SELECT size FROM move_quota_reservations WHERE owner=? AND revision<>?
	)`, owner, owner, ignoreRevision, owner, ignoreRevision, owner, ignoreRevision, owner, ignoreRevision).Scan(&usage)
	return usage, err
}

func (s *state) replaceFile(w http.ResponseWriter, r *http.Request, resource, relative string) {
	if len(r.Header.Values("If-Match")) != 1 {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	if r.ContentLength > maxCreateBytes {
		sendReply(w, reply{http.StatusRequestEntityTooLarge, nil}, nil)
		return
	}
	op := preparedReplacement{preparedCreate: preparedCreate{
		resource: resource, relative: relative, indexedRevision: indexedRevision{Revision: rand.Text()},
	}}
	op.Size = max(r.ContentLength, 0)
	ctx := r.Context()
	status, err := s.prepareReplacement(ctx, bearer(r), r.Header.Get("If-Match"), &op, false)
	if err != nil || status != http.StatusOK {
		sendReply(w, reply{status, nil}, err)
		return
	}
	select {
	case s.storage.indexing <- struct{}{}:
		defer func() { <-s.storage.indexing }()
	default:
		sendReply(w, reply{http.StatusTooManyRequests, nil}, nil)
		return
	}
	if err := s.storage.stageCreation(ctx, &op.preparedCreate, http.MaxBytesReader(w, r.Body, maxCreateBytes)); err != nil {
		sendStorageError(w, err)
		return
	}
	status, err = s.prepareReplacement(ctx, bearer(r), r.Header.Get("If-Match"), &op, true)
	if err != nil || status != http.StatusOK {
		if err == nil {
			s.storage.discardPreparedCreate(op.preparedCreate)
		}
		sendReply(w, reply{status, nil}, err)
		return
	}
	status, err = s.publishReplacement(ctx, bearer(r), op)
	if errors.Is(err, unix.ENOSPC) || errors.Is(err, unix.EDQUOT) {
		sendStorageError(w, err)
		return
	}
	if err != nil || status != http.StatusOK {
		sendReply(w, reply{status, nil}, err)
		return
	}
	sendReply(w, reply{http.StatusOK, op.indexedRevision}, nil)
}

func sendStorageError(w http.ResponseWriter, err error) {
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		sendReply(w, reply{http.StatusRequestEntityTooLarge, nil}, nil)
	case errors.Is(err, unix.ENOSPC), errors.Is(err, unix.EDQUOT):
		sendReply(w, reply{http.StatusInsufficientStorage, nil}, nil)
	default:
		sendReply(w, reply{}, err)
	}
}

func replacementQuota(ctx context.Context, tx *sql.Tx, op *preparedReplacement, user account) (int, error) {
	var owner sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT (SELECT owner FROM file_owners WHERE resource=? AND path=?)`,
		op.resource, op.relative).Scan(&owner)
	if err != nil {
		return 0, err
	}
	op.owner = user.ID
	op.reservation = op.Size
	if owner.Valid {
		op.owner = owner.Int64
		op.reservation = max(op.Size-op.old.Size, 0)
	}
	if op.reservation == 0 {
		return http.StatusOK, nil
	}
	var quota *int64
	if err := tx.QueryRowContext(ctx, "SELECT quota_bytes FROM users WHERE id=?", op.owner).Scan(&quota); err != nil {
		return 0, err
	}
	if quota == nil {
		return http.StatusOK, nil
	}
	used, err := quotaUsage(ctx, tx, op.owner, op.Revision)
	if err != nil {
		return 0, err
	}
	if used > *quota || op.reservation > *quota-used {
		return http.StatusInsufficientStorage, nil
	}
	return http.StatusOK, nil
}

func (s *state) prepareReplacement(ctx context.Context, token, match string, op *preparedReplacement, persist bool) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	user, status, err := deletionAccess(ctx, tx, token, op.resource)
	if err != nil || status != http.StatusOK {
		return status, err
	}
	pending, err := preparedConflict(ctx, tx, op.resource, op.relative)
	if err != nil {
		return 0, err
	}
	if pending {
		return http.StatusConflict, nil
	}
	old, err := currentRevision(ctx, tx, op.resource, op.relative)
	if errors.Is(err, sql.ErrNoRows) {
		return http.StatusConflict, nil
	}
	if err != nil {
		return 0, err
	}
	if match != strconv.Quote(old.Revision) {
		return http.StatusConflict, nil
	}
	op.old = old
	status, err = replacementQuota(ctx, tx, op, user)
	if err != nil || status != http.StatusOK || !persist {
		return status, err
	}
	file, stat, err := s.storage.openWorkingSource(op.target())
	if err != nil {
		return http.StatusConflict, nil
	}
	defer file.Close()
	if err := verifyRetained(ctx, file, old); err != nil {
		return http.StatusConflict, nil
	}
	retained, err := s.storage.retained.Open(old.Revision)
	if err != nil {
		return 0, err
	}
	defer retained.Close()
	if err := verifyRetained(ctx, retained, old); err != nil {
		return 0, err
	}
	op.oldDevice, op.oldInode = inodeIdentity(stat)
	op.actor = user.ID
	if status, err := attachSyncUpload(ctx, tx, op.preparedCreate); status != http.StatusOK || err != nil {
		return status, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO prepared_replacements VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		op.resource, op.relative, old.Revision, op.oldDevice, op.oldInode, op.Revision, op.Digest, op.Size,
		op.device, op.inode, op.actor, op.owner, op.reservation); err != nil {
		return 0, err
	}
	return http.StatusOK, tx.Commit()
}

func (s *state) publishReplacement(ctx context.Context, token string, op preparedReplacement) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	user, status, err := deletionAccess(ctx, tx, token, op.resource)
	if err != nil {
		return 0, err
	}
	if status != http.StatusOK {
		return s.abortReplacement(ctx, tx, op, status)
	}
	status, err = replacementQuota(ctx, tx, &op, user)
	if err != nil {
		return 0, err
	}
	if status != http.StatusOK {
		return s.abortReplacement(ctx, tx, op, status)
	}
	stage, err := s.storage.openWriteStage(op.resource, op.device)
	if err != nil {
		return 0, err
	}
	defer stage.Close()
	if !s.matchesReplacement(ctx, stage, op, false) {
		return s.abortReplacement(ctx, tx, op, http.StatusConflict)
	}
	parent, err := s.storage.openWorkingDirectory(path.Dir(op.target()))
	if err != nil {
		return 0, err
	}
	defer parent.Close()
	err = unix.Renameat2(int(stage.Fd()), op.Revision, int(parent.Fd()), path.Base(op.relative), unix.RENAME_EXCHANGE)
	if err != nil {
		return 0, err
	}
	if !s.matchesReplacement(ctx, stage, op, true) {
		return 0, errSourceChanged
	}
	if err := syncMoveParents(parent, stage); err != nil {
		return 0, err
	}
	if err := s.finishReplacement(ctx, tx, stage, op); err != nil {
		return 0, err
	}
	return http.StatusOK, tx.Commit()
}

func verifiedIdentity(ctx context.Context, file *os.File, stat unix.Stat_t, item indexedRevision, device, inode string) bool {
	defer file.Close()
	actualDevice, actualInode := inodeIdentity(stat)
	return actualDevice == device && actualInode == inode && verifyRetained(ctx, file, item) == nil
}

func (s *state) matchesReplacement(ctx context.Context, stage *os.File, op preparedReplacement, exchanged bool) bool {
	staged, stagedStat, err := openStagedFile(stage, op.Revision)
	if err != nil {
		return false
	}
	if exchanged {
		return verifiedIdentity(ctx, staged, stagedStat, op.old, op.oldDevice, op.oldInode) &&
			s.storage.verifyPublication(ctx, op.preparedCreate) == nil
	}
	if !verifiedIdentity(ctx, staged, stagedStat, op.indexedRevision, op.device, op.inode) {
		return false
	}
	original, originalStat, err := s.storage.openWorkingSource(op.target())
	return err == nil && verifiedIdentity(ctx, original, originalStat, op.old, op.oldDevice, op.oldInode)
}

func (s *state) abortReplacement(ctx context.Context, tx *sql.Tx, op preparedReplacement, status int) (int, error) {
	if err := forgetReplacement(ctx, tx, op.Revision); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	s.storage.discardPreparedCreate(op.preparedCreate)
	return status, nil
}

func forgetReplacement(ctx context.Context, tx *sql.Tx, revision string) error {
	_, err := tx.ExecContext(ctx, "DELETE FROM prepared_replacements WHERE revision=?", revision)
	return err
}

func (s *state) finishReplacement(ctx context.Context, tx *sql.Tx, stage *os.File, op preparedReplacement) error {
	if err := publishIndex(ctx, tx, op.actor, op.resource, op.relative, op.indexedRevision); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO file_owners VALUES(?,?,?) ON CONFLICT DO NOTHING", op.resource, op.relative, op.owner); err != nil {
		return err
	}
	stageDevice, stageInode, err := directoryIdentity(stage)
	if err != nil {
		return err
	}
	globalDevice, _, err := directoryIdentity(s.storage.staging)
	if err != nil {
		return err
	}
	if stageDevice == globalDevice {
		_, err = tx.ExecContext(ctx, "INSERT INTO trash_stage_cleanup VALUES(?,?,?)", op.Revision, op.old.Digest, op.old.Size)
	} else {
		_, err = tx.ExecContext(ctx, "INSERT INTO cross_move_cleanup VALUES(?,?,?,?,?,?,?,?)", op.Revision, op.resource,
			op.old.Digest, op.old.Size, stageDevice, stageInode, op.oldDevice, op.oldInode)
	}
	if err != nil {
		return err
	}
	if err := finishSyncUpload(ctx, tx, op.indexedRevision); err != nil {
		return err
	}
	return forgetReplacement(ctx, tx, op.Revision)
}

func (s *state) recoverReplacements(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT p.resource,p.path,p.old_revision,r.digest,r.size,p.old_device,p.old_inode,
		p.revision,p.digest,p.size,p.device,p.inode,p.actor,p.owner,p.reservation
		FROM prepared_replacements p JOIN file_revisions r ON r.revision=p.old_revision`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var operations []preparedReplacement
	for rows.Next() {
		var op preparedReplacement
		if err := rows.Scan(&op.resource, &op.relative, &op.old.Revision, &op.old.Digest, &op.old.Size, &op.oldDevice, &op.oldInode,
			&op.Revision, &op.Digest, &op.Size, &op.device, &op.inode, &op.actor, &op.owner, &op.reservation); err != nil {
			return err
		}
		operations = append(operations, op)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, op := range operations {
		if err := s.recoverReplacement(ctx, op); err != nil {
			return err
		}
	}
	return nil
}

func (s *state) recoverReplacement(ctx context.Context, op preparedReplacement) error {
	stage, err := s.storage.openWriteStage(op.resource, op.device)
	if err != nil {
		return nil
	}
	defer stage.Close()
	exchanged := s.matchesReplacement(ctx, stage, op, true)
	if !exchanged && !s.matchesReplacement(ctx, stage, op, false) {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if !exchanged {
		_, err := s.abortReplacement(ctx, tx, op, http.StatusNoContent)
		return err
	}
	parent, err := s.storage.openWorkingDirectory(path.Dir(op.target()))
	if err != nil {
		return err
	}
	defer parent.Close()
	if err := syncMoveParents(parent, stage); err != nil {
		return err
	}
	if err := s.finishReplacement(ctx, tx, stage, op); err != nil {
		return err
	}
	return tx.Commit()
}
