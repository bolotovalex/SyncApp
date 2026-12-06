package main

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"

	"golang.org/x/sys/unix"
)

func migrateCrossMoves(ctx context.Context, tx *sql.Tx) error {
	for _, query := range []string{
		`CREATE TABLE cross_moves (
			revision TEXT PRIMARY KEY REFERENCES prepared_moves(revision) ON DELETE CASCADE,
			source_stage_device TEXT NOT NULL, source_stage_inode TEXT NOT NULL,
			dest_stage_device TEXT NOT NULL, dest_stage_inode TEXT NOT NULL,
			dest_device TEXT NOT NULL, dest_inode TEXT NOT NULL
		)`,
		`CREATE TABLE cross_move_cleanup (
			revision TEXT PRIMARY KEY, resource TEXT NOT NULL, digest TEXT NOT NULL, size INTEGER NOT NULL,
			stage_device TEXT NOT NULL, stage_inode TEXT NOT NULL, file_device TEXT NOT NULL, file_inode TEXT NOT NULL
		)`,
		"PRAGMA user_version=18",
	} {
		if _, err := tx.ExecContext(ctx, query); err != nil {
			return err
		}
	}
	return nil
}

type crossMove struct {
	preparedMove
	sourceStageDevice, sourceStageInode string
	destStageDevice, destStageInode     string
	destDevice, destInode               string
}

func (s *state) startCrossMove(ctx context.Context, token string, op preparedMove) (int, error) {
	move := crossMove{preparedMove: op}
	sourceStage, err := s.storage.openMountStage(op.source.resource)
	if err != nil {
		return 0, err
	}
	defer sourceStage.Close()
	destStage, err := s.storage.openMountStage(op.destination.resource)
	if err != nil {
		return 0, err
	}
	defer destStage.Close()
	move.sourceStageDevice, move.sourceStageInode, err = directoryIdentity(sourceStage)
	if err != nil {
		return 0, err
	}
	move.destStageDevice, move.destStageInode, err = directoryIdentity(destStage)
	if err != nil {
		return 0, err
	}
	if err := s.copyCrossDestination(ctx, &move, destStage); err != nil {
		return 0, err
	}

	// Once recorded, the destination staging copy is part of startup recovery.
	if _, err := s.db.ExecContext(ctx, "INSERT INTO cross_moves VALUES(?,?,?,?,?,?,?)", op.item.Revision,
		move.sourceStageDevice, move.sourceStageInode, move.destStageDevice, move.destStageInode,
		move.destDevice, move.destInode); err != nil {
		return 0, err
	}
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
		return s.abortCrossMove(ctx, tx, move, destStage, status)
	}
	_, status, err = checkMoveQuota(ctx, tx, op.source, op.destination, op.item.Revision, false)
	if err != nil {
		return 0, err
	}
	if status != http.StatusOK {
		return s.abortCrossMove(ctx, tx, move, destStage, status)
	}
	if !s.matchesMoveFile(ctx, op, op.source) {
		return s.abortCrossMove(ctx, tx, move, destStage, http.StatusConflict)
	}
	err = s.advanceCrossMove(ctx, tx, move, sourceStage, destStage)
	if errors.Is(err, fs.ErrExist) {
		return s.abortCrossMove(ctx, tx, move, destStage, http.StatusConflict)
	}
	if err != nil {
		return 0, err
	}
	return http.StatusCreated, tx.Commit()
}

func (s *state) copyCrossDestination(ctx context.Context, move *crossMove, stage *os.File) error {
	item := move.item
	source, err := s.storage.retained.Open(item.Revision)
	if err != nil {
		return err
	}
	defer source.Close()
	if err := verifyRetained(ctx, source, item); err != nil {
		return err
	}
	fd, err := unix.Openat(int(stage.Fd()), item.Revision, unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_RDWR|unix.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), item.Revision)
	defer file.Close()
	ok := false
	defer func() {
		if !ok {
			_ = unix.Unlinkat(int(stage.Fd()), item.Revision, 0)
		}
	}()
	if _, err := io.Copy(file, contextReader{ctx, source}); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := verifyRetained(ctx, file, item); err != nil {
		return err
	}
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return err
	}
	move.destDevice, move.destInode = inodeIdentity(stat)
	if err := stage.Sync(); err != nil {
		return err
	}
	ok = true
	return nil
}

func (s *state) crossDestinationMatches(ctx context.Context, move crossMove) bool {
	file, stat, err := s.storage.openWorkingSource(move.destination.target())
	return err == nil && verifiedIdentity(ctx, file, stat, move.item, move.destDevice, move.destInode)
}

func crossStageMatches(ctx context.Context, stage *os.File, item indexedRevision, device, inode string) bool {
	file, stat, err := openStagedFile(stage, item.Revision)
	return err == nil && verifiedIdentity(ctx, file, stat, item, device, inode)
}

