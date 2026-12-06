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
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func migrateTreeMoves(ctx context.Context, tx *sql.Tx) error {
	for _, query := range []string{
		`CREATE TABLE prepared_tree_moves (
			resource TEXT NOT NULL, path TEXT NOT NULL, old_revision TEXT NOT NULL,
			destination_resource TEXT NOT NULL, destination_path TEXT NOT NULL, revision TEXT PRIMARY KEY,
			device TEXT NOT NULL, inode TEXT NOT NULL, actor INTEGER NOT NULL REFERENCES users(id), entries BLOB NOT NULL,
			UNIQUE(resource,path), UNIQUE(destination_resource,destination_path)
		)`,
		"PRAGMA user_version=16",
	} {
		if _, err := tx.ExecContext(ctx, query); err != nil {
			return err
		}
	}
	return nil
}

type preparedTreeMove struct {
	source, destination preparedFolder
}

func (s *state) moveFolderTree(w http.ResponseWriter, r *http.Request) {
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
		(resource == input.Resource && (relative == input.Path || strings.HasPrefix(input.Path, relative+"/") || strings.HasPrefix(relative, input.Path+"/"))) {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	select {
	case s.storage.indexing <- struct{}{}:
		defer func() { <-s.storage.indexing }()
	default:
		sendReply(w, reply{http.StatusTooManyRequests, nil}, nil)
		return
	}
	ctx, token, match := r.Context(), bearer(r), r.Header.Get("If-Match")
	op := preparedTreeMove{
		source:      preparedFolder{indexedPath: indexedPath{resource: resource, relative: relative}},
		destination: preparedFolder{indexedPath: indexedPath{resource: input.Resource, relative: input.Path, revision: "folder-" + rand.Text()}},
	}
	entries, status, err := s.prepareTreeMove(ctx, token, match, &op, false)
	if err != nil || status != http.StatusOK {
		sendReply(w, reply{status, nil}, err)
		return
	}
	if _, err := restoreTreeSize(input.Path, entries); err != nil {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	if err := s.retainTreeMove(ctx, &op, entries); err != nil {
		s.storage.discardTreeMoveCopies(op)
		if errors.Is(err, errSourceChanged) || errors.Is(err, fs.ErrNotExist) {
			sendReply(w, reply{http.StatusConflict, nil}, nil)
		} else {
			sendStorageError(w, err)
		}
		return
	}
	_, status, err = s.prepareTreeMove(ctx, token, match, &op, true)
	if err != nil || status != http.StatusOK {
		if err == nil {
			s.storage.discardTreeMoveCopies(op)
		}
		sendReply(w, reply{status, nil}, err)
		return
	}
	status, err = s.publishTreeMove(ctx, token, op)
	if err != nil || status != http.StatusCreated {
		sendReply(w, reply{status, nil}, err)
		return
	}
	sendReply(w, reply{status, map[string]string{"revision": op.destination.revision}}, nil)
}

func treeMoveAccess(ctx context.Context, tx *sql.Tx, token string, op preparedTreeMove) (account, int, error) {
	return moveAccess(ctx, tx, token, preparedMove{source: op.source.indexedPath, destination: op.destination.indexedPath})
}

func (s *state) prepareTreeMove(ctx context.Context, token, match string, op *preparedTreeMove, persist bool) ([]treeEntry, int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	user, status, err := treeMoveAccess(ctx, tx, token, *op)
	if err != nil || status != http.StatusOK {
		return nil, status, err
	}
	for _, item := range []indexedPath{op.source.indexedPath, op.destination.indexedPath} {
		pending, err := preparedConflict(ctx, tx, item.resource, item.relative)
		if err != nil {
			return nil, 0, err
		}
		if pending {
			return nil, http.StatusConflict, nil
		}
	}
	err = tx.QueryRowContext(ctx, "SELECT revision FROM folder_revisions WHERE resource=? AND path=?",
		op.source.resource, op.source.relative).Scan(&op.source.oldRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, http.StatusConflict, nil
	}
	if err != nil {
		return nil, 0, err
	}
	if match != strconv.Quote(op.source.oldRevision) {
		return nil, http.StatusConflict, nil
	}
	occupied, err := occupiedIndex(ctx, tx, op.destination.indexedPath)
	if err != nil {
		return nil, 0, err
	}
	if occupied {
		return nil, http.StatusConflict, nil
	}
	reservation, status, err := checkMoveQuota(ctx, tx, op.source.indexedPath, op.destination.indexedPath, op.destination.revision, true)
	if err != nil || status != http.StatusOK {
		return nil, status, err
	}
	if !persist {
		dir, err := s.storage.openWorkingDirectory(op.source.target())
		if err != nil {
			return nil, http.StatusConflict, nil
		}
		defer dir.Close()
		op.source.device, op.source.inode, err = directoryIdentity(dir)
		if err != nil {
			return nil, 0, err
		}
		entries, err := s.verifyIndexedTree(ctx, tx, op.source, dir)
		if errors.Is(err, errSourceChanged) {
			return nil, http.StatusConflict, nil
		}
		return entries, http.StatusOK, err
	}
	op.destination.actor = user.ID
	if err := s.storage.ensurePersonalRoot(op.destination.resource); err != nil {
		return nil, 0, err
	}
	if err := saveMoveQuota(ctx, tx, op.destination.revision, reservation); err != nil {
		return nil, 0, err
	}
	raw, err := json.Marshal(op.destination.restoreEntries)
	if err != nil {
		return nil, 0, err
	}
	if status, err := attachSyncMutation(ctx, tx, op.destination.revision); status != http.StatusOK || err != nil {
		return nil, status, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO prepared_tree_moves VALUES(?,?,?,?,?,?,?,?,?,?)",
		op.source.resource, op.source.relative, op.source.oldRevision, op.destination.resource, op.destination.relative,
		op.destination.revision, op.source.device, op.source.inode, op.destination.actor, raw); err != nil {
		return nil, 0, err
	}
	return nil, http.StatusOK, tx.Commit()
}

func (s *state) retainTreeMove(ctx context.Context, op *preparedTreeMove, entries []treeEntry) error {
	for _, item := range entries {
		if item.Directory {
			item.Revision = "folder-" + rand.Text()
		} else {
			clone, err := s.storage.retainSource(ctx, op.source.target()+"/"+item.Path)
			if err != nil {
				return err
			}
			if clone.Size != item.Size || clone.Digest != item.Digest {
				_ = s.storage.retained.Remove(clone.Revision)
				return errSourceChanged
			}
			item.indexedRevision = clone
		}
		op.destination.restoreEntries = append(op.destination.restoreEntries, item)
	}
	return nil
}

func (s *fileStorage) discardTreeMoveCopies(op preparedTreeMove) {
	for _, item := range op.destination.restoreEntries {
		if !item.Directory {
			_ = s.retained.Remove(item.Revision)
		}
	}
}

func (s *state) publishTreeMove(ctx context.Context, token string, op preparedTreeMove) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	_, status, err := treeMoveAccess(ctx, tx, token, op)
	if err != nil {
		return 0, err
	}
	if status != http.StatusOK {
		return s.abortTreeMove(ctx, tx, op, status)
	}
	_, status, err = checkMoveQuota(ctx, tx, op.source.indexedPath, op.destination.indexedPath, op.destination.revision, true)
	if err != nil {
		return 0, err
	}
	if status != http.StatusOK {
		return s.abortTreeMove(ctx, tx, op, status)
	}
	_, err = s.verifyTreeMoveLocation(ctx, tx, op, op.source)
	if err != nil {
		return s.abortTreeMove(ctx, tx, op, http.StatusConflict)
	}
	source, destination, err := s.openTreeMoveParents(op)
	if errors.Is(err, fs.ErrNotExist) {
		return s.abortTreeMove(ctx, tx, op, http.StatusNotFound)
	}
	if errors.Is(err, unix.EXDEV) || errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
		return s.abortTreeMove(ctx, tx, op, http.StatusBadRequest)
	}
	if err != nil {
		return 0, err
	}
	defer source.Close()
	defer destination.Close()
	err = unix.Renameat2(int(source.Fd()), path.Base(op.source.relative), int(destination.Fd()), path.Base(op.destination.relative), unix.RENAME_NOREPLACE)
	if errors.Is(err, fs.ErrExist) || errors.Is(err, fs.ErrNotExist) {
		return s.abortTreeMove(ctx, tx, op, http.StatusConflict)
	}
	if errors.Is(err, unix.EXDEV) {
		if err := tx.Rollback(); err != nil {
			return 0, err
		}
		return s.startCrossTreeMove(ctx, token, op)
	}
	if err != nil {
		return 0, err
	}
	entries, err := s.verifyTreeMoveLocation(ctx, tx, op, op.destination)
	if err != nil || !s.storage.originalMissing(op.source.indexedPath) {
		return 0, errSourceChanged
	}
	if err := syncMoveParents(source, destination); err != nil {
		return 0, err
	}
	if err := finishTreeMove(ctx, tx, op, entries); err != nil {
		return 0, err
	}
	return http.StatusCreated, tx.Commit()
}

