package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"errors"
	"io"
	"mime"
	"net/http"
	"path"
	"strconv"
	"time"
)

func migratePublicLinks(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `CREATE TABLE public_links (
		id TEXT PRIMARY KEY, digest BLOB NOT NULL UNIQUE, owner INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		resource TEXT NOT NULL, path TEXT NOT NULL, revision TEXT NOT NULL,
		directory INTEGER NOT NULL, expires INTEGER, salt BLOB, password_hash BLOB
	)`); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "PRAGMA user_version=23")
	return err
}

type publicLink struct {
	ID        string `json:"id"`
	Resource  string `json:"resource"`
	Path      string `json:"path"`
	Directory bool   `json:"is_directory"`
	Expires   *int64 `json:"expires,omitempty"`
	Protected bool   `json:"protected"`
}

func (s *state) createPublicLink(w http.ResponseWriter, r *http.Request) {
	resource, relative, ok := storageTarget(r)
	if !ok {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	if len(r.Header.Values("If-Match")) != 1 || r.Header.Get("If-Match") == "" {
		sendReply(w, reply{http.StatusPreconditionRequired, nil}, nil)
		return
	}
	var input struct {
		Directory  bool   `json:"is_directory"`
		ExpiryDays *int   `json:"expiry_days"`
		Password   string `json:"password"`
	}
	if !readJSON(w, r, &input) {
		return
	}
	if (input.ExpiryDays != nil && (*input.ExpiryDays < 1 || *input.ExpiryDays > 3650)) ||
		(input.Password != "" && !validPassword(input.Password)) {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	s.transaction(w, r, func(ctx context.Context, tx *sql.Tx, user account, _ *http.Request) (reply, error) {
		status, err := storageAccess(ctx, tx, user, resource, 3)
		if err != nil || status != http.StatusOK {
			return reply{status, nil}, err
		}
		revision, status, err := publicTargetRevision(ctx, tx, resource, relative, input.Directory)
		if err != nil || status != http.StatusOK {
			return reply{status, nil}, err
		}
		if strconv.Quote(revision.Revision) != r.Header.Get("If-Match") {
			return reply{http.StatusConflict, nil}, nil
		}
		now := time.Now()
		if _, err := tx.ExecContext(ctx, "DELETE FROM public_links WHERE owner=? AND expires<=?", user.ID, now.Unix()); err != nil {
			return reply{}, err
		}
		var count int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM public_links WHERE owner=?", user.ID).Scan(&count); err != nil {
			return reply{}, err
		}
		if count >= 100 {
			return reply{http.StatusTooManyRequests, nil}, nil
		}
		var expiry *int64
		if input.ExpiryDays != nil {
			value := now.Add(time.Duration(*input.ExpiryDays) * 24 * time.Hour).Unix()
			expiry = &value
		}
		var salt, hash []byte
		if input.Password != "" {
			salt = make([]byte, 16)
			rand.Read(salt)
			hash = derivePassword(input.Password, salt)
			defer clear(hash)
		}
		token, id := rand.Text(), rand.Text()
		if _, err := tx.ExecContext(ctx, "INSERT INTO public_links VALUES(?,?,?,?,?,?,?,?,?,?)",
			id, secretDigest(token), user.ID, resource, relative, revision.Revision, input.Directory, expiry, salt, hash); err != nil {
			return reply{}, err
		}
		return reply{http.StatusCreated, map[string]string{"id": id, "url": "/share/" + token}},
			audit(ctx, tx, user.ID, "public_link.created", nil)
	}, true, false)
}

func (s *state) listPublicLinks(w http.ResponseWriter, r *http.Request) {
	s.transaction(w, r, func(ctx context.Context, tx *sql.Tx, user account, _ *http.Request) (reply, error) {
		rows, err := tx.QueryContext(ctx, `SELECT id,resource,path,directory,expires,COALESCE(length(password_hash),0)>0
			FROM public_links WHERE owner=? AND (expires IS NULL OR expires>?) ORDER BY rowid DESC LIMIT 100`,
			user.ID, time.Now().Unix())
		if err != nil {
			return reply{}, err
		}
		defer rows.Close()
		items := []publicLink{}
		for rows.Next() {
			var item publicLink
			if err := rows.Scan(&item.ID, &item.Resource, &item.Path, &item.Directory, &item.Expires, &item.Protected); err != nil {
				return reply{}, err
			}
			items = append(items, item)
		}
		return reply{http.StatusOK, items}, rows.Err()
	}, true, false)
}

func (s *state) revokePublicLink(w http.ResponseWriter, r *http.Request) {
	s.transaction(w, r, func(ctx context.Context, tx *sql.Tx, user account, r *http.Request) (reply, error) {
		result, err := tx.ExecContext(ctx, "DELETE FROM public_links WHERE id=? AND owner=?", r.PathValue("link"), user.ID)
		if err != nil {
			return reply{}, err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return reply{}, err
		}
		if count == 0 {
			return reply{http.StatusNotFound, nil}, nil
		}
		return reply{http.StatusNoContent, nil}, audit(ctx, tx, user.ID, "public_link.revoked", nil)
	}, true, false)
}

func publicTargetRevision(ctx context.Context, tx *sql.Tx, resource, relative string, directory bool) (indexedRevision, int, error) {
	var revision indexedRevision
	pending, err := preparedConflict(ctx, tx, resource, relative)
	if pending || err != nil {
		return revision, http.StatusServiceUnavailable, err
	}
	if directory {
		err = tx.QueryRowContext(ctx, "SELECT revision FROM folder_revisions WHERE resource=? AND path=?", resource, relative).
			Scan(&revision.Revision)
	} else {
		revision, err = currentRevision(ctx, tx, resource, relative)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return revision, http.StatusNotFound, nil
	}
	return revision, http.StatusOK, err
}

func (s *state) downloadPublicLink(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	if len(token) != 26 {
		sendReply(w, reply{http.StatusNotFound, nil}, nil)
		return
	}
	ctx, digest := r.Context(), secretDigest(token)
	var salt, hash []byte
	err := s.db.QueryRowContext(ctx, "SELECT salt,password_hash FROM public_links WHERE digest=? AND (expires IS NULL OR expires>?)",
		digest, time.Now().Unix()).Scan(&salt, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		sendReply(w, reply{http.StatusNotFound, nil}, nil)
		return
	}
	if err != nil {
		sendReply(w, reply{}, err)
		return
	}
	if len(hash) != 0 {
		var input struct{ Password string }
		if r.Method != http.MethodPost {
			sendReply(w, reply{http.StatusUnauthorized, nil}, nil)
			return
		}
		if !readJSON(w, r, &input) {
			return
		}
		if !validPassword(input.Password) {
			sendReply(w, reply{http.StatusUnauthorized, nil}, nil)
			return
		}
		if !s.linkPasswordGate.enter() {
			sendReply(w, reply{http.StatusTooManyRequests, nil}, nil)
			return
		}
		calculated := derivePassword(input.Password, salt)
		verified := subtle.ConstantTimeCompare(calculated, hash) == 1
		clear(calculated)
		s.linkPasswordGate.leave(verified)
		if !verified {
			sendReply(w, reply{http.StatusUnauthorized, nil}, nil)
			return
		}
	}
	s.servePublicRevision(w, r, digest)
}

func (s *state) servePublicRevision(w http.ResponseWriter, r *http.Request, digest []byte) {
	ctx := r.Context()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		sendReply(w, reply{}, err)
		return
	}
	defer tx.Rollback()
	var owner account
	var link publicLink
	var saved string
	err = tx.QueryRowContext(ctx, `SELECT owner,resource,path,revision,directory FROM public_links
		WHERE digest=? AND (expires IS NULL OR expires>?)`, digest, time.Now().Unix()).
		Scan(&owner.ID, &link.Resource, &link.Path, &saved, &link.Directory)
	if errors.Is(err, sql.ErrNoRows) {
		sendReply(w, reply{http.StatusNotFound, nil}, nil)
		return
	}
	if err != nil {
		sendReply(w, reply{}, err)
		return
	}
	status, err := storageAccess(ctx, tx, owner, link.Resource, 3)
	if err != nil || status != http.StatusOK {
		sendReply(w, reply{http.StatusNotFound, nil}, err)
		return
	}
	item, status, err := publicTargetRevision(ctx, tx, link.Resource, link.Path, link.Directory)
	if err != nil || status != http.StatusOK || item.Revision != saved {
		if status == http.StatusOK {
			status = http.StatusNotFound
		}
		sendReply(w, reply{status, nil}, err)
		return
	}
	if link.Directory {
		entries, status, err := archiveEntriesForPath(ctx, tx, link.Resource, link.Path, strconv.Quote(saved))
		if err != nil || status != http.StatusOK {
			sendReply(w, reply{status, nil}, err)
			return
		}
		tx.Rollback()
		s.sendFolderArchive(w, r, link.Path, entries)
		return
	}
	file, err := s.storage.retained.Open(saved)
	tx.Rollback()
	if err != nil {
		sendReply(w, reply{}, err)
		return
	}
	defer file.Close()
	if err := verifyRetained(ctx, file, item); err != nil {
		sendReply(w, reply{}, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(item.Size, 10))
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(link.Path)}))
	if r.Method != http.MethodHead {
		_, _ = io.CopyN(w, file, item.Size)
	}
}
