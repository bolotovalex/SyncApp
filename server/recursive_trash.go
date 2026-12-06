package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path"
	"sort"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func migrateRecursiveTrash(ctx context.Context, tx *sql.Tx) error {
	for _, query := range []string{
		"ALTER TABLE prepared_folders ADD COLUMN recursive INTEGER NOT NULL DEFAULT 0",
		"ALTER TABLE folder_trash ADD COLUMN recursive INTEGER NOT NULL DEFAULT 0",
		"CREATE TABLE staged_tree_cleanup (name TEXT PRIMARY KEY, entries BLOB NOT NULL)",
		"PRAGMA user_version=14",
	} {
		if _, err := tx.ExecContext(ctx, query); err != nil {
			return err
		}
	}
	return nil
}

type treeEntry struct {
	Path      string
	Directory bool
	indexedRevision
}

func indexedTree(ctx context.Context, tx *sql.Tx, op preparedFolder) ([]treeEntry, error) {
	prefix := op.relative + "/"
	rows, err := tx.QueryContext(ctx, `SELECT i.path,i.revision,r.digest,r.size,0 FROM indexed_files i
		JOIN file_revisions r ON r.revision=i.revision WHERE i.resource=? AND substr(i.path,1,length(?))=?
		UNION ALL SELECT path,revision,'',0,1 FROM folder_revisions
		WHERE resource=? AND substr(path,1,length(?))=? ORDER BY 1 DESC`,
		op.resource, prefix, prefix, op.resource, prefix, prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []treeEntry
	for rows.Next() {
		var item treeEntry
		if err := rows.Scan(&item.Path, &item.Revision, &item.Digest, &item.Size, &item.Directory); err != nil {
			return nil, err
		}
		item.Path = strings.TrimPrefix(item.Path, prefix)
		entries = append(entries, item)
	}
	return entries, rows.Err()
}

func (s *state) verifyIndexedTree(ctx context.Context, tx *sql.Tx, op preparedFolder, root *os.File) ([]treeEntry, error) {
	entries, err := indexedTree(ctx, tx, op)
	if err != nil {
		return nil, err
	}
	byPath := make(map[string]treeEntry, len(entries))
	for _, item := range entries {
		byPath[item.Path] = item
	}
	tree := fileStorage{data: root}
	err = verifyTreeDirectory(ctx, &tree, root, ".", byPath)
	if err != nil || len(byPath) != 0 {
		return nil, errSourceChanged
	}
	for _, item := range entries {
		if item.Directory {
			continue
		}
		file, err := s.storage.retained.Open(item.Revision)
		if err != nil {
			return nil, err
		}
		err = verifyRetained(ctx, file, item.indexedRevision)
		file.Close()
		if err != nil {
			return nil, err
		}
	}
	return entries, nil
}

func verifyTreeDirectory(ctx context.Context, tree *fileStorage, dir *os.File, parent string, expected map[string]treeEntry) error {
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		relative := path.Join(parent, entry.Name())
		item, ok := expected[relative]
		if !ok || entry.IsDir() != item.Directory {
			return errSourceChanged
		}
		if item.Directory {
			child, err := openDataDirectory(tree.data, relative)
			if err != nil {
				return err
			}
			err = verifyTreeDirectory(ctx, tree, child, relative, expected)
			child.Close()
			if err != nil {
				return err
			}
		} else {
			file, before, err := tree.openSource(relative)
			if err != nil {
				return err
			}
			err = verifyRetained(ctx, file, item.indexedRevision)
			file.Close()
			if err != nil {
				return err
			}
			current, after, err := tree.openSource(relative)
			if err != nil {
				return err
			}
			current.Close()
			if !sameSource(before, after) {
				return errSourceChanged
			}
		}
		delete(expected, relative)
	}
	return nil
}