func (s *state) verifyTreeMoveLocation(ctx context.Context, tx *sql.Tx, op preparedTreeMove, location preparedFolder) ([]treeEntry, error) {
	dir, err := s.storage.openWorkingDirectory(location.target())
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	if !folderIdentityMatches(dir, op.source) {
		return nil, errSourceChanged
	}
	entries, err := s.verifyIndexedTree(ctx, tx, op.source, dir)
	if err != nil {
		return nil, err
	}
	for _, item := range op.destination.restoreEntries {
		if item.Directory {
			continue
		}
		copy, err := s.storage.retained.Open(item.Revision)
		if err != nil {
			return nil, err
		}
		err = verifyRetained(ctx, copy, item.indexedRevision)
		copy.Close()
		if err != nil {
			return nil, err
		}
	}
	return entries, nil
}

func (s *state) openTreeMoveParents(op preparedTreeMove) (*os.File, *os.File, error) {
	return s.storage.openMoveParents(preparedMove{source: op.source.indexedPath, destination: op.destination.indexedPath})
}

func (s *state) abortTreeMove(ctx context.Context, tx *sql.Tx, op preparedTreeMove, status int) (int, error) {
	if err := releaseMoveQuota(ctx, tx, op.destination.revision); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM prepared_tree_moves WHERE revision=?", op.destination.revision); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	s.storage.discardTreeMoveCopies(op)
	return status, nil
}

