package main

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"

	"lukechampine.com/blake3"
)

const (
	webArchiveMaxBytes   = 64 << 20
	webArchiveMaxEntries = 4096
)

func (s *state) downloadFolderArchive(w http.ResponseWriter, r *http.Request) {
	resource, relative, ok := storageTarget(r)
	if !ok {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	if len(r.Header.Values("If-Match")) != 1 || r.Header.Get("If-Match") == "" {
		sendReply(w, reply{http.StatusPreconditionRequired, nil}, nil)
		return
	}
	ctx := r.Context()
	entries, status, err := s.archiveEntries(ctx, bearer(r), resource, relative, r.Header.Get("If-Match"))
	if err != nil || status != http.StatusOK {
		sendReply(w, reply{status, nil}, err)
		return
	}
	s.sendFolderArchive(w, r, relative, entries)
}

func (s *state) sendFolderArchive(w http.ResponseWriter, r *http.Request, relative string, entries []treeEntry) {
	select {
	case s.storage.indexing <- struct{}{}:
		defer func() { <-s.storage.indexing }()
	default:
		sendReply(w, reply{http.StatusTooManyRequests, nil}, nil)
		return
	}
	name := path.Base(relative)
	if !safeZipMember(name) {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	var data bytes.Buffer
	if err := s.storage.writeFolderArchive(r.Context(), &data, name, entries); err != nil {
		sendReply(w, reply{}, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name + ".zip"}))
	w.Header().Set("Content-Length", strconv.Itoa(data.Len()))
	if r.Method != http.MethodHead {
		_, _ = data.WriteTo(w)
	}
}

func (s *state) archiveEntries(ctx context.Context, token, resource, relative, match string) ([]treeEntry, int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	user, err := sessionAccount(ctx, tx, token)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, http.StatusUnauthorized, nil
	}
	if err != nil {
		return nil, 0, err
	}
	status, err := storageAccess(ctx, tx, user, resource, 1)
	if status != http.StatusOK || err != nil {
		return nil, status, err
	}
	return archiveEntriesForPath(ctx, tx, resource, relative, match)
}

func archiveEntriesForPath(ctx context.Context, tx *sql.Tx, resource, relative, match string) ([]treeEntry, int, error) {
	var revision string
	err := tx.QueryRowContext(ctx, "SELECT revision FROM folder_revisions WHERE resource=? AND path=?", resource, relative).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, http.StatusNotFound, nil
	}
	if err != nil {
		return nil, 0, err
	}
	if match != strconv.Quote(revision) {
		return nil, http.StatusConflict, nil
	}
	pending, err := preparedConflict(ctx, tx, resource, relative)
	if err != nil || pending {
		return nil, http.StatusServiceUnavailable, err
	}
	prefix := relative + "/"
	rows, err := tx.QueryContext(ctx, `SELECT i.path,i.revision,r.digest,r.size,0 FROM indexed_files i
		JOIN file_revisions r ON r.revision=i.revision WHERE i.resource=? AND substr(i.path,1,length(?))=?
		UNION ALL SELECT path,revision,'',0,1 FROM folder_revisions
		WHERE resource=? AND substr(path,1,length(?))=? ORDER BY 1 LIMIT ?`,
		resource, prefix, prefix, resource, prefix, prefix, webArchiveMaxEntries+1)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var entries []treeEntry
	var size int64
	for rows.Next() {
		var entry treeEntry
		if err := rows.Scan(&entry.Path, &entry.Revision, &entry.Digest, &entry.Size, &entry.Directory); err != nil {
			return nil, 0, err
		}
		entry.Path = strings.TrimPrefix(entry.Path, prefix)
		if !safeZipMember(entry.Path) {
			return nil, http.StatusBadRequest, nil
		}
		if len(entries) == webArchiveMaxEntries || entry.Size > webArchiveMaxBytes-size {
			return nil, http.StatusRequestEntityTooLarge, nil
		}
		size += entry.Size
		entries = append(entries, entry)
	}
	return entries, http.StatusOK, rows.Err()
}

func safeZipMember(value string) bool {
	if !validStoragePath(value) || strings.ContainsAny(value, `:<>"|?*`) {
		return false
	}
	for _, component := range strings.Split(value, "/") {
		if strings.TrimRight(component, ". ") != component || strings.IndexFunc(component, func(r rune) bool { return r < 32 }) >= 0 {
			return false
		}
		stem, _, _ := strings.Cut(strings.ToUpper(component), ".")
		stem = strings.TrimRight(stem, " ")
		switch stem {
		case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
			return false
		}
		if (strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT")) &&
			len([]rune(stem[3:])) == 1 && strings.Contains("0123456789¹²³", stem[3:]) {
			return false
		}
	}
	return true
}

func (s *fileStorage) writeFolderArchive(ctx context.Context, output io.Writer, name string, entries []treeEntry) error {
	archive := zip.NewWriter(output)
	if _, err := archive.Create(name + "/"); err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		member := name + "/" + entry.Path
		if entry.Directory {
			if _, err := archive.Create(member + "/"); err != nil {
				return err
			}
			continue
		}
		writer, err := archive.CreateHeader(&zip.FileHeader{Name: member, Method: zip.Store})
		if err != nil {
			return err
		}
		file, err := s.retained.Open(entry.Revision)
		if err != nil {
			return err
		}
		info, err := file.Stat()
		if err == nil && (!info.Mode().IsRegular() || info.Size() != entry.Size) {
			err = errSourceChanged
		}
		if err == nil {
			hash := blake3.New(32, nil)
			_, err = io.CopyN(io.MultiWriter(writer, hash), contextReader{ctx, file}, entry.Size)
			if err == nil && hex.EncodeToString(hash.Sum(nil)) != entry.Digest {
				err = errSourceChanged
			}
		}
		file.Close()
		if err != nil {
			return err
		}
	}
	return archive.Close()
}
