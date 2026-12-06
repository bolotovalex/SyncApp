package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"math"
	"net/http"
	"os"
	"path"
	"sort"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func migrateTreeRestore(ctx context.Context, tx *sql.Tx) error {
	for _, query := range []string{
		"ALTER TABLE folder_trash ADD COLUMN archive_root TEXT",
		`CREATE TABLE tree_trash_members (
			archive_root TEXT NOT NULL REFERENCES folder_trash(revision) ON DELETE CASCADE,
			path TEXT NOT NULL, revision TEXT NOT NULL, digest TEXT NOT NULL,
			size INTEGER NOT NULL, is_directory INTEGER NOT NULL, PRIMARY KEY(archive_root,path)
		)`,
		`CREATE TABLE prepared_tree_restores (
			revision TEXT PRIMARY KEY REFERENCES prepared_folders(revision) ON DELETE CASCADE,
			owner INTEGER NOT NULL REFERENCES users(id), reservation INTEGER NOT NULL, entries BLOB NOT NULL
		)`,
		"CREATE INDEX prepared_tree_restores_by_owner ON prepared_tree_restores(owner)",
		"PRAGMA user_version=15",
	} {
		if _, err := tx.ExecContext(ctx, query); err != nil {
			return err
		}
	}
	return nil
}

func readTreeArchive(ctx context.Context, tx *sql.Tx, resource, relative, archive string) ([]treeEntry, int, error) {
	var root string
	err := tx.QueryRowContext(ctx, "SELECT path FROM folder_trash WHERE resource=? AND revision=?", resource, archive).Scan(&root)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, http.StatusConflict, nil
	}
	if err != nil {
		return nil, 0, err
	}
	prefix := ""
	if relative != root {
		var ok bool
		prefix, ok = strings.CutPrefix(relative, root+"/")
		if !ok {
			return nil, http.StatusConflict, nil
		}
		prefix += "/"
	}
	rows, err := tx.QueryContext(ctx, `SELECT path,revision,digest,size,is_directory FROM tree_trash_members
		WHERE archive_root=? AND substr(path,1,length(?))=? ORDER BY path`, archive, prefix, prefix)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var items []treeEntry
	for rows.Next() {
		var item treeEntry
		if err := rows.Scan(&item.Path, &item.Revision, &item.Digest, &item.Size, &item.Directory); err != nil {
			return nil, 0, err
		}
		item.Path = strings.TrimPrefix(item.Path, prefix)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if len(items) == 0 {
		return nil, http.StatusConflict, nil
	}
	return items, http.StatusOK, nil
}

func restoreTreeSize(relative string, entries []treeEntry) (int64, error) {
	var size int64
	for _, item := range entries {
		if !validStoragePath(item.Path) || !validStoragePath(relative+"/"+item.Path) ||
			item.Size < 0 || item.Size > math.MaxInt64-size {
			return 0, os.ErrInvalid
		}
		size += item.Size
	}
	return size, nil
}

func checkTreeQuota(ctx context.Context, tx *sql.Tx, user account, op preparedFolder) (int, error) {
	if op.restoreSize == 0 || user.Quota == nil {
		return http.StatusOK, nil
	}
	used, err := quotaUsage(ctx, tx, user.ID, op.revision)
	if err != nil {
		return 0, err
	}
	if used > *user.Quota || op.restoreSize > *user.Quota-used {
		return http.StatusInsufficientStorage, nil
	}
	return http.StatusOK, nil
}

func (s *fileStorage) stageFolderRestore(ctx context.Context, op *preparedFolder, archive []treeEntry) error {
	if err := s.stageFolder(op); err != nil {
		return err
	}
	if len(archive) == 0 {
		return nil
	}
	success := false
	defer func() {
		if !success {
			s.discardFolderOperation(context.WithoutCancel(ctx), *op)
		}
	}()
	root, err := openDataDirectory(s.staging, op.revision)
	if err != nil {
		return err
	}
	defer root.Close()
	// Ancestors sort before their descendants.
	sort.Slice(archive, func(i, j int) bool { return archive[i].Path < archive[j].Path })
	for _, item := range archive {
		if err := ctx.Err(); err != nil {
			return err
		}
		parent, err := openDataDirectory(root, path.Dir(item.Path))
		if err != nil {
			return err
		}
		newItem, err := s.stageRestoredEntry(ctx, parent, item)
		parent.Close()
		if err != nil {
			return err
		}
		op.restoreEntries = append(op.restoreEntries, newItem)
	}
	success = true
	return nil
}

