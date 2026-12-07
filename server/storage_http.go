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

func (s *state) storageRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/storage-resources", s.listWebResources)
	mux.HandleFunc("GET /api/v1/storage-versions/{resource}/{path...}", s.listFileVersions)
	mux.HandleFunc("GET /api/v1/storage-archive/{resource}/{path...}", s.downloadFolderArchive)
	mux.HandleFunc("POST /api/v1/storage-links/{resource}/{path...}", s.createPublicLink)
	mux.HandleFunc("GET /api/v1/storage-links", s.listPublicLinks)
	mux.HandleFunc("DELETE /api/v1/storage-links/{link}", s.revokePublicLink)
	mux.HandleFunc("GET /api/v1/public-links/download/{token}", s.downloadPublicLink)
	mux.HandleFunc("POST /api/v1/public-links/download/{token}", s.downloadPublicLink)
	mux.HandleFunc("PUT /api/v1/sync/uploads/{upload}", s.beginUpload)
	mux.HandleFunc("GET /api/v1/sync/uploads/{upload}", s.uploadStatus)
	mux.HandleFunc("DELETE /api/v1/sync/uploads/{upload}", s.uploadStatus)
	mux.HandleFunc("PUT /api/v1/sync/uploads/{upload}/blocks/{index}", s.writeUploadBlock)
	mux.HandleFunc("POST /api/v1/sync/uploads/{upload}/commit", s.commitUpload)
	mux.HandleFunc("GET /api/v1/sync/download/{resource}/{path...}", s.syncDownload)
	mux.HandleFunc("GET /api/v1/sync/events/{resource}", s.syncEvents)
	mux.HandleFunc("GET /api/v1/sync/snapshot/{resource}", func(w http.ResponseWriter, r *http.Request) { s.syncRead(w, r, "snapshot") })
	mux.HandleFunc("GET /api/v1/sync/journal/{resource}", func(w http.ResponseWriter, r *http.Request) { s.syncRead(w, r, "journal") })
	mux.HandleFunc("GET /api/v1/sync/policy", s.syncPolicy)
	mux.HandleFunc("PUT /api/v1/sync/policy", s.syncPolicy)
	mux.HandleFunc("POST /api/v1/storage/{resource}/{path...}", s.indexFile)
	mux.HandleFunc("PUT /api/v1/storage/{resource}/{path...}", s.createFile)
	mux.HandleFunc("DELETE /api/v1/storage/{resource}/{path...}", s.idempotentMutation("delete-file", false, false, s.deleteFile))
	mux.HandleFunc("POST /api/v1/storage-restore/{resource}/{path...}", s.idempotentMutation("restore-file", true, false, s.restoreFileVersion))
	mux.HandleFunc("POST /api/v1/storage-move/{resource}/{path...}", s.idempotentMutation("move-file", true, true, s.moveFile))
	mux.HandleFunc("POST /api/v1/storage-folder-move/{resource}/{path...}", s.idempotentMutation("move-folder", true, true, s.moveFolderTree))
	mux.HandleFunc("PUT /api/v1/storage-folders/{resource}/{path...}", s.idempotentMutation("create-folder", false, false, s.createFolder))
	mux.HandleFunc("GET /api/v1/storage-folders/{resource}/{path...}", s.readFolderRevision)
	mux.HandleFunc("GET /api/v1/storage-children/{resource}/{path...}", s.listFolder)
	mux.HandleFunc("DELETE /api/v1/storage-folders/{resource}/{path...}", s.idempotentMutation("delete-folder", false, false, s.deleteFolder))
	mux.HandleFunc("POST /api/v1/storage-folder-restore/{resource}/{path...}", s.idempotentMutation("restore-folder", true, false, s.restoreFolder))
	mux.HandleFunc("GET /api/v1/storage/{resource}/{path...}", s.readIndexedFile)
	mux.HandleFunc("GET /api/v1/storage-policy/history", s.readHistoryPolicy)
	mux.HandleFunc("PUT /api/v1/storage-policy/history", s.updateHistoryPolicy)
	mux.HandleFunc("GET /api/v1/storage-trash/{resource}", s.listTrash)
	mux.HandleFunc("DELETE /api/v1/storage-trash/{resource}/{revision}", s.removeTrashEntry)
	mux.HandleFunc("GET /api/v1/storage-policy/trash", s.readTrashPolicy)
	mux.HandleFunc("PUT /api/v1/storage-policy/trash", s.updateTrashPolicy)
}

func storageTarget(r *http.Request) (resource, relative string, ok bool) {
	resource, relative = r.PathValue("resource"), r.PathValue("path")
	return resource, relative, validStorageResource(resource) && validStoragePath(relative)
}

