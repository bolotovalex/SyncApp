package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"sort"

	"golang.org/x/sys/unix"
)

func migrateCrossTreeMoves(ctx context.Context, tx *sql.Tx) error {
	for _, query := range []string{
		`CREATE TABLE cross_tree_moves (
			revision TEXT PRIMARY KEY REFERENCES prepared_tree_moves(revision) ON DELETE CASCADE,
			device TEXT NOT NULL, inode TEXT NOT NULL
		)`,
		`CREATE TABLE cross_tree_cleanup (
			name TEXT PRIMARY KEY, resource TEXT NOT NULL, device TEXT NOT NULL, inode TEXT NOT NULL, entries BLOB NOT NULL
		)`,
		"PRAGMA user_version=19",
	} {
		if _, err := tx.ExecContext(ctx, query); err != nil {
			return err
		}
	}
	return nil
}

func (s *state) startCrossTreeMove(ctx context.Context, token string, op preparedTreeMove) (int, error) {
	stage, err := s.storage.openMountStage(op.destination.resource)
	if err != nil {
		return 0, err
	}
	defer stage.Close()
	name := op.destination.revision
	if err := unix.Mkdirat(int(stage.Fd()), name, 0700); err != nil {
		return 0, err
	}
	root, err := openDataDirectory(stage, name)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	op.destination.device, op.destination.inode, err = directoryIdentity(root)
	if err != nil {
		return 0, err
	}
	entries := append([]treeEntry(nil), op.destination.restoreEntries...)
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	for _, entry := range entries {
		if err := s.storage.copyCrossTreeEntry(ctx, root, entry); err != nil {
			staging := fileStorage{staging: stage}
			_ = staging.pruneStagedTree(context.WithoutCancel(ctx), name, entries)
			return 0, err
		}
	}
	if err := syncMoveParents(root, stage); err != nil {
		return 0, err
	}
	if _, err := s.db.ExecContext(ctx, "INSERT INTO cross_tree_moves VALUES(?,?,?)",
		name, op.destination.device, op.destination.inode); err != nil {
		return 0, err
	}
	return s.resumeCrossTreeMove(ctx, token, op, false)
}

func (s *fileStorage) copyCrossTreeEntry(ctx context.Context, root *os.File, entry treeEntry) error {
	parent, err := openDataDirectory(root, path.Dir(entry.Path))
	if err != nil {
		return err
	}
	defer parent.Close()
	name := path.Base(entry.Path)
	if entry.Directory {
		if err := unix.Mkdirat(int(parent.Fd()), name, 0700); err != nil {
			return err
		}
		return parent.Sync()
	}
	source, err := s.retained.Open(entry.Revision)
	if err != nil {
		return err
	}
	defer source.Close()
	fd, err := unix.Openat(int(parent.Fd()), name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), name)
	defer file.Close()
	if err := writeCrossTreeFile(ctx, file, source, entry); err != nil {
		_ = unix.Unlinkat(int(parent.Fd()), name, 0)
		return err
	}
	return parent.Sync()
}

func writeCrossTreeFile(ctx context.Context, file, source *os.File, entry treeEntry) error {
	if err := verifyRetained(ctx, source, entry.indexedRevision); err != nil {
		return err
	}
	if _, err := io.Copy(file, io.LimitReader(contextReader{ctx, source}, entry.Size)); err != nil {
		return err
	}
	if err := verifyRetained(ctx, file, entry.indexedRevision); err != nil {
		return err
	}
	return file.Sync()
}

func (s *state) resumeCrossTreeMove(ctx context.Context, token string, op preparedTreeMove, recovering bool) (int, error) {
	sourceStage, err := s.storage.openMountStage(op.source.resource)
	if err != nil {
		if recovering {
			return http.StatusConflict, nil
		}
		return 0, err
	}
	defer sourceStage.Close()
	destStage, err := s.storage.openMountStage(op.destination.resource)
	if err != nil {
		if recovering {
			return http.StatusConflict, nil
		}
		return 0, err
	}
	defer destStage.Close()
	source, destination, err := s.openTreeMoveParents(op)
	if err != nil {
		if recovering {
			return http.StatusConflict, nil
		}
		return 0, err
	}
	defer source.Close()
	defer destination.Close()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	name := op.destination.revision
	destName := path.Base(op.destination.relative)
	published := s.matchesCrossTreeDestination(ctx, destination, destName, op.destination)
	if !published {
		if !s.matchesCrossTreeDestination(ctx, destStage, name, op.destination) {
			return http.StatusConflict, nil
		}
		status := http.StatusConflict
		if !recovering {
			status, err = s.authorizeCrossTreeMove(ctx, tx, token, op)
			if err != nil {
				return 0, err
			}
		}
		if status == http.StatusOK {
			err = unix.Renameat2(int(destStage.Fd()), name, int(destination.Fd()), destName, unix.RENAME_NOREPLACE)
			if err != nil && !errors.Is(err, fs.ErrExist) {
				return 0, err
			}
			if err != nil {
				status = http.StatusConflict
			}
		}
		if status != http.StatusOK {
			if err := queueCrossTreeCleanup(ctx, tx, op.destination, name, op.destination.restoreEntries); err != nil {
				return 0, err
			}
			return s.abortTreeMove(ctx, tx, op, status)
		}
	}
	if !s.matchesCrossTreeDestination(ctx, destination, destName, op.destination) {
		return http.StatusConflict, nil
	}
	if err := syncMoveParents(destStage, destination); err != nil {
		return 0, err
	}
	entries, err := s.retireCrossTreeSource(ctx, tx, op, source, sourceStage)
	if errors.Is(err, errSourceChanged) && recovering {
		return http.StatusConflict, nil
	}
	if err != nil {
		return 0, err
	}
	currentDestination, err := s.storage.openWorkingDirectory(path.Dir(op.destination.target()))
	if err != nil {
		return http.StatusConflict, nil
	}
	defer currentDestination.Close()
	if !s.matchesCrossTreeDestination(ctx, currentDestination, destName, op.destination) {
		return http.StatusConflict, nil
	}
	if err := queueCrossTreeCleanup(ctx, tx, op.source, name, entries); err != nil {
		return 0, err
	}
	if err := finishTreeMove(ctx, tx, op, entries); err != nil {
		return 0, err
	}
	return http.StatusCreated, tx.Commit()
}

