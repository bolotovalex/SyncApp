package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path"
	"strconv"

	"golang.org/x/sys/unix"
)

func migrateDeletion(ctx context.Context, tx *sql.Tx) error {
	for _, query := range []string{
		`CREATE TABLE prepared_deletes (
			resource TEXT NOT NULL, path TEXT NOT NULL, revision TEXT NOT NULL REFERENCES file_revisions(revision),
			staged TEXT NOT NULL UNIQUE, actor INTEGER NOT NULL REFERENCES users(id),
			device TEXT NOT NULL, inode TEXT NOT NULL, PRIMARY KEY(resource,path)
		)`,
		"ALTER TABLE storage_trash ADD COLUMN staged TEXT NOT NULL DEFAULT ''",
		`CREATE TABLE trash_stage_cleanup (
			staged TEXT PRIMARY KEY, digest TEXT NOT NULL, size INTEGER NOT NULL
		)`,
		"PRAGMA user_version=9",
	} {
		if _, err := tx.ExecContext(ctx, query); err != nil {
			return err
		}
	}
	return nil
}

type preparedDelete struct {
	indexedPath
	item                  indexedRevision
	staged, device, inode string
	actor                 int64
}

func (s *state) deleteFile(w http.ResponseWriter, r *http.Request) {
	resource, relative, ok := storageTarget(r)
	if !ok {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	if len(r.Header.Values("If-Match")) != 1 || r.Header.Get("If-None-Match") != "" {
		sendReply(w, reply{http.StatusPreconditionRequired, nil}, nil)
		return
	}
	select {
	case s.storage.indexing <- struct{}{}:
		defer func() { <-s.storage.indexing }()
	default:
		sendReply(w, reply{http.StatusTooManyRequests, nil}, nil)
		return
	}
	op := preparedDelete{indexedPath: indexedPath{resource: resource, relative: relative}, staged: "delete-" + rand.Text()}
	status, err := s.prepareDelete(r.Context(), bearer(r), r.Header.Get("If-Match"), &op)
	if err == nil && status == http.StatusOK {
		status, err = s.publishDelete(r.Context(), bearer(r), op)
	}
	sendReply(w, reply{status, nil}, err)
}

func deletionAccess(ctx context.Context, tx *sql.Tx, token, resource string) (account, int, error) {
	user, err := sessionAccount(ctx, tx, token)
	if errors.Is(err, sql.ErrNoRows) {
		return user, http.StatusUnauthorized, nil
	}
	if err != nil {
		return user, 0, err
	}
	status, err := storageAccess(ctx, tx, user, resource, 2)
	return user, status, err
}

func (s *state) prepareDelete(ctx context.Context, token, match string, op *preparedDelete) (int, error) {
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
	item, err := currentRevision(ctx, tx, op.resource, op.relative)
	if errors.Is(err, sql.ErrNoRows) {
		return http.StatusConflict, nil
	}
	if err != nil {
		return 0, err
	}
	if match != strconv.Quote(item.Revision) {
		return http.StatusConflict, nil
	}
	op.item = item
	op.revision = item.Revision
	op.actor = user.ID
	file, stat, err := s.storage.openWorkingSource(op.target())
	if err != nil {
		return http.StatusConflict, nil
	}
	defer file.Close()
	if err := verifyRetained(ctx, file, item); err != nil {
		return http.StatusConflict, nil
	}
	retained, err := s.storage.retained.Open(item.Revision)
	if err != nil {
		return 0, err
	}
	defer retained.Close()
	if err := verifyRetained(ctx, retained, item); err != nil {
		return 0, err
	}
	op.device, op.inode = inodeIdentity(stat)
	if status, err := attachSyncMutation(ctx, tx, op.staged); status != http.StatusOK || err != nil {
		return status, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO prepared_deletes VALUES (?,?,?,?,?,?,?)",
		op.resource, op.relative, op.revision, op.staged, op.actor, op.device, op.inode); err != nil {
		return 0, err
	}
	return http.StatusOK, tx.Commit()
}

func (s *state) publishDelete(ctx context.Context, token string, op preparedDelete) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	_, status, err := deletionAccess(ctx, tx, token, op.resource)
	if err != nil {
		return 0, err
	}
	if status != http.StatusOK {
		if err := forgetDelete(ctx, tx, op.staged); err != nil {
			return 0, err
		}
		return status, tx.Commit()
	}
	parent, err := s.storage.openWorkingDirectory(path.Dir(op.target()))
	if err != nil {
		return 0, err
	}
	defer parent.Close()
	stage, err := s.storage.openWriteStage(op.resource, op.device)
	if err != nil {
		return 0, err
	}
	defer stage.Close()
	err = unix.Renameat2(int(parent.Fd()), path.Base(op.relative), int(stage.Fd()), op.staged, unix.RENAME_NOREPLACE)
	if errors.Is(err, fs.ErrNotExist) {
		if err := forgetDelete(ctx, tx, op.staged); err != nil {
			return 0, err
		}
		return http.StatusConflict, tx.Commit()
	}
	if err != nil {
		return 0, err
	}
	if err := s.verifyStagedDelete(ctx, stage, op); err != nil {
		return 0, err
	}
	if err := syncMoveParents(parent, stage); err != nil {
		return 0, err
	}
	if err := s.finishDelete(ctx, tx, stage, op); err != nil {
		return 0, err
	}
	return http.StatusNoContent, tx.Commit()
}