func finishTreeMove(ctx context.Context, tx *sql.Tx, op preparedTreeMove, entries []treeEntry) error {
	now := time.Now().Unix()
	owners := make(map[string]sql.NullInt64)
	for _, item := range entries {
		relative := op.source.relative + "/" + item.Path
		if item.Directory {
			if err := recordMovedFolderDeletion(ctx, tx, op, relative, item.Revision, now); err != nil {
				return err
			}
			continue
		}
		var owner sql.NullInt64
		if err := tx.QueryRowContext(ctx, "SELECT (SELECT owner FROM file_owners WHERE resource=? AND path=?)",
			op.source.resource, relative).Scan(&owner); err != nil {
			return err
		}
		owners[item.Path] = owner
		if err := retireIndex(ctx, tx, indexedPath{resource: op.source.resource, relative: relative}, item.Revision, op.destination.actor, now); err != nil {
			return err
		}
	}
	if err := recordMovedFolderDeletion(ctx, tx, op, op.source.relative, op.source.oldRevision, now); err != nil {
		return err
	}
	prefix := op.source.relative + "/"
	if _, err := tx.ExecContext(ctx, "DELETE FROM folder_revisions WHERE resource=? AND (path=? OR substr(path,1,length(?))=?)",
		op.source.resource, op.source.relative, prefix, prefix); err != nil {
		return err
	}
	if err := touchAncestors(ctx, tx, op.source.resource, op.source.relative); err != nil {
		return err
	}
	if err := publishFolderMetadata(ctx, tx, op.destination); err != nil {
		return err
	}
	_, personal := personalOwner(op.destination.resource)
	for relative, owner := range owners {
		if personal {
			break
		}
		target := op.destination.relative + "/" + relative
		if owner.Valid {
			if _, err := tx.ExecContext(ctx, "UPDATE file_owners SET owner=? WHERE resource=? AND path=?",
				owner.Int64, op.destination.resource, target); err != nil {
				return err
			}
		} else if _, err := tx.ExecContext(ctx, "DELETE FROM file_owners WHERE resource=? AND path=?",
			op.destination.resource, target); err != nil {
			return err
		}
	}
	if err := releaseMoveQuota(ctx, tx, op.destination.revision); err != nil {
		return err
	}
	if err := finishSyncMutation(ctx, tx, op.destination.revision, http.StatusCreated,
		map[string]string{"revision": op.destination.revision}); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM prepared_tree_moves WHERE revision=?", op.destination.revision)
	return err
}

func recordMovedFolderDeletion(ctx context.Context, tx *sql.Tx, op preparedTreeMove, relative, revision string, now int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO change_log(resource,path,revision,actor,committed_at,kind,is_directory)
		VALUES(?,?,?,?,?,'delete',1)`, op.source.resource, relative, revision, op.destination.actor, now)
	return err
}

func (s *state) recoverTreeMoves(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT resource,path,old_revision,destination_resource,destination_path,revision,device,inode,actor,entries
		FROM prepared_tree_moves`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var operations []preparedTreeMove
	for rows.Next() {
		var op preparedTreeMove
		var manifest []byte
		if err := rows.Scan(&op.source.resource, &op.source.relative, &op.source.oldRevision, &op.destination.resource,
			&op.destination.relative, &op.destination.revision, &op.source.device, &op.source.inode, &op.destination.actor, &manifest); err != nil {
			return err
		}
		if err := json.Unmarshal(manifest, &op.destination.restoreEntries); err != nil {
			return err
		}
		operations = append(operations, op)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, op := range operations {
		if err := s.recoverTreeMove(ctx, op); err != nil {
			return err
		}
	}
	return nil
}

func (s *state) recoverTreeMove(ctx context.Context, op preparedTreeMove) error {
	err := s.db.QueryRowContext(ctx, "SELECT device,inode FROM cross_tree_moves WHERE revision=?",
		op.destination.revision).Scan(&op.destination.device, &op.destination.inode)
	if err == nil {
		_, err := s.resumeCrossTreeMove(ctx, "", op, true)
		return err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	entries, err := s.verifyTreeMoveLocation(ctx, tx, op, op.destination)
	if err != nil || !s.storage.originalMissing(op.source.indexedPath) {
		if _, err := s.verifyTreeMoveLocation(ctx, tx, op, op.source); err != nil {
			return nil
		}
		_, err := s.abortTreeMove(ctx, tx, op, http.StatusNoContent)
		return err
	}
	source, destination, err := s.openTreeMoveParents(op)
	if err != nil {
		return err
	}
	defer source.Close()
	defer destination.Close()
	if err := syncMoveParents(source, destination); err != nil {
		return err
	}
	if err := finishTreeMove(ctx, tx, op, entries); err != nil {
		return err
	}
	return tx.Commit()
}
