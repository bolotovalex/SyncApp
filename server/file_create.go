package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
	"lukechampine.com/blake3"
)

const maxCreateBytes = 64 << 20
const stagingDirectory = ".personal-drive-staging"

func migrateCreation(ctx context.Context, tx *sql.Tx) error {
	for _, query := range []string{
		`CREATE TABLE prepared_creates (
			resource TEXT NOT NULL, path TEXT NOT NULL, revision TEXT NOT NULL UNIQUE,
			digest TEXT NOT NULL, size INTEGER NOT NULL, actor INTEGER NOT NULL REFERENCES users(id),
			device TEXT NOT NULL, inode TEXT NOT NULL, PRIMARY KEY(resource,path)
		)`,
		`CREATE TABLE file_owners (
			resource TEXT NOT NULL, path TEXT NOT NULL, owner INTEGER NOT NULL REFERENCES users(id),
			PRIMARY KEY(resource,path), FOREIGN KEY(resource,path) REFERENCES indexed_files(resource,path)
		)`,
		`CREATE INDEX file_owners_by_owner ON file_owners(owner)`,
		`PRAGMA user_version=5`,
	} {
		if _, err := tx.ExecContext(ctx, query); err != nil {
			return err
		}
	}
	return nil
}

func openStaging(data *os.File) (*os.File, error) {
	if err := unix.Mkdirat(int(data.Fd()), stagingDirectory, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	dir, err := openDataDirectory(data, stagingDirectory)
	if err != nil {
		return nil, err
	}
	var stat unix.Stat_t
	if err := unix.Fstat(int(dir.Fd()), &stat); err != nil {
		dir.Close()
		return nil, err
	}
	if stat.Mode&0777 != 0700 || int(stat.Uid) != os.Geteuid() {
		dir.Close()
		return nil, errors.New("staging directory is not private")
	}
	if err := data.Sync(); err != nil {
		dir.Close()
		return nil, err
	}
	return dir, nil
}

func openDataDirectory(root *os.File, name string) (*os.File, error) {
	fd, err := unix.Openat2(int(root.Fd()), name, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV,
	})
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

type preparedCreate struct {
	indexedRevision
	resource, relative string
	actor              int64
	device, inode      string
}

func inodeIdentity(stat unix.Stat_t) (string, string) {
	return strconv.FormatUint(uint64(stat.Dev), 16), strconv.FormatUint(uint64(stat.Ino), 16)
}

func (s *fileStorage) stageCreation(ctx context.Context, op *preparedCreate, input io.Reader) error {
	fd, err := unix.Openat(int(s.staging.Fd()), op.Revision, unix.O_CREAT|unix.O_EXCL|unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	staged := os.NewFile(uintptr(fd), op.Revision)
	defer staged.Close()
	retained, err := s.retained.OpenFile(op.Revision, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		_ = unix.Unlinkat(int(s.staging.Fd()), op.Revision, 0)
		return err
	}
	defer retained.Close()
	complete := false
	defer func() {
		if !complete {
			s.discardCreate(op.Revision, true)
		}
	}()
	digest := blake3.New(32, nil)
	op.Size, err = io.Copy(io.MultiWriter(staged, retained, digest), contextReader{ctx, input})
	if err != nil {
		return err
	}
	op.Digest = hex.EncodeToString(digest.Sum(nil))
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return err
	}
	op.device, op.inode = inodeIdentity(stat)
	for _, file := range []*os.File{staged, retained} {
		if err := file.Sync(); err != nil {
			return err
		}
		if err := verifyRetained(ctx, file, op.indexedRevision); err != nil {
			return err
		}
	}
	dir, err := s.retained.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return err
	}
	if err := s.staging.Sync(); err != nil {
		return err
	}
	complete = true
	return nil
}

func (s *fileStorage) discardCreate(revision string, retained bool) {
	_ = unix.Unlinkat(int(s.staging.Fd()), revision, 0)
	if retained {
		_ = s.retained.Remove(revision)
	}
}

