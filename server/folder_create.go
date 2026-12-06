package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path"
	"time"

	"golang.org/x/sys/unix"
)

func migrateFolders(ctx context.Context, tx *sql.Tx) error {
	for _, query := range []string{
		`CREATE TABLE prepared_folders (
			resource TEXT NOT NULL, path TEXT NOT NULL, revision TEXT NOT NULL UNIQUE,
			device TEXT NOT NULL, inode TEXT NOT NULL, actor INTEGER NOT NULL REFERENCES users(id),
			PRIMARY KEY(resource,path)
		)`,
		`ALTER TABLE change_log ADD COLUMN is_directory INTEGER NOT NULL DEFAULT 0 CHECK(is_directory IN (0,1))`,
		"PRAGMA user_version=12",
	} {
		if _, err := tx.ExecContext(ctx, query); err != nil {
			return err
		}
	}
	return nil
}

type preparedFolder struct {
	indexedPath
	device, inode  string
	actor          int64
	oldRevision    string
	recursive      bool
	restoreEntries []treeEntry
	restoreSize    int64
}

func (s *state) createFolder(w http.ResponseWriter, r *http.Request) {
	resource, relative, ok := storageTarget(r)
	if !ok {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	s.createFolderAt(w, r, resource, relative, nil)
}

func (s *state) createFolderAt(w http.ResponseWriter, r *http.Request, resource, relative string, archive []treeEntry) {
	if len(r.Header.Values("If-None-Match")) != 1 || r.Header.Get("If-None-Match") != "*" || len(r.Header.Values("If-Match")) != 0 {
		sendReply(w, reply{http.StatusPreconditionRequired, nil}, nil)
		return
	}
	ctx, token := r.Context(), bearer(r)
	op := preparedFolder{indexedPath: indexedPath{resource: resource, relative: relative, revision: "folder-" + rand.Text()}}
	size, err := restoreTreeSize(relative, archive)
	if err != nil {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	op.restoreSize = size
	status, err := s.prepareFolder(ctx, token, &op, false)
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
	stage, err := s.storage.openWriteStage(resource, "")
	if err != nil {
		sendStorageError(w, err)
		return
	}
	defer stage.Close()
	staging := fileStorage{staging: stage, retained: s.storage.retained}
	if err := staging.stageFolderRestore(ctx, &op, archive); err != nil {
		sendStorageError(w, err)
		return
	}
	status, err = s.prepareFolder(ctx, token, &op, true)
	if err != nil || status != http.StatusOK {
		if err == nil {
			staging.discardFolderOperation(ctx, op)
		}
		sendReply(w, reply{status, nil}, err)
		return
	}
	status, err = s.publishFolder(ctx, token, op)
	if err != nil || status != http.StatusCreated {
		sendReply(w, reply{status, nil}, err)
		return
	}
	sendReply(w, reply{status, map[string]string{"revision": op.revision}}, nil)
}

func (s *fileStorage) stageFolder(op *preparedFolder) error {
	if err := unix.Mkdirat(int(s.staging.Fd()), op.revision, 0700); err != nil {
		return err
	}
	success := false
	defer func() {
		if !success {
			s.discardFolder(op.revision)
		}
	}()
	dir, err := openDataDirectory(s.staging, op.revision)
	if err != nil {
		return err
	}
	defer dir.Close()
	op.device, op.inode, err = directoryIdentity(dir)
	if err != nil {
		return err
	}
	if err := dir.Sync(); err != nil {
		return err
	}
	if err := s.staging.Sync(); err != nil {
		return err
	}
	success = true
	return nil
}

func (s *fileStorage) discardFolder(name string) {
	_ = unix.Unlinkat(int(s.staging.Fd()), name, unix.AT_REMOVEDIR)
}

func directoryIdentity(dir *os.File) (string, string, error) {
	var stat unix.Stat_t
	if err := unix.Fstat(int(dir.Fd()), &stat); err != nil {
		return "", "", err
	}
	device, inode := inodeIdentity(stat)
	return device, inode, nil
}

func folderIdentityMatches(dir *os.File, op preparedFolder) bool {
	device, inode, err := directoryIdentity(dir)
	return err == nil && device == op.device && inode == op.inode
}

func (s *state) prepareFolder(ctx context.Context, token string, op *preparedFolder, persist bool) (int, error) {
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
	occupied, err := occupiedIndex(ctx, tx, op.indexedPath)
	if err != nil {
		return 0, err
	}
	if occupied {
		return http.StatusConflict, nil
	}
	status, err = checkTreeQuota(ctx, tx, user, *op)
	if err != nil || status != http.StatusOK {
		return status, err
	}
	if !persist {
		return http.StatusOK, nil
	}
	if err := s.storage.ensurePersonalRoot(op.resource); err != nil {
		return 0, err
	}
	op.actor = user.ID
	if status, err := attachSyncMutation(ctx, tx, op.revision); status != http.StatusOK || err != nil {
		return status, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO prepared_folders(resource,path,revision,device,inode,actor) VALUES(?,?,?,?,?,?)",
		op.resource, op.relative, op.revision, op.device, op.inode, op.actor); err != nil {
		return 0, err
	}
	if len(op.restoreEntries) > 0 {
		entries, err := json.Marshal(op.restoreEntries)
		if err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO prepared_tree_restores VALUES(?,?,?,?)", op.revision, op.actor, op.restoreSize, entries); err != nil {
			return 0, err
		}
	}
	return http.StatusOK, tx.Commit()
}

func (s *state) publishFolder(ctx context.Context, token string, op preparedFolder) (int, error) {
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
		return s.abortFolder(ctx, tx, op, status)
	}
	status, err = checkTreeQuota(ctx, tx, user, op)
	if err != nil {
		return 0, err
	}
	if status != http.StatusOK {
		return s.abortFolder(ctx, tx, op, status)
	}
	parent, err := s.storage.openWorkingDirectory(path.Dir(op.target()))
	if errors.Is(err, fs.ErrNotExist) {
		return s.abortFolder(ctx, tx, op, http.StatusNotFound)
	}
	if errors.Is(err, unix.EXDEV) || errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
		return s.abortFolder(ctx, tx, op, http.StatusBadRequest)
	}
	if err != nil {
		return 0, err
	}
	defer parent.Close()
	stage, err := s.storage.openWriteStage(op.resource, op.device)
	if err != nil {
		return 0, err
	}
	defer stage.Close()
	err = unix.Renameat2(int(stage.Fd()), op.revision, int(parent.Fd()), path.Base(op.relative), unix.RENAME_NOREPLACE)
	if errors.Is(err, fs.ErrExist) {
		return s.abortFolder(ctx, tx, op, http.StatusConflict)
	}
	if errors.Is(err, unix.ENOSPC) || errors.Is(err, unix.EDQUOT) {
		return s.abortFolder(ctx, tx, op, http.StatusInsufficientStorage)
	}
	if err != nil {
		return 0, err
	}
	published, err := s.storage.openWorkingDirectory(op.target())
	if err != nil {
		return 0, err
	}
	defer published.Close()
	if !folderIdentityMatches(published, op) {
		return 0, errSourceChanged
	}
	if err := s.verifyRestoredFolder(ctx, published, op); err != nil {
		return 0, err
	}
	if err := syncMoveParents(parent, stage); err != nil {
		return 0, err
	}
	if err := finishFolder(ctx, tx, op); err != nil {
		return 0, err
	}
	return http.StatusCreated, tx.Commit()
}