func (s *fileStorage) stageRestoredEntry(ctx context.Context, parent *os.File, item treeEntry) (treeEntry, error) {
	name := path.Base(item.Path)
	if item.Directory {
		if err := unix.Mkdirat(int(parent.Fd()), name, 0700); err != nil {
			return item, err
		}
		if err := parent.Sync(); err != nil {
			_ = unix.Unlinkat(int(parent.Fd()), name, unix.AT_REMOVEDIR)
			return item, err
		}
		item.Revision = "folder-" + rand.Text()
		return item, nil
	}
	reader, err := s.retained.Open(item.Revision)
	if err != nil {
		return item, err
	}
	defer reader.Close()
	if err := verifyRetained(ctx, reader, item.indexedRevision); err != nil {
		return item, err
	}
	op := preparedCreate{indexedRevision: indexedRevision{Revision: rand.Text()}}
	if err := s.stageCreation(ctx, &op, reader); err != nil {
		return item, err
	}
	if op.Size != item.Size || op.Digest != item.Digest {
		s.discardCreate(op.Revision, true)
		return item, errSourceChanged
	}
	if err := unix.Renameat2(int(s.staging.Fd()), op.Revision, int(parent.Fd()), name, unix.RENAME_NOREPLACE); err != nil {
		s.discardCreate(op.Revision, true)
		return item, err
	}
	if err := syncMoveParents(s.staging, parent); err != nil {
		_ = unix.Unlinkat(int(parent.Fd()), name, 0)
		_ = s.retained.Remove(op.Revision)
		return item, err
	}
	item.indexedRevision = op.indexedRevision
	return item, nil
}

func (s *fileStorage) discardFolderOperation(ctx context.Context, op preparedFolder) {
	if len(op.restoreEntries) == 0 {
		s.discardFolder(op.revision)
		return
	}
	entries := append([]treeEntry(nil), op.restoreEntries...)
	if err := s.pruneStagedTree(ctx, op.revision, entries); err != nil {
		return
	}
	for _, item := range entries {
		if !item.Directory {
			_ = s.retained.Remove(item.Revision)
		}
	}
}

func (s *state) verifyRestoredFolder(ctx context.Context, root *os.File, op preparedFolder) error {
	if len(op.restoreEntries) == 0 {
		return nil
	}
	expected := make(map[string]treeEntry, len(op.restoreEntries))
	for _, item := range op.restoreEntries {
		expected[item.Path] = item
	}
	tree := fileStorage{data: root}
	if err := verifyTreeDirectory(ctx, &tree, root, ".", expected); err != nil {
		return err
	}
	if len(expected) != 0 {
		return errSourceChanged
	}
	for _, item := range op.restoreEntries {
		if item.Directory {
			continue
		}
		file, err := s.storage.retained.Open(item.Revision)
		if err != nil {
			return err
		}
		err = verifyRetained(ctx, file, item.indexedRevision)
		file.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func finishRestoredTree(ctx context.Context, tx *sql.Tx, op preparedFolder) error {
	directories := []treeEntry{{Path: op.relative, Directory: true, indexedRevision: indexedRevision{Revision: op.revision}}}
	for _, item := range op.restoreEntries {
		item.Path = op.relative + "/" + item.Path
		if item.Directory {
			directories = append(directories, item)
			continue
		}
		if err := publishIndex(ctx, tx, op.actor, op.resource, item.Path, item.indexedRevision); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO file_owners VALUES(?,?,?) ON CONFLICT DO NOTHING", op.resource, item.Path, op.actor); err != nil {
			return err
		}
	}
	now := time.Now().Unix()
	for _, item := range directories {
		if _, err := tx.ExecContext(ctx, `INSERT INTO folder_revisions VALUES(?,?,?)
			ON CONFLICT(resource,path) DO UPDATE SET revision=excluded.revision`, op.resource, item.Path, item.Revision); err != nil {
			return err
		}
		if item.Path == op.relative {
			continue
		} // The common folder path records the root event.
		if _, err := tx.ExecContext(ctx, `INSERT INTO change_log(resource,path,revision,actor,committed_at,is_directory)
			VALUES(?,?,?,?,?,1)`, op.resource, item.Path, item.Revision, op.actor, now); err != nil {
			return err
		}
	}
	return nil
}