func currentRevision(ctx context.Context, q accountQuery, resource, relative string) (indexedRevision, error) {
	var item indexedRevision
	err := q.QueryRowContext(ctx, `SELECT r.revision,r.digest,r.size FROM indexed_files i JOIN file_revisions r
		ON r.revision=i.revision WHERE i.resource=? AND i.path=?`, resource, relative).Scan(&item.Revision, &item.Digest, &item.Size)
	return item, err
}

func revisionPrecondition(r *http.Request, item indexedRevision) int {
	match, absent := r.Header.Values("If-Match"), r.Header.Values("If-None-Match")
	switch {
	case len(match) == 0 && len(absent) == 0:
		return http.StatusPreconditionRequired
	case len(match) == 1 && len(absent) == 0:
		if item.Revision != "" && match[0] == strconv.Quote(item.Revision) {
			return http.StatusOK
		}
	case len(match) == 0 && len(absent) == 1 && absent[0] == "*":
		if item.Revision == "" {
			return http.StatusOK
		}
	default:
		return http.StatusBadRequest
	}
	return http.StatusConflict
}

func storageAccess(ctx context.Context, tx *sql.Tx, user account, resource string, required int) (int, error) {
	if owner, personal := personalOwner(resource); personal {
		if user.ID != owner {
			return http.StatusForbidden, nil
		}
		return http.StatusOK, nil
	}
	permission, err := effectivePermission(ctx, tx, user.ID, resource)
	if err != nil {
		return 0, err
	}
	if permission < required {
		return http.StatusForbidden, nil
	}
	return http.StatusOK, nil
}

func indexingPreflight(ctx context.Context, tx *sql.Tx, user account, r *http.Request, resource, relative string) (int, error) {
	status, err := storageAccess(ctx, tx, user, resource, 3)
	if err != nil || status != http.StatusOK {
		return status, err
	}
	item, err := currentRevision(ctx, tx, resource, relative)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if status := revisionPrecondition(r, item); status != http.StatusOK {
		return status, nil
	}
	pending, err := preparedConflict(ctx, tx, resource, relative)
	if err != nil {
		return 0, err
	}
	if pending {
		return http.StatusConflict, nil
	}
	var overlaps bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM indexed_files WHERE resource=?
		AND (substr(path,1,length(?)+1)=?||'/' OR substr(?,1,length(path)+1)=path||'/'))
		OR EXISTS(SELECT 1 FROM folder_revisions WHERE resource=? AND path=?)`,
		resource, relative, relative, relative, resource, relative).Scan(&overlaps)
	if err != nil {
		return 0, err
	}
	if overlaps {
		return http.StatusConflict, nil
	}
	return http.StatusOK, nil
}

func (s *state) indexFile(w http.ResponseWriter, r *http.Request) {
	resource, relative, ok := storageTarget(r)
	if !ok {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	ctx := r.Context()
	status, err := s.authorizeIndex(r, resource, relative)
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
	item, err := s.storage.retainSource(ctx, resourceRoot(resource)+"/"+relative)
	switch {
	case errors.Is(err, errSourceChanged):
		sendReply(w, reply{http.StatusConflict, nil}, nil)
		return
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, unix.ENOTDIR):
		sendReply(w, reply{http.StatusNotFound, nil}, nil)
		return
	case errors.Is(err, fs.ErrInvalid), errors.Is(err, unix.ELOOP), errors.Is(err, unix.EXDEV):
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	case errors.Is(err, unix.ENOSPC), errors.Is(err, unix.EDQUOT):
		sendReply(w, reply{http.StatusInsufficientStorage, nil}, nil)
		return
	case err != nil:
		sendReply(w, reply{}, err)
		return
	}
	s.transaction(w, r, func(ctx context.Context, tx *sql.Tx, user account, r *http.Request) (reply, error) {
		status, err := indexingPreflight(ctx, tx, user, r, resource, relative)
		if err != nil || status != http.StatusOK {
			return reply{status, nil}, err
		}
		if err := publishIndex(ctx, tx, user.ID, resource, relative, item); err != nil {
			return reply{}, err
		}
		return reply{http.StatusCreated, item}, nil
	}, true, true)
}

func (s *state) authorizeIndex(r *http.Request, resource, relative string) (int, error) {
	ctx := r.Context()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	user, err := sessionAccount(ctx, tx, bearer(r))
	if errors.Is(err, sql.ErrNoRows) {
		return http.StatusUnauthorized, nil
	}
	if err != nil {
		return 0, err
	}
	if !user.Admin {
		return http.StatusForbidden, nil
	}
	return indexingPreflight(ctx, tx, user, r, resource, relative)
}

func publishIndex(ctx context.Context, tx *sql.Tx, actor any, resource, relative string, item indexedRevision) error {
	now := time.Now().Unix()
	if _, err := tx.ExecContext(ctx, `UPDATE file_revisions SET superseded_at=?
		WHERE revision=(SELECT revision FROM indexed_files WHERE resource=? AND path=?)`, now, resource, relative); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO file_revisions(revision,digest,size,resource,path,source_fingerprint) VALUES(?,?,?,?,?,?)",
		item.Revision, item.Digest, item.Size, resource, relative, item.sourceFingerprint); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO indexed_files VALUES(?,?,?)
		ON CONFLICT(resource,path) DO UPDATE SET revision=excluded.revision`, resource, relative, item.Revision); err != nil {
		return err
	}
	if err := touchAncestors(ctx, tx, resource, relative); err != nil {
		return err
	}
	if owner, personal := personalOwner(resource); personal {
		if _, err := tx.ExecContext(ctx, "INSERT INTO file_owners VALUES(?,?,?) ON CONFLICT DO NOTHING", resource, relative, owner); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO change_log(resource,path,revision,actor,committed_at) VALUES(?,?,?,?,?)",
		resource, relative, item.Revision, actor, now)
	return err
}

