package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
	"lukechampine.com/blake3"
)

var errSourceChanged = errors.New("source changed while indexing")

func pathsOverlap(a, b string) bool {
	contains := func(parent, child string) bool {
		rel, err := filepath.Rel(parent, child)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
	}
	return contains(a, b) || contains(b, a)
}

func migrateStorage(ctx context.Context, tx *sql.Tx) error {
	statements := []string{
		`CREATE TABLE file_revisions (
			revision TEXT PRIMARY KEY, digest TEXT NOT NULL, size INTEGER NOT NULL CHECK(size >= 0),
			resource TEXT NOT NULL, path TEXT NOT NULL
		)`,
		`CREATE TABLE indexed_files (
			resource TEXT NOT NULL, path TEXT NOT NULL, revision TEXT NOT NULL REFERENCES file_revisions(revision),
			PRIMARY KEY(resource,path)
		)`,
		`CREATE TABLE folder_revisions (
			resource TEXT NOT NULL, path TEXT NOT NULL, revision TEXT NOT NULL, PRIMARY KEY(resource,path)
		)`,
		`CREATE TABLE change_log (
			sequence INTEGER PRIMARY KEY AUTOINCREMENT, resource TEXT NOT NULL, path TEXT NOT NULL,
			revision TEXT NOT NULL, actor INTEGER NOT NULL REFERENCES users(id), committed_at INTEGER NOT NULL
		)`,
		`PRAGMA user_version=4`,
	}
	for _, query := range statements {
		if _, err := tx.ExecContext(ctx, query); err != nil {
			return err
		}
	}
	return nil
}

type fileStorage struct {
	data     *os.File
	retained *os.Root
	staging  *os.File
	indexing chan struct{}
}

func openFileStorage(data, system string) (*fileStorage, error) {
	dataPath, err := filepath.EvalSymlinks(data)
	if err != nil {
		return nil, err
	}
	systemPath, err := filepath.EvalSymlinks(system)
	if err != nil {
		return nil, err
	}
	if pathsOverlap(dataPath, systemPath) {
		return nil, errors.New("data and system roots overlap")
	}

	dir, err := os.Open(dataPath)
	if err != nil {
		return nil, err
	}
	success := false
	defer func() {
		if !success {
			dir.Close()
		}
	}()
	info, err := dir.Stat()
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("data root must be a directory")
	}

	systemRoot, err := os.OpenRoot(systemPath)
	if err != nil {
		return nil, err
	}
	defer systemRoot.Close()
	if err := systemRoot.Mkdir("retained", 0700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	if info, err := systemRoot.Lstat("retained"); err != nil || !info.IsDir() {
		return nil, errors.New("retained storage must be a directory")
	}
	parent, err := systemRoot.Open(".")
	if err != nil {
		return nil, err
	}
	err = parent.Sync()
	parent.Close()
	if err != nil {
		return nil, err
	}
	retained, err := systemRoot.OpenRoot("retained")
	if err != nil {
		return nil, err
	}
	staging, err := openStaging(dir)
	if err != nil {
		retained.Close()
		return nil, err
	}
	success = true
	return &fileStorage{data: dir, retained: retained, staging: staging, indexing: make(chan struct{}, 1)}, nil
}

func (s *fileStorage) close() {
	s.data.Close()
	s.retained.Close()
	s.staging.Close()
}

func validStoragePath(path string) bool {
	return path != "." && len(path) <= 4096 && fs.ValidPath(path) && !strings.ContainsAny(path, "\\\x00") &&
		!strings.Contains("/"+path+"/", "/"+mountStageDirectory+"/")
}

func (s *fileStorage) openSource(path string) (*os.File, unix.Stat_t, error) {
	var stat unix.Stat_t
	fd, err := unix.Openat2(int(s.data.Fd()), path, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV,
	})
	if err != nil {
		return nil, stat, err
	}
	defer unix.Close(fd)
	if err := unix.Fstat(fd, &stat); err != nil {
		return nil, stat, err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Nlink != 1 {
		return nil, stat, fs.ErrInvalid
	}
	file, err := os.Open("/proc/self/fd/" + strconv.Itoa(fd))
	return file, stat, err
}

func sameSource(a, b unix.Stat_t) bool {
	return a.Ino == b.Ino && a.Dev == b.Dev && a.Size == b.Size && a.Mtim == b.Mtim && a.Ctim == b.Ctim
}

type indexedRevision struct {
	Revision          string `json:"revision"`
	Digest            string `json:"blake3"`
	Size              int64  `json:"size"`
	sourceFingerprint string
}

func sourceFingerprint(stat unix.Stat_t) string {
	return fmt.Sprintf("%d:%d:%d:%d:%d:%d:%d", stat.Dev, stat.Ino, stat.Size,
		stat.Mtim.Sec, stat.Mtim.Nsec, stat.Ctim.Sec, stat.Ctim.Nsec)
}

func (s *fileStorage) retainSource(ctx context.Context, path string) (indexedRevision, error) {
	var result indexedRevision
	source, before, err := s.openWorkingSource(path)
	if err != nil {
		return result, err
	}
	defer source.Close()
	result.Revision = rand.Text()
	dest, err := s.retained.OpenFile(result.Revision, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return result, err
	}
	keep := false
	defer func() {
		dest.Close()
		if !keep {
			s.retained.Remove(result.Revision)
		}
	}()
	digest := blake3.New(32, nil)
	result.Size, err = io.Copy(io.MultiWriter(dest, digest), io.LimitReader(contextReader{ctx, source}, before.Size+1))
	if err != nil {
		return result, err
	}
	check, after, err := s.openWorkingSource(path)
	if err != nil {
		return result, errSourceChanged
	}
	check.Close()
	if !sameSource(before, after) || result.Size != before.Size {
		return result, errSourceChanged
	}
	result.sourceFingerprint = sourceFingerprint(after)
	result.Digest = hex.EncodeToString(digest.Sum(nil))
	if err := dest.Sync(); err != nil {
		return result, err
	}
	if err := verifyRetained(ctx, dest, result); err != nil {
		return result, err
	}
	parent, err := s.retained.Open(".")
	if err != nil {
		return result, err
	}
	err = parent.Sync()
	parent.Close()
	if err != nil {
		return result, err
	}
	keep = true
	return result, nil
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func verifyRetained(ctx context.Context, file *os.File, expected indexedRevision) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() != expected.Size {
		return errors.New("retained size or type mismatch")
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	digest := blake3.New(32, nil)
	size, err := io.Copy(digest, contextReader{ctx, file})
	if err != nil {
		return err
	}
	if size != expected.Size || hex.EncodeToString(digest.Sum(nil)) != expected.Digest {
		return errors.New("retained digest mismatch")
	}
	_, err = file.Seek(0, io.SeekStart)
	return err
}

func (r contextReader) Read(buffer []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(buffer)
}