func (s *state) finishFolderDeletion(ctx context.Context, tx *sql.Tx, stage *os.File, op preparedFolder) error {
	globalDevice, _, err := directoryIdentity(s.storage.staging)
	if err != nil {
		return err
	}
	if !op.recursive {
		if op.device != globalDevice {
			if err := queueCrossTreeCleanup(ctx, tx, op, op.revision, nil); err != nil {
				return err
			}
		}
		return finishFolderDelete(ctx, tx, op)
	}
	staged, err := openDataDirectory(stage, op.revision)
	if err != nil {
		return err
	}
	defer staged.Close()
	if !folderIdentityMatches(staged, op) || !s.storage.originalMissing(op.indexedPath) {
		return errSourceChanged
	}
	entries, err := s.verifyIndexedTree(ctx, tx, op, staged)
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	for _, item := range entries {
		if item.Directory {
			continue
		}
		target := indexedPath{resource: op.resource, relative: op.relative + "/" + item.Path}
		if err := commitTrash(ctx, tx, target, item.Revision, op.actor, ""); err != nil {
			return err
		}
	}
	hasChildren := make(map[string]bool, len(entries))
	for _, item := range entries {
		hasChildren[path.Dir(item.Path)] = true
	}
	for _, item := range entries {
		if !item.Directory {
			continue
		}
		if err := archiveTreeFolder(ctx, tx, op, op.relative+"/"+item.Path, item.Revision, now, hasChildren[item.Path]); err != nil {
			return err
		}
	}
	if err := archiveTreeFolder(ctx, tx, op, op.relative, op.oldRevision, now, len(entries) > 0); err != nil {
		return err
	}
	for _, item := range entries {
		if _, err := tx.ExecContext(ctx, "INSERT INTO tree_trash_members VALUES(?,?,?,?,?,?)",
			op.oldRevision, item.Path, item.Revision, item.Digest, item.Size, item.Directory); err != nil {
			return err
		}
	}
	prefix := op.relative + "/"
	if _, err := tx.ExecContext(ctx, `DELETE FROM folder_revisions WHERE resource=?
		AND (path=? OR substr(path,1,length(?))=?)`, op.resource, op.relative, prefix, prefix); err != nil {
		return err
	}
	if err := touchAncestors(ctx, tx, op.resource, op.relative); err != nil {
		return err
	}
	if op.device != globalDevice {
		if err := queueCrossTreeCleanup(ctx, tx, op, op.revision, entries); err != nil {
			return err
		}
	} else {
		manifest, err := json.Marshal(entries)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO staged_tree_cleanup VALUES(?,?)", op.revision, manifest); err != nil {
			return err
		}
	}
	if err := finishSyncMutation(ctx, tx, op.revision, http.StatusNoContent, nil); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM prepared_folders WHERE revision=?", op.revision)
	return err
}

func archiveTreeFolder(ctx context.Context, tx *sql.Tx, op preparedFolder, relative, revision string, now int64, recursive bool) error {
	if _, err := tx.ExecContext(ctx, "INSERT INTO folder_trash(revision,resource,path,deleted_at,recursive,archive_root) VALUES(?,?,?,?,?,?)",
		revision, op.resource, relative, now, recursive, op.oldRevision); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO change_log(resource,path,revision,actor,committed_at,kind,is_directory)
		VALUES(?,?,?,?,?,'delete',1)`, op.resource, relative, revision, op.actor, now)
	return err
}

func (s *state) recoverRecursiveDelete(ctx context.Context, stage *os.File, op preparedFolder) error {
	staged, err := openDataDirectory(stage, op.revision)
	if errors.Is(err, fs.ErrNotExist) {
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
	if err != nil {
		return nil
	}
	defer staged.Close()
	if !folderIdentityMatches(staged, op) || !s.storage.originalMissing(op.indexedPath) {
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
	if err := s.finishFolderDeletion(ctx, tx, stage, op); errors.Is(err, errSourceChanged) {
		return nil
	} else if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *state) cleanStagedTrees(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, "SELECT name,entries FROM staged_tree_cleanup")
	if err != nil {
		return err
	}
	defer rows.Close()
	type job struct {
		name    string
		entries []treeEntry
	}
	var jobs []job
	for rows.Next() {
		var item job
		var raw []byte
		if err := rows.Scan(&item.name, &raw); err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &item.entries); err != nil {
			return err
		}
		jobs = append(jobs, item)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, item := range jobs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.storage.pruneStagedTree(ctx, item.name, item.entries); err != nil {
			continue
		}
		if _, err := s.db.ExecContext(ctx, "DELETE FROM staged_tree_cleanup WHERE name=?", item.name); err != nil {
			return err
		}
	}
	return nil
}

func (s *fileStorage) pruneStagedTree(ctx context.Context, name string, entries []treeEntry) error {
	if !validStoragePath(name) || strings.Contains(name, "/") {
		return fs.ErrInvalid
	}
	root, err := openDataDirectory(s.staging, name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	tree := fileStorage{data: root}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path > entries[j].Path })
	for _, item := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !validStoragePath(item.Path) {
			return fs.ErrInvalid
		}
		if err := pruneTreeEntry(ctx, &tree, item); err != nil {
			return err
		}
	}
	if err := unix.Unlinkat(int(s.staging.Fd()), name, unix.AT_REMOVEDIR); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return s.staging.Sync()
}

func pruneTreeEntry(ctx context.Context, tree *fileStorage, item treeEntry) error {
	parent, err := openDataDirectory(tree.data, path.Dir(item.Path))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer parent.Close()
	flags := 0
	if item.Directory {
		flags = unix.AT_REMOVEDIR
	} else {
		file, _, err := openStagedFile(parent, path.Base(item.Path))
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		err = verifyRetained(ctx, file, item.indexedRevision)
		file.Close()
		if err != nil {
			return err
		}
	}
	err = unix.Unlinkat(int(parent.Fd()), path.Base(item.Path), flags)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return parent.Sync()
}