func (s *state) authorizeCrossTreeMove(ctx context.Context, tx *sql.Tx, token string, op preparedTreeMove) (int, error) {
	_, status, err := treeMoveAccess(ctx, tx, token, op)
	if status != http.StatusOK || err != nil {
		return status, err
	}
	_, status, err = checkMoveQuota(ctx, tx, op.source.indexedPath, op.destination.indexedPath, op.destination.revision, true)
	if status != http.StatusOK || err != nil {
		return status, err
	}
	if _, err := s.verifyTreeMoveLocation(ctx, tx, op, op.source); err != nil {
		return http.StatusConflict, nil
	}
	return http.StatusOK, nil
}

func (s *state) matchesCrossTreeDestination(ctx context.Context, parent *os.File, name string, op preparedFolder) bool {
	root, err := openDataDirectory(parent, name)
	if err != nil {
		return false
	}
	defer root.Close()
	if !folderIdentityMatches(root, op) {
		return false
	}
	return s.verifyRestoredFolder(ctx, root, op) == nil
}

func (s *state) retireCrossTreeSource(ctx context.Context, tx *sql.Tx, op preparedTreeMove, source, stage *os.File) ([]treeEntry, error) {
	name := op.destination.revision
	root, err := openDataDirectory(stage, name)
	if errors.Is(err, fs.ErrNotExist) {
		if _, err := s.verifyTreeMoveLocation(ctx, tx, op, op.source); err != nil {
			return nil, errSourceChanged
		}
		if err := unix.Renameat2(int(source.Fd()), path.Base(op.source.relative), int(stage.Fd()), name, unix.RENAME_NOREPLACE); err != nil {
			return nil, errSourceChanged
		}
		root, err = openDataDirectory(stage, name)
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if !folderIdentityMatches(root, op.source) || !s.storage.originalMissing(op.source.indexedPath) {
		return nil, errSourceChanged
	}
	entries, err := s.verifyIndexedTree(ctx, tx, op.source, root)
	if err != nil {
		return nil, err
	}
	return entries, syncMoveParents(source, stage)
}

func queueCrossTreeCleanup(ctx context.Context, tx *sql.Tx, op preparedFolder, name string, entries []treeEntry) error {
	raw, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO cross_tree_cleanup VALUES(?,?,?,?,?)", name, op.resource, op.device, op.inode, raw)
	return err
}

type crossTreeCleanup struct {
	name, resource, device, inode string
	entries                       []treeEntry
}

func (s *state) cleanCrossTreeStaging(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, "SELECT name,resource,device,inode,entries FROM cross_tree_cleanup")
	if err != nil {
		return err
	}
	defer rows.Close()
	var jobs []crossTreeCleanup
	for rows.Next() {
		var job crossTreeCleanup
		var raw []byte
		if err := rows.Scan(&job.name, &job.resource, &job.device, &job.inode, &raw); err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &job.entries); err != nil {
			return err
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, job := range jobs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.storage.pruneCrossTree(ctx, job); err != nil {
			continue
		}
		if _, err := s.db.ExecContext(ctx, "DELETE FROM cross_tree_cleanup WHERE name=?", job.name); err != nil {
			return err
		}
	}
	return nil
}

func (s *fileStorage) pruneCrossTree(ctx context.Context, job crossTreeCleanup) error {
	stage, err := s.openMountStage(job.resource)
	if err != nil {
		return err
	}
	defer stage.Close()
	root, err := openDataDirectory(stage, job.name)
	if errors.Is(err, fs.ErrNotExist) {
		return stage.Sync()
	}
	if err != nil {
		return err
	}
	defer root.Close()
	if !stageIdentityMatches(root, job.device, job.inode) {
		return errSourceChanged
	}
	staging := fileStorage{staging: stage}
	return staging.pruneStagedTree(ctx, job.name, job.entries)
}
