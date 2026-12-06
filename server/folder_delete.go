package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

func migrateFolderTrash(ctx context.Context, tx *sql.Tx) error {
	for _, query := range []string{
		"ALTER TABLE prepared_folders ADD COLUMN old_revision TEXT NOT NULL DEFAULT ''",
		`CREATE TABLE folder_trash (
			revision TEXT PRIMARY KEY, resource TEXT NOT NULL, path TEXT NOT NULL, deleted_at INTEGER NOT NULL
		)`,
		"CREATE INDEX folder_trash_listing ON folder_trash(resource,deleted_at DESC,revision)",
		"PRAGMA user_version=13",
	} {
		if _, err := tx.ExecContext(ctx, query); err != nil {
			return err
		}
	}
	return nil
}

func (s *state) deleteFolder(w http.ResponseWriter, r *http.Request) {
	resource, relative, ok := storageTarget(r)
	if !ok {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	if len(r.Header.Values("If-Match")) != 1 || len(r.Header.Values("If-None-Match")) != 0 {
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
	op := preparedFolder{indexedPath: indexedPath{resource: resource, relative: relative, revision: "folder-delete-" + rand.Text()}}
	switch r.URL.Query().Get("recursive") {
	case "":
	case "true":
		op.recursive = true
	default:
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	status, err := s.prepareFolderDelete(r.Context(), bearer(r), r.Header.Get("If-Match"), &op)
	if err == nil && status == http.StatusOK {
		status, err = s.publishFolderDelete(r.Context(), bearer(r), op)
	}
	sendReply(w, reply{status, nil}, err)
}

func directoryEmpty(dir *os.File) bool {
	entries, err := dir.ReadDir(1)
	return len(entries) == 0 && errors.Is(err, io.EOF)
}

func (s *state) prepareFolderDelete(ctx context.Context, token, match string, op *preparedFolder) (int, error) {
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
	err = tx.QueryRowContext(ctx, "SELECT revision FROM folder_revisions WHERE resource=? AND path=?",
		op.resource, op.relative).Scan(&op.oldRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return http.StatusConflict, nil
	}
	if err != nil {
		return 0, err
	}
	if match != strconv.Quote(op.oldRevision) {
		return http.StatusConflict, nil
	}
	descendants, err := hasIndexedDescendants(ctx, tx, op.indexedPath)
	if err != nil {
		return 0, err
	}
	if descendants && !op.recursive {
		return http.StatusConflict, nil
	}
	dir, err := s.storage.openWorkingDirectory(op.target())
	if err != nil {
		return http.StatusConflict, nil
	}
	defer dir.Close()
	if !op.recursive && !directoryEmpty(dir) {
		return http.StatusConflict, nil
	}
	if op.recursive {
		if _, err := s.verifyIndexedTree(ctx, tx, *op, dir); err != nil {
			if errors.Is(err, errSourceChanged) {
				return http.StatusConflict, nil
			}
			return 0, err
		}
	}
	op.device, op.inode, err = directoryIdentity(dir)
	if err != nil {
		return 0, err
	}
	op.actor = user.ID
	if status, err := attachSyncMutation(ctx, tx, op.revision); status != http.StatusOK || err != nil {
		return status, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO prepared_folders(resource,path,revision,device,inode,actor,old_revision,recursive)
		VALUES(?,?,?,?,?,?,?,?)`, op.resource, op.relative, op.revision, op.device, op.inode, op.actor, op.oldRevision, op.recursive); err != nil {
		return 0, err
	}
	return http.StatusOK, tx.Commit()
}

func hasIndexedDescendants(ctx context.Context, tx *sql.Tx, item indexedPath) (bool, error) {
	var descendants bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM indexed_files WHERE resource=? AND substr(path,1,length(?)+1)=?||'/')
		OR EXISTS(SELECT 1 FROM folder_revisions WHERE resource=? AND substr(path,1,length(?)+1)=?||'/')`,
		item.resource, item.relative, item.relative, item.resource, item.relative, item.relative).Scan(&descendants)
	return descendants, err
}

func (s *state) publishFolderDelete(ctx context.Context, token string, op preparedFolder) (int, error) {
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
		return s.abortFolder(ctx, tx, op, status)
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
	current, err := openDataDirectory(parent, path.Base(op.relative))
	if err != nil {
		return s.abortFolder(ctx, tx, op, http.StatusConflict)
	}
	verified := folderIdentityMatches(current, op)
	if !op.recursive {
		verified = verified && directoryEmpty(current)
	}
	if op.recursive && verified {
		if _, err := s.verifyIndexedTree(ctx, tx, op, current); err != nil {
			verified = false
		}
	}
	current.Close()
	if !verified {
		return s.abortFolder(ctx, tx, op, http.StatusConflict)
	}
	err = unix.Renameat2(int(parent.Fd()), path.Base(op.relative), int(stage.Fd()), op.revision, unix.RENAME_NOREPLACE)
	if errors.Is(err, fs.ErrNotExist) {
		return s.abortFolder(ctx, tx, op, http.StatusConflict)
	}
	if err != nil {
		return 0, err
	}
	if !op.recursive && !s.matchesDeletedFolder(stage, op) {
		return 0, errSourceChanged
	}
	if err := syncMoveParents(parent, stage); err != nil {
		return 0, err
	}
	if err := s.finishFolderDeletion(ctx, tx, stage, op); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if !op.recursive {
		cleanup := fileStorage{staging: stage}
		cleanup.discardFolder(op.revision)
	}
	return http.StatusNoContent, nil
}

func (s *state) matchesDeletedFolder(stage *os.File, op preparedFolder) bool {
	dir, err := openDataDirectory(stage, op.revision)
	if err != nil {
		return false
	}
	defer dir.Close()
	return folderIdentityMatches(dir, op) && directoryEmpty(dir) && s.storage.originalMissing(op.indexedPath)
}

func finishFolderDelete(ctx context.Context, tx *sql.Tx, op preparedFolder) error {
	if err := retireFolderIndex(ctx, tx, op.indexedPath, op.oldRevision, op.actor); err != nil {
		return err
	}
	if err := finishSyncMutation(ctx, tx, op.revision, http.StatusNoContent, nil); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM prepared_folders WHERE revision=?", op.revision)
	return err
}

func retireFolderIndex(ctx context.Context, tx *sql.Tx, item indexedPath, revision string, actor any) error {
	now := time.Now().Unix()
	for _, operation := range []struct {
		query string
		args  []any
	}{
		{"INSERT INTO folder_trash(revision,resource,path,deleted_at) VALUES(?,?,?,?)", []any{revision, item.resource, item.relative, now}},
		{"DELETE FROM folder_revisions WHERE resource=? AND path=? AND revision=?", []any{item.resource, item.relative, revision}},
		{`INSERT INTO change_log(resource,path,revision,actor,committed_at,kind,is_directory)
		 VALUES(?,?,?,?,?,'delete',1)`, []any{item.resource, item.relative, revision, actor, now}},
	} {
		if _, err := tx.ExecContext(ctx, operation.query, operation.args...); err != nil {
			return err
		}
	}
	return touchAncestors(ctx, tx, item.resource, item.relative)
}

func (s *state) recoverFolderDelete(ctx context.Context, op preparedFolder) error {
	stage, err := s.storage.openWriteStage(op.resource, op.device)
	if err != nil {
		return nil
	}
	defer stage.Close()
	if op.recursive {
		return s.recoverRecursiveDelete(ctx, stage, op)
	}
	if !s.matchesDeletedFolder(stage, op) {
		staged, err := openDataDirectory(stage, op.revision)
		if err == nil {
			staged.Close()
			return nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		original, err := s.storage.openWorkingDirectory(op.target())
		if err != nil {
			return nil
		}
		defer original.Close()
		if !folderIdentityMatches(original, op) {
			return nil
		}
		_, err = s.db.ExecContext(ctx, "DELETE FROM prepared_folders WHERE revision=?", op.revision)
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
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.finishFolderDeletion(ctx, tx, stage, op); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	cleanup := fileStorage{staging: stage}
	cleanup.discardFolder(op.revision)
	return nil
}

func (s *state) restoreFolder(w http.ResponseWriter, r *http.Request) {
	resource, relative, ok := storageTarget(r)
	if !ok {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	var input struct {
		Path     string `json:"source_path"`
		Revision string `json:"revision"`
	}
	if !readJSON(w, r, &input) {
		return
	}
	if !validStoragePath(input.Path) || input.Revision == "" {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	archive, status, err := s.authorizeFolderRestore(r.Context(), bearer(r), resource, input.Path, input.Revision)
	if err != nil || status != http.StatusOK {
		sendReply(w, reply{status, nil}, err)
		return
	}
	s.createFolderAt(w, r, resource, relative, archive)
}

func (s *state) authorizeFolderRestore(ctx context.Context, token, resource, relative, revision string) ([]treeEntry, int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	_, status, err := deletionAccess(ctx, tx, token, resource)
	if err != nil || status != http.StatusOK {
		return nil, status, err
	}
	var recursive bool
	var archiveRoot sql.NullString
	err = tx.QueryRowContext(ctx, "SELECT recursive,archive_root FROM folder_trash WHERE resource=? AND path=? AND revision=?",
		resource, relative, revision).Scan(&recursive, &archiveRoot)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, http.StatusNotFound, nil
	}
	if err != nil {
		return nil, 0, err
	}
	if !recursive {
		return nil, http.StatusOK, nil
	}
	if !archiveRoot.Valid {
		return nil, http.StatusConflict, nil
	}
	return readTreeArchive(ctx, tx, resource, relative, archiveRoot.String)
}