func openStagedFile(root *os.File, name string) (*os.File, unix.Stat_t, error) {
	var stat unix.Stat_t
	fd, err := unix.Openat(int(root.Fd()), name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, stat, err
	}
	defer unix.Close(fd)
	if err := unix.Fstat(fd, &stat); err != nil {
		return nil, stat, err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Nlink != 1 {
		return nil, stat, fs.ErrInvalid
	}
	file, err := os.Open("/proc/self/fd/" + strconv.Itoa(fd))
	return file, stat, err
}

func (s *state) verifyStagedDelete(ctx context.Context, stage *os.File, op preparedDelete) error {
	file, stat, err := openStagedFile(stage, op.staged)
	if err != nil {
		return err
	}
	defer file.Close()
	device, inode := inodeIdentity(stat)
	if device != op.device || inode != op.inode || !s.storage.originalMissing(op.indexedPath) {
		return errSourceChanged
	}
	return verifyRetained(ctx, file, op.item)
}

func (s *state) finishDelete(ctx context.Context, tx *sql.Tx, stage *os.File, op preparedDelete) error {
	stageDevice, stageInode, err := directoryIdentity(stage)
	if err != nil {
		return err
	}
	globalDevice, _, err := directoryIdentity(s.storage.staging)
	if err != nil {
		return err
	}
	staged := op.staged
	if stageDevice != globalDevice {
		if _, err := tx.ExecContext(ctx, "INSERT INTO cross_move_cleanup VALUES(?,?,?,?,?,?,?,?)", staged, op.resource,
			op.item.Digest, op.item.Size, stageDevice, stageInode, op.device, op.inode); err != nil {
			return err
		}
		staged = ""
	}
	if err := commitTrash(ctx, tx, op.indexedPath, op.revision, op.actor, staged); err != nil {
		return err
	}
	if err := finishSyncMutation(ctx, tx, op.staged, http.StatusNoContent, nil); err != nil {
		return err
	}
	return forgetDelete(ctx, tx, op.staged)
}

func forgetDelete(ctx context.Context, tx *sql.Tx, staged string) error {
	_, err := tx.ExecContext(ctx, "DELETE FROM prepared_deletes WHERE staged=?", staged)
	return err
}

func (s *state) recoverDeletes(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT p.resource,p.path,p.revision,p.staged,p.actor,p.device,p.inode,r.digest,r.size
		FROM prepared_deletes p JOIN file_revisions r ON p.revision=r.revision`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var operations []preparedDelete
	for rows.Next() {
		var op preparedDelete
		if err := rows.Scan(&op.resource, &op.relative, &op.revision, &op.staged, &op.actor, &op.device, &op.inode, &op.item.Digest, &op.item.Size); err != nil {
			return err
		}
		op.item.Revision = op.revision
		operations = append(operations, op)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, op := range operations {
		if err := s.recoverDelete(ctx, op); err != nil {
			return err
		}
	}
	return nil
}

func (s *state) recoverDelete(ctx context.Context, op preparedDelete) error {
	stage, err := s.storage.openWriteStage(op.resource, op.device)
	if err != nil {
		return nil
	}
	defer stage.Close()
	err = s.verifyStagedDelete(ctx, stage, op)
	if errors.Is(err, fs.ErrNotExist) {
		file, stat, err := s.storage.openWorkingSource(op.target())
		if err != nil {
			return nil
		}
		defer file.Close()
		device, inode := inodeIdentity(stat)
		if device != op.device || inode != op.inode || verifyRetained(ctx, file, op.item) != nil {
			return nil
		}
		_, err = s.db.ExecContext(ctx, "DELETE FROM prepared_deletes WHERE staged=?", op.staged)
		return err
	}
	if err != nil {
		return nil
	}
	parent, err := s.storage.openWorkingDirectory(path.Dir(op.target()))
	if err != nil {
		return nil
	}
	defer parent.Close()
	if err := syncMoveParents(parent, stage); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.finishDelete(ctx, tx, stage, op); err != nil {
		return err
	}
	return tx.Commit()
}
