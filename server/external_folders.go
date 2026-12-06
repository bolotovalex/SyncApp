package main

import (
	"context"
	"database/sql"
	"errors"
)

func (s *state) reconcileMissingFolders(ctx context.Context) error {
	var after indexedPath
	var sweepErr error
	for {
		batch, err := s.folderPathsBefore(ctx, after)
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			return sweepErr
		}
		for _, item := range batch {
			if err := ctx.Err(); err != nil {
				return err
			}
			if s.storage.originalMissing(item) {
				if err := s.retireMissingFolder(ctx, item); err != nil {
					sweepErr = err
				}
			}
		}
		after = batch[len(batch)-1]
	}
}

func (s *state) folderPathsBefore(ctx context.Context, after indexedPath) ([]indexedPath, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT resource,path,revision FROM folder_revisions
		WHERE path<>'.' AND (?='' OR (resource,path)<(?,?)) ORDER BY resource DESC,path DESC LIMIT 256`,
		after.resource, after.resource, after.relative)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var batch []indexedPath
	for rows.Next() {
		var item indexedPath
		if err := rows.Scan(&item.resource, &item.relative, &item.revision); err != nil {
			return nil, err
		}
		batch = append(batch, item)
	}
	return batch, rows.Err()
}

func (s *state) retireMissingFolder(ctx context.Context, item indexedPath) error {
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
	pending, err := preparedConflict(ctx, tx, item.resource, item.relative)
	if err != nil || pending {
		return err
	}
	var current string
	err = tx.QueryRowContext(ctx, "SELECT revision FROM folder_revisions WHERE resource=? AND path=?",
		item.resource, item.relative).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// Retiring a child can change an ancestor's revision within the same sweep.
	// The ancestor can still retire once its current contents are absent.
	descendants, err := hasIndexedDescendants(ctx, tx, item)
	if err != nil || descendants {
		return err
	}
	if !s.storage.originalMissing(item) {
		return nil
	}
	if err := retireFolderIndex(ctx, tx, item, current, nil); err != nil {
		return err
	}
	return tx.Commit()
}
