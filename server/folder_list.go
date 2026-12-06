package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"path"
	"strconv"
	"strings"
)

const folderPageSize = 100

type folderListEntry struct {
	Name      string `json:"name"`
	Revision  string `json:"revision"`
	Directory bool   `json:"is_directory"`
	Size      *int64 `json:"size,omitempty"`
}

type folderPage struct {
	Revision string            `json:"revision"`
	Entries  []folderListEntry `json:"entries"`
	Next     string            `json:"next,omitempty"`
}

func (s *state) listFolder(w http.ResponseWriter, r *http.Request) {
	resource, relative := r.PathValue("resource"), r.PathValue("path")
	after := r.URL.Query().Get("after")
	if !validUsername.MatchString(resource) || (relative != "" && !validStoragePath(relative)) ||
		(after != "" && (!validStoragePath(after) || strings.Contains(after, "/"))) {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	if after != "" && (len(r.Header.Values("If-Match")) != 1 || r.Header.Get("If-Match") == "") {
		sendReply(w, reply{http.StatusPreconditionRequired, nil}, nil)
		return
	}
	s.transaction(w, r, func(ctx context.Context, tx *sql.Tx, user account, _ *http.Request) (reply, error) {
		status, err := storageAccess(ctx, tx, user, resource, 1)
		if err != nil || status != http.StatusOK {
			return reply{status, nil}, err
		}
		folder, prefix := relative, relative+"/"
		if relative == "" {
			folder, prefix = ".", ""
		}
		pending, err := preparedConflict(ctx, tx, resource, folder)
		if err != nil {
			return reply{}, err
		}
		if pending {
			return reply{http.StatusServiceUnavailable, nil}, nil
		}
		page := folderPage{Entries: make([]folderListEntry, 0)}
		err = tx.QueryRowContext(ctx, "SELECT revision FROM folder_revisions WHERE resource=? AND path=?", resource, folder).Scan(&page.Revision)
		if errors.Is(err, sql.ErrNoRows) && relative != "" {
			return reply{http.StatusNotFound, nil}, nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return reply{}, err
		}
		if match := r.Header.Get("If-Match"); match != "" && match != strconv.Quote(page.Revision) {
			return reply{http.StatusConflict, nil}, nil
		}
		rows, err := tx.QueryContext(ctx, `WITH entries AS (
			SELECT path,revision,1 AS directory,NULL AS size FROM folder_revisions
			WHERE resource=? AND path<>'.' AND path>?
			UNION ALL
			SELECT i.path,i.revision,0,r.size FROM indexed_files i JOIN file_revisions r ON r.revision=i.revision
			WHERE i.resource=? AND i.path>?
		)
		SELECT path,revision,directory,size FROM entries
		WHERE substr(path,1,length(?))=? AND instr(substr(path,length(?)+1),'/')=0
		ORDER BY path LIMIT ?`, resource, prefix+after, resource, prefix+after, prefix, prefix, prefix, folderPageSize+1)
		if err != nil {
			return reply{}, err
		}
		defer rows.Close()
		for rows.Next() {
			var entry folderListEntry
			var relativePath string
			if err := rows.Scan(&relativePath, &entry.Revision, &entry.Directory, &entry.Size); err != nil {
				return reply{}, err
			}
			if len(page.Entries) == folderPageSize {
				page.Next = page.Entries[len(page.Entries)-1].Name
				break
			}
			entry.Name = path.Base(relativePath)
			page.Entries = append(page.Entries, entry)
		}
		return reply{http.StatusOK, page}, rows.Err()
	}, true, false)
}
