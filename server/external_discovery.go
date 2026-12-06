package main

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func (s *state) discoverExternalFiles(ctx context.Context, watcher *externalWatcher) error {
	sharedErr := s.discoverResourceRoots(ctx, watcher, "shared")
	personalErr := s.discoverResourceRoots(ctx, watcher, "users")
	return errors.Join(sharedErr, personalErr)
}

func (s *state) discoverResourceRoots(ctx context.Context, watcher *externalWatcher, base string) error {
	shared, err := openDataDirectory(s.storage.data, base)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer shared.Close()
	watcher.watch(shared)
	var scanErr error
	for {
		dirs, err := shared.ReadDir(128)
		for _, dir := range dirs {
			if !dir.IsDir() {
				continue
			}
			resource := dir.Name()
			if base == "users" {
				resource = "personal:" + resource
				id, ok := personalOwner(resource)
				if !ok {
					continue
				}
				var exists bool
				if err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM users WHERE id=?)", id).Scan(&exists); err != nil {
					return err
				}
				if !exists {
					continue
				}
			} else if !validUsername.MatchString(resource) {
				continue
			}
			if err := s.discoverDirectory(ctx, resource, ".", watcher); err != nil {
				scanErr = err
			}
		}
		if errors.Is(err, io.EOF) {
			return scanErr
		}
		if err != nil {
			return errors.Join(scanErr, err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

func (s *state) discoverDirectory(ctx context.Context, resource, relative string, watcher *externalWatcher) error {
	target := resourceRoot(resource)
	if relative != "." {
		target += "/" + relative
	}
	dir, err := s.storage.openWorkingDirectory(target)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.EXDEV) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	watcher.watch(dir)
	var scanErr error
	if relative != "." {
		scanErr = s.indexDiscoveredDirectory(ctx, indexedPath{resource: resource, relative: relative}, dir)
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := dir.ReadDir(128)
		var files []string
		for _, entry := range entries {
			child := path.Join(relative, entry.Name())
			if !validStoragePath(child) {
				continue
			}
			switch {
			case entry.IsDir():
				if err := s.discoverDirectory(ctx, resource, child, watcher); err != nil {
					scanErr = err
				}
			case entry.Type().IsRegular():
				files = append(files, child)
			}
		}
		if err := s.indexDiscoveredBatch(ctx, resource, files); err != nil {
			scanErr = err
		}
		if errors.Is(err, io.EOF) {
			return scanErr
		}
		if err != nil {
			return err
		}
	}
}

func (s *state) indexDiscoveredDirectory(ctx context.Context, target indexedPath, observed *os.File) error {
	select {
	case s.storage.indexing <- struct{}{}:
		defer func() { <-s.storage.indexing }()
	default:
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	occupied, err := occupiedIndex(ctx, tx, target)
	if err != nil || occupied {
		return err
	}
	pending, err := preparedConflict(ctx, tx, target.resource, target.relative)
	if err != nil || pending {
		return err
	}
	original, err := observed.Stat()
	if err != nil {
		return err
	}
	current, err := s.storage.openWorkingDirectory(target.target())
	if err != nil {
		return nil
	}
	defer current.Close()
	info, err := current.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(original, info) {
		return nil
	}
	target.revision = rand.Text()
	if _, err := tx.ExecContext(ctx, "INSERT INTO folder_revisions VALUES(?,?,?)",
		target.resource, target.relative, target.revision); err != nil {
		return err
	}
	if err := touchAncestors(ctx, tx, target.resource, target.relative); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO change_log(resource,path,revision,actor,committed_at,is_directory)
		VALUES(?,?,?,NULL,?,1)`, target.resource, target.relative, target.revision, time.Now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *state) indexDiscoveredBatch(ctx context.Context, resource string, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	args := make([]any, 1, len(paths)+1)
	args[0] = resource
	for _, relative := range paths {
		args = append(args, relative)
	}
	rows, err := s.db.QueryContext(ctx, "SELECT path FROM indexed_files WHERE resource=? AND path IN (?"+strings.Repeat(",?", len(paths)-1)+")", args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	known := make(map[string]bool, len(paths))
	for rows.Next() {
		var relative string
		if err := rows.Scan(&relative); err != nil {
			return err
		}
		known[relative] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	var scanErr error
	for _, relative := range paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !known[relative] {
			if err := s.indexDiscoveredFile(ctx, indexedPath{resource: resource, relative: relative}); err != nil {
				scanErr = err
			}
		}
	}
	return scanErr
}

func (s *state) indexDiscoveredFile(ctx context.Context, target indexedPath) error {
	select {
	case s.storage.indexing <- struct{}{}:
		defer func() { <-s.storage.indexing }()
	default:
		return nil
	}
	item, err := s.storage.retainSource(ctx, target.target())
	if errors.Is(err, errSourceChanged) || errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrInvalid) ||
		errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.EXDEV) {
		return nil
	}
	if err != nil {
		return err
	}
	commitAttempted := false
	defer func() {
		if !commitAttempted {
			_ = s.storage.retained.Remove(item.Revision)
		}
	}()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	occupied, err := occupiedIndex(ctx, tx, target)
	if err != nil || occupied {
		return err
	}
	pending, err := preparedConflict(ctx, tx, target.resource, target.relative)
	if err != nil || pending {
		return err
	}
	file, stat, err := s.storage.openWorkingSource(target.target())
	if err != nil {
		return nil
	}
	file.Close()
	if sourceFingerprint(stat) != item.sourceFingerprint {
		return nil
	}
	if err := publishIndex(ctx, tx, nil, target.resource, target.relative, item); err != nil {
		return err
	}
	commitAttempted = true
	return tx.Commit()
}
