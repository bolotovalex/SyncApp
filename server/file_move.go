package main

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

func migrateMove(ctx context.Context, tx *sql.Tx) error {
	for _, query := range []string{
		`CREATE TABLE prepared_moves (
			resource TEXT NOT NULL, path TEXT NOT NULL, old_revision TEXT NOT NULL REFERENCES file_revisions(revision),
			destination_resource TEXT NOT NULL, destination_path TEXT NOT NULL,
			revision TEXT PRIMARY KEY, digest TEXT NOT NULL, size INTEGER NOT NULL,
			device TEXT NOT NULL, inode TEXT NOT NULL, actor INTEGER NOT NULL REFERENCES users(id),
			UNIQUE(resource,path), UNIQUE(destination_resource,destination_path)
		)`,
		"PRAGMA user_version=11",
	} {
		if _, err := tx.ExecContext(ctx, query); err != nil {
			return err
		}
	}
	return nil
}

type preparedMove struct {
	source, destination indexedPath
	item                indexedRevision
	device, inode       string
	actor               int64
}

func (s *state) moveFile(w http.ResponseWriter, r *http.Request) {
	resource, relative, ok := storageTarget(r)
	if !ok {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	if len(r.Header.Values("If-Match")) != 1 {
		sendReply(w, reply{http.StatusPreconditionRequired, nil}, nil)
		return
	}
	var input struct {
		Resource string `json:"destination_resource"`
		Path     string `json:"destination_path"`
		Absent   bool   `json:"destination_absent"`
	}
	if !readJSON(w, r, &input) {
		return
	}
	if !input.Absent || !validStorageResource(input.Resource) || !validStoragePath(input.Path) ||
		(resource == input.Resource && relative == input.Path) {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	op := preparedMove{
		source:      indexedPath{resource: resource, relative: relative},
		destination: indexedPath{resource: input.Resource, relative: input.Path},
	}
	select {
	case s.storage.indexing <- struct{}{}:
		defer func() { <-s.storage.indexing }()
	default:
		sendReply(w, reply{http.StatusTooManyRequests, nil}, nil)
		return
	}
	ctx, token := r.Context(), bearer(r)
	old, status, err := s.checkMove(ctx, token, r.Header.Get("If-Match"), &op, false)
	if err != nil || status != http.StatusOK {
		sendReply(w, reply{status, nil}, err)
		return
	}
	op.item, err = s.storage.retainSource(ctx, op.source.target())
	if errors.Is(err, errSourceChanged) || errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrInvalid) || errors.Is(err, unix.ELOOP) {
		sendReply(w, reply{http.StatusConflict, nil}, nil)
		return
	}
	if err != nil {
		sendStorageError(w, err)
		return
	}
	if op.item.Digest != old.Digest || op.item.Size != old.Size {
		_ = s.storage.retained.Remove(op.item.Revision)
		sendReply(w, reply{http.StatusConflict, nil}, nil)
		return
	}
	file, stat, err := s.storage.openWorkingSource(op.source.target())
	if err == nil {
		file.Close()
	}
	if err != nil || sourceFingerprint(stat) != op.item.sourceFingerprint {
		_ = s.storage.retained.Remove(op.item.Revision)
		sendReply(w, reply{http.StatusConflict, nil}, nil)
		return
	}
	op.device, op.inode = inodeIdentity(stat)
	_, status, err = s.checkMove(ctx, token, r.Header.Get("If-Match"), &op, true)
	if err != nil || status != http.StatusOK {
		if err == nil {
			_ = s.storage.retained.Remove(op.item.Revision)
		}
		sendReply(w, reply{status, nil}, err)
		return
	}
	status, err = s.publishMove(ctx, token, op)
	if err != nil || status != http.StatusCreated {
		sendReply(w, reply{status, nil}, err)
		return
	}
	sendReply(w, reply{status, op.item}, nil)
}

func moveAccess(ctx context.Context, tx *sql.Tx, token string, op preparedMove) (account, int, error) {
	user, status, err := deletionAccess(ctx, tx, token, op.source.resource)
	if err != nil || status != http.StatusOK {
		return user, status, err
	}
	status, err = storageAccess(ctx, tx, user, op.destination.resource, 2)
	return user, status, err
}

func occupiedIndex(ctx context.Context, tx *sql.Tx, item indexedPath) (bool, error) {
	var occupied bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM indexed_files WHERE resource=?
		AND (path=? OR substr(path,1,length(?)+1)=?||'/' OR substr(?,1,length(path)+1)=path||'/'))
		OR EXISTS(SELECT 1 FROM folder_revisions WHERE resource=? AND path=?)`,
		item.resource, item.relative, item.relative, item.relative, item.relative, item.resource, item.relative).Scan(&occupied)
	return occupied, err
}

func (s *state) checkMove(ctx context.Context, token, match string, op *preparedMove, persist bool) (indexedRevision, int, error) {
	var old indexedRevision
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return old, 0, err
	}
	defer tx.Rollback()
	user, status, err := moveAccess(ctx, tx, token, *op)
	if err != nil || status != http.StatusOK {
		return old, status, err
	}
	for _, item := range []indexedPath{op.source, op.destination} {
		pending, err := preparedConflict(ctx, tx, item.resource, item.relative)
		if err != nil {
			return old, 0, err
		}
		if pending {
			return old, http.StatusConflict, nil
		}
	}
	old, err = currentRevision(ctx, tx, op.source.resource, op.source.relative)
	if errors.Is(err, sql.ErrNoRows) {
		return old, http.StatusConflict, nil
	}
	if err != nil {
		return old, 0, err
	}
	if match != strconv.Quote(old.Revision) {
		return old, http.StatusConflict, nil
	}
	occupied, err := occupiedIndex(ctx, tx, op.destination)
	if err != nil {
		return old, 0, err
	}
	if occupied {
		return old, http.StatusConflict, nil
	}
	reservation, status, err := checkMoveQuota(ctx, tx, op.source, op.destination, op.item.Revision, false)
	if err != nil || status != http.StatusOK {
		return old, status, err
	}
	if !persist {
		return old, http.StatusOK, nil
	}
	op.source.revision = old.Revision
	op.actor = user.ID
	if err := s.storage.ensurePersonalRoot(op.destination.resource); err != nil {
		return old, 0, err
	}
	if err := saveMoveQuota(ctx, tx, op.item.Revision, reservation); err != nil {
		return old, 0, err
	}
	if status, err := attachSyncMutation(ctx, tx, op.item.Revision); status != http.StatusOK || err != nil {
		return old, status, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO prepared_moves VALUES(?,?,?,?,?,?,?,?,?,?,?)",
		op.source.resource, op.source.relative, op.source.revision, op.destination.resource, op.destination.relative,
		op.item.Revision, op.item.Digest, op.item.Size, op.device, op.inode, op.actor); err != nil {
		return old, 0, err
	}
	return old, http.StatusOK, tx.Commit()
}

func (s *state) publishMove(ctx context.Context, token string, op preparedMove) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	_, status, err := moveAccess(ctx, tx, token, op)
	if err != nil {
		return 0, err
	}
	if status != http.StatusOK {
		return s.abortMove(ctx, tx, op, status)
	}
	_, status, err = checkMoveQuota(ctx, tx, op.source, op.destination, op.item.Revision, false)
	if err != nil {
		return 0, err
	}
	if status != http.StatusOK {
		return s.abortMove(ctx, tx, op, status)
	}
	if !s.matchesMoveFile(ctx, op, op.source) {
		return s.abortMove(ctx, tx, op, http.StatusConflict)
	}
	source, destination, err := s.storage.openMoveParents(op)
	if errors.Is(err, fs.ErrNotExist) {
		return s.abortMove(ctx, tx, op, http.StatusNotFound)
	}
	if errors.Is(err, unix.EXDEV) || errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
		return s.abortMove(ctx, tx, op, http.StatusBadRequest)
	}
	if err != nil {
		return 0, err
	}
	defer source.Close()
	defer destination.Close()
	err = unix.Renameat2(int(source.Fd()), path.Base(op.source.relative), int(destination.Fd()), path.Base(op.destination.relative), unix.RENAME_NOREPLACE)
	if errors.Is(err, fs.ErrExist) || errors.Is(err, fs.ErrNotExist) {
		return s.abortMove(ctx, tx, op, http.StatusConflict)
	}
	if errors.Is(err, unix.EXDEV) {
		if err := tx.Rollback(); err != nil {
			return 0, err
		}
		return s.startCrossMove(ctx, token, op)
	}
	if err != nil {
		return 0, err
	}
	if !s.matchesMoveFile(ctx, op, op.destination) || !s.storage.originalMissing(op.source) {
		return 0, errSourceChanged
	}
	if err := syncMoveParents(source, destination); err != nil {
		return 0, err
	}
	if err := finishMove(ctx, tx, op); err != nil {
		return 0, err
	}
	return http.StatusCreated, tx.Commit()
}

func (s *fileStorage) openMoveParents(op preparedMove) (*os.File, *os.File, error) {
	source, err := s.openWorkingDirectory(path.Dir(op.source.target()))
	if err != nil {
		return nil, nil, err
	}
	destination, err := s.openWorkingDirectory(path.Dir(op.destination.target()))
	if err != nil {
		source.Close()
		return nil, nil, err
	}
	return source, destination, nil
}

func syncMoveParents(source, destination *os.File) error {
	if err := destination.Sync(); err != nil {
		return err
	}
	return source.Sync()
}

func (s *state) matchesMoveFile(ctx context.Context, op preparedMove, location indexedPath) bool {
	file, stat, err := s.storage.openWorkingSource(location.target())
	if err != nil || !verifiedIdentity(ctx, file, stat, op.item, op.device, op.inode) {
		return false
	}
	copies := []indexedRevision{op.item, {Revision: op.source.revision, Digest: op.item.Digest, Size: op.item.Size}}
	for _, item := range copies {
		copy, err := s.storage.retained.Open(item.Revision)
		if err != nil {
			return false
		}
		err = verifyRetained(ctx, copy, item)
		copy.Close()
		if err != nil {
			return false
		}
	}
	return true
}

func (s *state) abortMove(ctx context.Context, tx *sql.Tx, op preparedMove, status int) (int, error) {
	if err := releaseMoveQuota(ctx, tx, op.item.Revision); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM prepared_moves WHERE revision=?", op.item.Revision); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	_ = s.storage.retained.Remove(op.item.Revision)
	return status, nil
}

func finishMove(ctx context.Context, tx *sql.Tx, op preparedMove) error {
	source, destination := op.source, op.destination
	var owner sql.NullInt64
	if err := tx.QueryRowContext(ctx, "SELECT (SELECT owner FROM file_owners WHERE resource=? AND path=?)",
		source.resource, source.relative).Scan(&owner); err != nil {
		return err
	}
	if err := retireIndex(ctx, tx, source, source.revision, op.actor, time.Now().Unix()); err != nil {
		return err
	}
	if err := publishIndex(ctx, tx, op.actor, destination.resource, destination.relative, op.item); err != nil {
		return err
	}
	if owner.Valid {
		if _, err := tx.ExecContext(ctx, "INSERT INTO file_owners VALUES(?,?,?) ON CONFLICT DO NOTHING",
			destination.resource, destination.relative, owner.Int64); err != nil {
			return err
		}
	}
	if err := releaseMoveQuota(ctx, tx, op.item.Revision); err != nil {
		return err
	}
	if err := finishSyncMutation(ctx, tx, op.item.Revision, http.StatusCreated, op.item); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM prepared_moves WHERE revision=?", op.item.Revision)
	return err
}

func (s *state) recoverMoves(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, "SELECT * FROM prepared_moves")
	if err != nil {
		return err
	}
	defer rows.Close()
	var operations []preparedMove
	for rows.Next() {
		var op preparedMove
		if err := rows.Scan(&op.source.resource, &op.source.relative, &op.source.revision, &op.destination.resource,
			&op.destination.relative, &op.item.Revision, &op.item.Digest, &op.item.Size, &op.device, &op.inode, &op.actor); err != nil {
			return err
		}
		operations = append(operations, op)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, op := range operations {
		if err := s.recoverMove(ctx, op); err != nil {
			return err
		}
	}
	return nil
}

func (s *state) recoverMove(ctx context.Context, op preparedMove) error {
	cross, err := s.loadCrossMove(ctx, op)
	if err != nil {
		return err
	}
	if cross != nil {
		return s.recoverCrossMove(ctx, *cross)
	}
	moved := s.matchesMoveFile(ctx, op, op.destination) && s.storage.originalMissing(op.source)
	if !moved && !s.matchesMoveFile(ctx, op, op.source) {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if !moved {
		_, err := s.abortMove(ctx, tx, op, http.StatusNoContent)
		return err
	}
	source, destination, err := s.storage.openMoveParents(op)
	if err != nil {
		return err
	}
	defer source.Close()
	defer destination.Close()
	if err := syncMoveParents(source, destination); err != nil {
		return err
	}
	if err := finishMove(ctx, tx, op); err != nil {
		return err
	}
	return tx.Commit()
}