func (s *state) advanceCrossMove(ctx context.Context, tx *sql.Tx, move crossMove, sourceStage, destStage *os.File) error {
	source, destination, err := s.storage.openMoveParents(move.preparedMove)
	if err != nil {
		return err
	}
	defer source.Close()
	defer destination.Close()
	name := move.item.Revision
	if !s.crossDestinationMatches(ctx, move) {
		if !crossStageMatches(ctx, destStage, move.item, move.destDevice, move.destInode) {
			return errSourceChanged
		}
		err := unix.Renameat2(int(destStage.Fd()), name, int(destination.Fd()), path.Base(move.destination.relative), unix.RENAME_NOREPLACE)
		if err != nil {
			return err
		}
	}
	if !s.crossDestinationMatches(ctx, move) {
		return errSourceChanged
	}
	// The destination must be durable before the source is retired.
	if err := syncMoveParents(destStage, destination); err != nil {
		return err
	}
	if !crossStageMatches(ctx, sourceStage, move.item, move.device, move.inode) {
		if !s.matchesMoveFile(ctx, move.preparedMove, move.source) {
			return errSourceChanged
		}
		err := unix.Renameat2(int(source.Fd()), path.Base(move.source.relative), int(sourceStage.Fd()), name, unix.RENAME_NOREPLACE)
		if err != nil {
			return errSourceChanged
		}
	}
	if !crossStageMatches(ctx, sourceStage, move.item, move.device, move.inode) ||
		!s.storage.originalMissing(move.source) || !s.crossDestinationMatches(ctx, move) {
		return errSourceChanged
	}
	if err := syncMoveParents(source, sourceStage); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO cross_move_cleanup VALUES(?,?,?,?,?,?,?,?)", name, move.source.resource,
		move.item.Digest, move.item.Size, move.sourceStageDevice, move.sourceStageInode, move.device, move.inode); err != nil {
		return err
	}
	return finishMove(ctx, tx, move.preparedMove)
}

func (s *state) abortCrossMove(ctx context.Context, tx *sql.Tx, move crossMove, destStage *os.File, status int) (int, error) {
	if !crossStageMatches(ctx, destStage, move.item, move.destDevice, move.destInode) {
		return 0, errSourceChanged
	}
	// Commit cleanup with the abort so recovery can retry it independently.
	if _, err := tx.ExecContext(ctx, "INSERT INTO cross_move_cleanup VALUES(?,?,?,?,?,?,?,?)", move.item.Revision,
		move.destination.resource, move.item.Digest, move.item.Size, move.destStageDevice, move.destStageInode,
		move.destDevice, move.destInode); err != nil {
		return 0, err
	}
	return s.abortMove(ctx, tx, move.preparedMove, status)
}

func (s *state) loadCrossMove(ctx context.Context, op preparedMove) (*crossMove, error) {
	move := crossMove{preparedMove: op}
	err := s.db.QueryRowContext(ctx, `SELECT source_stage_device,source_stage_inode,dest_stage_device,dest_stage_inode,dest_device,dest_inode
		FROM cross_moves WHERE revision=?`, op.item.Revision).Scan(&move.sourceStageDevice, &move.sourceStageInode,
		&move.destStageDevice, &move.destStageInode, &move.destDevice, &move.destInode)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &move, err
}

func stageIdentityMatches(dir *os.File, device, inode string) bool {
	actualDevice, actualInode, err := directoryIdentity(dir)
	return err == nil && actualDevice == device && actualInode == inode
}

func (s *state) recoverCrossMove(ctx context.Context, move crossMove) error {
	sourceStage, err := s.storage.openMountStage(move.source.resource)
	if err != nil {
		return nil
	}
	defer sourceStage.Close()
	destStage, err := s.storage.openMountStage(move.destination.resource)
	if err != nil {
		return nil
	}
	defer destStage.Close()
	if !stageIdentityMatches(sourceStage, move.sourceStageDevice, move.sourceStageInode) ||
		!stageIdentityMatches(destStage, move.destStageDevice, move.destStageInode) {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if !s.crossDestinationMatches(ctx, move) {
		if !s.matchesMoveFile(ctx, move.preparedMove, move.source) {
			return nil
		}
		if crossStageMatches(ctx, destStage, move.item, move.destDevice, move.destInode) {
			_, err := s.abortCrossMove(ctx, tx, move, destStage, http.StatusConflict)
			return err
		}
		// If cleanup happened before its database commit, only clear the record
		// when the source is intact and the destination is still absent.
		var stat unix.Stat_t
		if errors.Is(unix.Fstatat(int(destStage.Fd()), move.item.Revision, &stat, unix.AT_SYMLINK_NOFOLLOW), fs.ErrNotExist) &&
			s.storage.originalMissing(move.destination) {
			_, err := s.abortMove(ctx, tx, move.preparedMove, http.StatusConflict)
			return err
		}
		return nil
	}
	if err := s.advanceCrossMove(ctx, tx, move, sourceStage, destStage); errors.Is(err, errSourceChanged) {
		return nil
	} else if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *state) cleanCrossMoveStaging(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, "SELECT revision,resource,digest,size,stage_device,stage_inode,file_device,file_inode FROM cross_move_cleanup")
	if err != nil {
		return err
	}
	defer rows.Close()
	type job struct {
		item                                                     indexedRevision
		resource, stageDevice, stageInode, fileDevice, fileInode string
	}
	var jobs []job
	for rows.Next() {
		var item job
		if err := rows.Scan(&item.item.Revision, &item.resource, &item.item.Digest, &item.item.Size,
			&item.stageDevice, &item.stageInode, &item.fileDevice, &item.fileInode); err != nil {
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
		stage, err := s.storage.openMountStage(item.resource)
		if err != nil {
			continue
		}
		if !stageIdentityMatches(stage, item.stageDevice, item.stageInode) {
			stage.Close()
			continue
		}
		if crossStageMatches(ctx, stage, item.item, item.fileDevice, item.fileInode) {
			err = unix.Unlinkat(int(stage.Fd()), item.item.Revision, 0)
		} else {
			var stat unix.Stat_t
			err = unix.Fstatat(int(stage.Fd()), item.item.Revision, &stat, unix.AT_SYMLINK_NOFOLLOW)
			if err == nil {
				err = errSourceChanged
			}
		}
		if errors.Is(err, fs.ErrNotExist) || err == nil {
			err = stage.Sync()
		}
		stage.Close()
		if err != nil {
			continue
		}
		if _, err := s.db.ExecContext(ctx, "DELETE FROM cross_move_cleanup WHERE revision=?", item.item.Revision); err != nil {
			return err
		}
	}
	return nil
}