func touchAncestors(ctx context.Context, tx *sql.Tx, resource, relative string) error {
	for folder := path.Dir(relative); ; folder = path.Dir(folder) {
		if _, err := tx.ExecContext(ctx, `INSERT INTO folder_revisions VALUES(?,?,?)
			ON CONFLICT(resource,path) DO UPDATE SET revision=excluded.revision`, resource, folder, rand.Text()); err != nil {
			return err
		}
		if folder == "." {
			break
		}
	}
	return nil
}

func (s *state) readIndexedFile(w http.ResponseWriter, r *http.Request) {
	resource, relative, ok := storageTarget(r)
	if !ok {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	item, file, status, err := s.authorizedRevision(r, resource, relative, r.URL.Query().Get("revision"))
	if err != nil || status != http.StatusOK {
		sendReply(w, reply{status, nil}, err)
		return
	}
	defer file.Close()
	if err := verifyRetained(r.Context(), file, item); err != nil {
		sendReply(w, reply{}, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment")
	w.Header().Set("Content-Length", strconv.FormatInt(item.Size, 10))
	w.Header().Set("ETag", strconv.Quote(item.Revision))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = io.CopyN(w, file, item.Size)
	}
}

func (s *state) authorizedRevision(r *http.Request, resource, relative, revision string) (indexedRevision, *os.File, int, error) {
	var item indexedRevision
	ctx := r.Context()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return item, nil, 0, err
	}
	defer tx.Rollback()
	user, err := sessionAccount(ctx, tx, bearer(r))
	if errors.Is(err, sql.ErrNoRows) {
		return item, nil, http.StatusUnauthorized, nil
	}
	if err != nil {
		return item, nil, 0, err
	}
	status, err := storageAccess(ctx, tx, user, resource, 1)
	if err != nil || status != http.StatusOK {
		return item, nil, status, err
	}
	pending, err := preparedConflict(ctx, tx, resource, relative)
	if err != nil {
		return item, nil, 0, err
	}
	if pending {
		return item, nil, http.StatusServiceUnavailable, nil
	}
	if revision != "" {
		err = tx.QueryRowContext(ctx, `SELECT revision,digest,size FROM file_revisions
			WHERE resource=? AND path=? AND revision=?`, resource, relative, revision).
			Scan(&item.Revision, &item.Digest, &item.Size)
	} else {
		item, err = currentRevision(ctx, tx, resource, relative)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return item, nil, http.StatusNotFound, nil
	}
	if err != nil {
		return item, nil, 0, err
	}
	file, err := s.storage.retained.Open(item.Revision)
	return item, file, http.StatusOK, err
}

func (s *state) restoreFileVersion(w http.ResponseWriter, r *http.Request) {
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
	if !validStoragePath(input.Path) || len(input.Revision) != 26 {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	item, file, status, err := s.authorizedRevision(r, resource, input.Path, input.Revision)
	if err != nil || status != http.StatusOK {
		sendReply(w, reply{status, nil}, err)
		return
	}
	defer file.Close()
	s.createSharedFile(w, r, resource, relative, item.Size, func(ctx context.Context, op *preparedCreate) error {
		if err := verifyRetained(ctx, file, item); err != nil {
			return err
		}
		return s.storage.stageCreation(ctx, op, file)
	})
}