func preparedConflict(ctx context.Context, tx *sql.Tx, resource, relative string) (bool, error) {
	var exists bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM (
		SELECT resource,path FROM prepared_creates UNION ALL SELECT resource,path FROM prepared_deletes
	) WHERE resource=?
		AND (path=? OR substr(path,1,length(?)+1)=?||'/' OR substr(?,1,length(path)+1)=path||'/'))`,
		resource, relative, relative, relative, relative).Scan(&exists)
	return exists, err
}

func canCreate(ctx context.Context, tx *sql.Tx, user account, op preparedCreate, preparing bool) (int, error) {
	status, err := storageAccess(ctx, tx, user, op.resource, 2)
	if err != nil || status != http.StatusOK {
		return status, err
	}
	var occupied bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM indexed_files WHERE resource=?
		AND (path=? OR substr(path,1,length(?)+1)=?||'/' OR substr(?,1,length(path)+1)=path||'/'))`,
		op.resource, op.relative, op.relative, op.relative, op.relative).Scan(&occupied)
	if err != nil {
		return 0, err
	}
	if occupied {
		return http.StatusConflict, nil
	}
	if preparing {
		pending, err := preparedConflict(ctx, tx, op.resource, op.relative)
		if err != nil {
			return 0, err
		}
		if pending {
			return http.StatusConflict, nil
		}
	}
	if user.Quota != nil {
		var usage int64
		err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(size),0) FROM (
			SELECT r.size FROM file_owners o
			JOIN indexed_files i ON i.resource=o.resource AND i.path=o.path
			JOIN file_revisions r ON r.revision=i.revision WHERE o.owner=?
			UNION ALL SELECT size FROM prepared_creates WHERE actor=? AND revision<>?
		)`, user.ID, user.ID, op.Revision).Scan(&usage)
		if err != nil {
			return 0, err
		}
		if usage > *user.Quota || op.Size > *user.Quota-usage {
			return http.StatusInsufficientStorage, nil
		}
	}
	return http.StatusOK, nil
}

func (s *state) createFile(w http.ResponseWriter, r *http.Request) {
	resource, relative, ok := storageTarget(r)
	if !ok {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	s.createSharedFile(w, r, resource, relative, r.ContentLength, func(ctx context.Context, op *preparedCreate) error {
		return s.storage.stageCreation(ctx, op, http.MaxBytesReader(w, r.Body, maxCreateBytes))
	})
}

func (s *state) createSharedFile(w http.ResponseWriter, r *http.Request, resource, relative string, size int64,
	stage func(context.Context, *preparedCreate) error) {
	if r.Header.Get("If-Match") != "" || len(r.Header.Values("If-None-Match")) != 1 || r.Header.Get("If-None-Match") != "*" {
		sendReply(w, reply{http.StatusPreconditionRequired, nil}, nil)
		return
	}
	if size > maxCreateBytes {
		sendReply(w, reply{http.StatusRequestEntityTooLarge, nil}, nil)
		return
	}
	op := preparedCreate{resource: resource, relative: relative, indexedRevision: indexedRevision{Revision: rand.Text()}}
	if size > 0 {
		op.Size = size
	}
	status, err := s.prepareCreate(r.Context(), bearer(r), &op, false)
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
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	err = stage(ctx, &op)
	if err != nil {
		var tooLarge *http.MaxBytesError
		switch {
		case errors.As(err, &tooLarge):
			sendReply(w, reply{http.StatusRequestEntityTooLarge, nil}, nil)
		case errors.Is(err, unix.ENOSPC), errors.Is(err, unix.EDQUOT):
			sendReply(w, reply{http.StatusInsufficientStorage, nil}, nil)
		default:
			sendReply(w, reply{}, err)
		}
		return
	}
	status, err = s.prepareCreate(ctx, bearer(r), &op, true)
	if err != nil || status != http.StatusOK {
		if err == nil {
			s.storage.discardCreate(op.Revision, true)
		}
		sendReply(w, reply{status, nil}, err)
		return
	}
	status, err = s.publishCreate(ctx, bearer(r), op)
	if err != nil || status != http.StatusCreated {
		sendReply(w, reply{status, nil}, err)
		return
	}
	sendReply(w, reply{http.StatusCreated, op.indexedRevision}, nil)
}

func (s *state) prepareCreate(ctx context.Context, token string, op *preparedCreate, persist bool) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	user, err := sessionAccount(ctx, tx, token)
	if errors.Is(err, sql.ErrNoRows) {
		return http.StatusUnauthorized, nil
	}
	if err != nil {
		return 0, err
	}
	status, err := canCreate(ctx, tx, user, *op, true)
	if err != nil || status != http.StatusOK || !persist {
		return status, err
	}
	op.actor = user.ID
	if _, err := tx.ExecContext(ctx, "INSERT INTO prepared_creates VALUES (?,?,?,?,?,?,?,?)",
		op.resource, op.relative, op.Revision, op.Digest, op.Size, op.actor, op.device, op.inode); err != nil {
		return 0, err
	}
	return http.StatusOK, tx.Commit()
}

func (s *state) publishCreate(ctx context.Context, token string, op preparedCreate) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	user, err := sessionAccount(ctx, tx, token)
	if errors.Is(err, sql.ErrNoRows) {
		return s.abortCreate(ctx, tx, op, http.StatusUnauthorized)
	}
	if err != nil {
		return 0, err
	}
	status, err := canCreate(ctx, tx, user, op, false)
	if err != nil {
		return 0, err
	}
	if status != http.StatusOK {
		return s.abortCreate(ctx, tx, op, status)
	}
	parent, err := openDataDirectory(s.storage.data, path.Dir(op.target()))
	if errors.Is(err, fs.ErrNotExist) {
		return s.abortCreate(ctx, tx, op, http.StatusNotFound)
	}
	if errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.EXDEV) || errors.Is(err, unix.ELOOP) {
		return s.abortCreate(ctx, tx, op, http.StatusBadRequest)
	}
	if err != nil {
		return 0, err
	}
	defer parent.Close()
	err = unix.Renameat2(int(s.storage.staging.Fd()), op.Revision, int(parent.Fd()), path.Base(op.relative), unix.RENAME_NOREPLACE)
	if errors.Is(err, fs.ErrExist) {
		return s.abortCreate(ctx, tx, op, http.StatusConflict)
	}
	if errors.Is(err, unix.ENOSPC) || errors.Is(err, unix.EDQUOT) {
		return s.abortCreate(ctx, tx, op, http.StatusInsufficientStorage)
	}
	if err != nil {
		return 0, err
	}
	if err := parent.Sync(); err != nil {
		return 0, err
	}
	if err := s.storage.staging.Sync(); err != nil {
		return 0, err
	}
	if err := s.storage.verifyPublication(ctx, op); err != nil {
		return 0, err
	}
	if err := finishCreate(ctx, tx, op); err != nil {
		return 0, err
	}
	return http.StatusCreated, tx.Commit()
}

func (op preparedCreate) target() string { return "shared/" + op.resource + "/" + op.relative }

func (s *fileStorage) verifyPublication(ctx context.Context, op preparedCreate) error {
	file, stat, err := s.openSource(op.target())
	if err != nil {
		return err
	}
	defer file.Close()
	device, inode := inodeIdentity(stat)
	if device != op.device || inode != op.inode {
		return errSourceChanged
	}
	if err := verifyRetained(ctx, file, op.indexedRevision); err != nil {
		return err
	}
	retained, err := s.retained.Open(op.Revision)
	if err != nil {
		return err
	}
	defer retained.Close()
	return verifyRetained(ctx, retained, op.indexedRevision)
}

func (s *state) abortCreate(ctx context.Context, tx *sql.Tx, op preparedCreate, status int) (int, error) {
	if err := removePrepared(ctx, tx, op.Revision); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	s.storage.discardCreate(op.Revision, true)
	return status, nil
}

func removePrepared(ctx context.Context, tx *sql.Tx, revision string) error {
	_, err := tx.ExecContext(ctx, "DELETE FROM prepared_creates WHERE revision=?", revision)
	return err
}

func finishCreate(ctx context.Context, tx *sql.Tx, op preparedCreate) error {
	if err := publishIndex(ctx, tx, op.actor, op.resource, op.relative, op.indexedRevision); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO file_owners VALUES(?,?,?)", op.resource, op.relative, op.actor); err != nil {
		return err
	}
	return removePrepared(ctx, tx, op.Revision)
}

func (s *state) recoverCreates(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, "SELECT resource,path,revision,digest,size,actor,device,inode FROM prepared_creates")
	if err != nil {
		return err
	}
	defer rows.Close()
	var operations []preparedCreate
	for rows.Next() {
		var op preparedCreate
		if err := rows.Scan(&op.resource, &op.relative, &op.Revision, &op.Digest, &op.Size, &op.actor, &op.device, &op.inode); err != nil {
			return err
		}
		operations = append(operations, op)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, op := range operations {
		if err := s.recoverCreate(ctx, op); err != nil {
			return err
		}
	}
	return nil
}

func (s *state) recoverCreate(ctx context.Context, op preparedCreate) error {
	var stat unix.Stat_t
	statErr := unix.Fstatat(int(s.storage.staging.Fd()), op.Revision, &stat, unix.AT_SYMLINK_NOFOLLOW)
	if statErr == nil {
		device, inode := inodeIdentity(stat)
		if device != op.device || inode != op.inode {
			return nil
		}
	} else if !errors.Is(statErr, fs.ErrNotExist) || s.storage.verifyPublication(ctx, op) != nil {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if statErr == nil {
		_, err := s.abortCreate(ctx, tx, op, http.StatusNoContent)
		return err
	}
	parent, err := openDataDirectory(s.storage.data, path.Dir(op.target()))
	if err != nil {
		return err
	}
	defer parent.Close()
	if err := parent.Sync(); err != nil {
		return err
	}
	if err := s.storage.staging.Sync(); err != nil {
		return err
	}
	if err := finishCreate(ctx, tx, op); err != nil {
		return err
	}
	return tx.Commit()
}