func (s *state) abortFolder(ctx context.Context, tx *sql.Tx, op preparedFolder, status int) (int, error) {
	if _, err := tx.ExecContext(ctx, "DELETE FROM prepared_folders WHERE revision=?", op.revision); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if op.oldRevision == "" {
		stage, err := s.storage.openWriteStage(op.resource, op.device)
		if err == nil {
			defer stage.Close()
			staged, err := openDataDirectory(stage, op.revision)
			if err == nil {
				defer staged.Close()
				if folderIdentityMatches(staged, op) {
					staging := fileStorage{staging: stage, retained: s.storage.retained}
					staging.discardFolderOperation(ctx, op)
				}
			}
		}
	}
	return status, nil
}

func finishFolder(ctx context.Context, tx *sql.Tx, op preparedFolder) error {
	if err := publishFolderMetadata(ctx, tx, op); err != nil {
		return err
	}
	if err := finishSyncMutation(ctx, tx, op.revision, http.StatusCreated, map[string]string{"revision": op.revision}); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM prepared_folders WHERE revision=?", op.revision)
	return err
}

func publishFolderMetadata(ctx context.Context, tx *sql.Tx, op preparedFolder) error {
	if _, err := tx.ExecContext(ctx, "INSERT INTO folder_revisions VALUES(?,?,?)", op.resource, op.relative, op.revision); err != nil {
		return err
	}
	if len(op.restoreEntries) > 0 {
		if err := finishRestoredTree(ctx, tx, op); err != nil {
			return err
		}
	}
	if err := touchAncestors(ctx, tx, op.resource, op.relative); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO change_log(resource,path,revision,actor,committed_at,is_directory)
		VALUES(?,?,?,?,?,1)`, op.resource, op.relative, op.revision, op.actor, time.Now().Unix()); err != nil {
		return err
	}
	return nil
}

func (s *state) recoverFolders(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT p.resource,p.path,p.revision,p.device,p.inode,p.actor,p.old_revision,p.recursive,t.entries
		FROM prepared_folders p LEFT JOIN prepared_tree_restores t ON t.revision=p.revision`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var operations []preparedFolder
	for rows.Next() {
		var op preparedFolder
		var manifest []byte
		if err := rows.Scan(&op.resource, &op.relative, &op.revision, &op.device, &op.inode, &op.actor, &op.oldRevision, &op.recursive, &manifest); err != nil {
			return err
		}
		if len(manifest) > 0 {
			if err := json.Unmarshal(manifest, &op.restoreEntries); err != nil {
				return err
			}
		}
		operations = append(operations, op)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, op := range operations {
		recoverOperation := s.recoverFolder
		if op.oldRevision != "" {
			recoverOperation = s.recoverFolderDelete
		}
		if err := recoverOperation(ctx, op); err != nil {
			return err
		}
	}
	return nil
}

func (s *state) recoverFolder(ctx context.Context, op preparedFolder) error {
	stage, err := s.storage.openWriteStage(op.resource, op.device)
	if err != nil {
		return nil
	}
	defer stage.Close()
	staged, stagingErr := openDataDirectory(stage, op.revision)
	if stagingErr == nil {
		matches := folderIdentityMatches(staged, op)
		staged.Close()
		if !matches {
			return nil
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		_, err = s.abortFolder(ctx, tx, op, http.StatusNoContent)
		return err
	}
	if !errors.Is(stagingErr, fs.ErrNotExist) {
		return nil
	}
	published, err := s.storage.openWorkingDirectory(op.target())
	if err != nil {
		return nil
	}
	defer published.Close()
	if !folderIdentityMatches(published, op) {
		return nil
	}
	if err := s.verifyRestoredFolder(ctx, published, op); err != nil {
		return nil
	}
	parent, err := s.storage.openWorkingDirectory(path.Dir(op.target()))
	if err != nil {
		return err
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
	if err := finishFolder(ctx, tx, op); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *state) readFolderRevision(w http.ResponseWriter, r *http.Request) {
	resource, relative, ok := storageTarget(r)
	if !ok {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	s.transaction(w, r, func(ctx context.Context, tx *sql.Tx, user account, _ *http.Request) (reply, error) {
		status, err := storageAccess(ctx, tx, user, resource, 1)
		if err != nil || status != http.StatusOK {
			return reply{status, nil}, err
		}
		pending, err := preparedConflict(ctx, tx, resource, relative)
		if err != nil {
			return reply{}, err
		}
		if pending {
			return reply{http.StatusServiceUnavailable, nil}, nil
		}
		var revision string
		err = tx.QueryRowContext(ctx, "SELECT revision FROM folder_revisions WHERE resource=? AND path=?", resource, relative).Scan(&revision)
		if errors.Is(err, sql.ErrNoRows) {
			return reply{http.StatusNotFound, nil}, nil
		}
		return reply{http.StatusOK, map[string]string{"revision": revision}}, err
	}, true, false)
}
