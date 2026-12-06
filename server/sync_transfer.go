package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"lukechampine.com/blake3"
)

const (
	minTransferBlock  = 64 << 10
	maxTransferBlock  = 4 << 20
	downloadBlockSize = 1 << 20
	maxUploadBlocks   = maxCreateBytes/minTransferBlock + 1
)

func migrateSyncTransfers(ctx context.Context, tx *sql.Tx) error {
	for _, query := range []string{
		`CREATE TABLE sync_uploads (
			actor INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			device TEXT NOT NULL, id TEXT NOT NULL, resource TEXT NOT NULL, path TEXT NOT NULL,
			request BLOB NOT NULL, request_digest TEXT NOT NULL, expires INTEGER NOT NULL,
			pending_revision TEXT UNIQUE, outcome BLOB, committed_at INTEGER,
			PRIMARY KEY(actor,device,id)
		)`,
		`CREATE TABLE sync_upload_blocks (
			actor INTEGER NOT NULL, device TEXT NOT NULL, id TEXT NOT NULL,
			position INTEGER NOT NULL, content BLOB NOT NULL,
			PRIMARY KEY(actor,device,id,position),
			FOREIGN KEY(actor,device,id) REFERENCES sync_uploads(actor,device,id) ON DELETE CASCADE
		)`,
		`CREATE TRIGGER release_sync_create AFTER DELETE ON prepared_creates BEGIN
			UPDATE sync_uploads SET pending_revision=NULL WHERE pending_revision=OLD.revision; END`,
		`CREATE TRIGGER release_sync_replace AFTER DELETE ON prepared_replacements BEGIN
			UPDATE sync_uploads SET pending_revision=NULL WHERE pending_revision=OLD.revision; END`,
		"PRAGMA user_version=21",
	} {
		if _, err := tx.ExecContext(ctx, query); err != nil {
			return err
		}
	}
	return nil
}

type transferBlock struct {
	Size   int    `json:"size"`
	Digest string `json:"digest"`
}

type transferManifest struct {
	Version int             `json:"version"`
	Size    int64           `json:"size"`
	Digest  string          `json:"digest"`
	Blocks  []transferBlock `json:"blocks"`
}

func validLowerHex(value string, length int) bool {
	if len(value) != length {
		return false
	}
	for _, char := range value {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return false
		}
	}
	return true
}

func transferDigest(data []byte) string {
	digest := blake3.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func (m transferManifest) valid() bool {
	if m.Version != 1 || m.Size < 0 || m.Size > maxCreateBytes || !validLowerHex(m.Digest, 64) ||
		m.Blocks == nil || len(m.Blocks) > maxUploadBlocks {
		return false
	}
	var sum int64
	for index, block := range m.Blocks {
		if block.Size < 1 || block.Size > maxTransferBlock || !validLowerHex(block.Digest, 64) ||
			(index < len(m.Blocks)-1 && block.Size < minTransferBlock) {
			return false
		}
		sum += int64(block.Size)
	}
	return sum == m.Size
}

type uploadRequest struct {
	Resource         string           `json:"resource"`
	Path             string           `json:"path"`
	ExpectedRevision string           `json:"expected_revision,omitempty"`
	ExpectedAbsent   bool             `json:"expected_absent,omitempty"`
	Manifest         transferManifest `json:"manifest"`
}

func (u uploadRequest) valid() bool {
	return validStorageResource(u.Resource) && validStoragePath(u.Path) &&
		(u.ExpectedAbsent == (u.ExpectedRevision == "")) &&
		len(u.ExpectedRevision) <= 128 && u.Manifest.valid()
}

type uploadKey struct {
	actor      int64
	device, id string
}

type uploadTransfer struct {
	uploadKey
	request   uploadRequest
	digest    string
	expires   int64
	pending   sql.NullString
	outcome   json.RawMessage
	committed sql.NullInt64
}

func lookupUpload(ctx context.Context, tx *sql.Tx, key uploadKey) (uploadTransfer, error) {
	u := uploadTransfer{uploadKey: key}
	var raw, outcome []byte
	err := tx.QueryRowContext(ctx, `SELECT request,request_digest,expires,pending_revision,outcome,committed_at
		FROM sync_uploads WHERE actor=? AND device=? AND id=?`, key.actor, key.device, key.id).
		Scan(&raw, &u.digest, &u.expires, &u.pending, &outcome, &u.committed)
	if err != nil {
		return u, err
	}
	u.outcome = outcome
	return u, json.Unmarshal(raw, &u.request)
}

func uploadSession(ctx context.Context, tx *sql.Tx, user account, token string, id string) (uploadKey, error) {
	key := uploadKey{actor: user.ID, id: id}
	err := tx.QueryRowContext(ctx, "SELECT id FROM sessions WHERE user_id=? AND digest=?", user.ID, secretDigest(token)).Scan(&key.device)
	return key, err
}

func uploadExpired(ctx context.Context, tx *sql.Tx, u uploadTransfer) (bool, error) {
	now := time.Now().Unix()
	if !u.committed.Valid {
		return !u.pending.Valid && u.expires <= now, nil
	}
	var days int64
	err := tx.QueryRowContext(ctx, "SELECT retention_days FROM sync_state WHERE singleton=1").Scan(&days)
	return u.committed.Int64 <= now-days*86400, err
}

func uploadView(ctx context.Context, tx *sql.Tx, u uploadTransfer) (reply, error) {
	if len(u.outcome) > 0 {
		return reply{http.StatusOK, struct {
			Outcome json.RawMessage `json:"outcome"`
		}{u.outcome}}, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT position FROM sync_upload_blocks
		WHERE actor=? AND device=? AND id=?`, u.actor, u.device, u.id)
	if err != nil {
		return reply{}, err
	}
	defer rows.Close()
	present := make(map[int]bool)
	for rows.Next() {
		var position int
		if err := rows.Scan(&position); err != nil {
			return reply{}, err
		}
		present[position] = true
	}
	missing := []int{}
	for index := range u.request.Manifest.Blocks {
		if !present[index] {
			missing = append(missing, index)
		}
	}
	return reply{http.StatusOK, struct {
		Missing []int `json:"missing"`
		Pending bool  `json:"pending"`
	}{missing, u.pending.Valid}}, rows.Err()
}

func cleanExpiredUploads(ctx context.Context, tx *sql.Tx, now int64) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM sync_uploads WHERE pending_revision IS NULL AND
		((committed_at IS NULL AND expires<=?) OR
		(committed_at <= ?-(SELECT retention_days*86400 FROM sync_state WHERE singleton=1)))`, now, now)
	return err
}

func (s *state) beginUpload(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("upload")
	var input uploadRequest
	r.Body = http.MaxBytesReader(w, r.Body, 128<<10)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if !validLowerHex(id, 32) || decoder.Decode(&input) != nil ||
		!errors.Is(decoder.Decode(new(json.RawMessage)), io.EOF) || !input.valid() {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	s.transaction(w, r, func(ctx context.Context, tx *sql.Tx, user account, r *http.Request) (reply, error) {
		status, err := storageAccess(ctx, tx, user, input.Resource, 2)
		if status != http.StatusOK || err != nil {
			return reply{status, nil}, err
		}
		key, err := uploadSession(ctx, tx, user, bearer(r), id)
		if err != nil {
			return reply{}, err
		}
		raw, err := json.Marshal(input)
		if err != nil {
			return reply{}, err
		}
		digest := transferDigest(raw)
		old, err := lookupUpload(ctx, tx, key)
		if err == nil {
			if old.digest != digest {
				return reply{http.StatusConflict, nil}, nil
			}
			expired, err := uploadExpired(ctx, tx, old)
			if expired || err != nil {
				return reply{http.StatusGone, nil}, err
			}
			return uploadView(ctx, tx, old)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return reply{}, err
		}
		now := time.Now()
		if err := cleanExpiredUploads(ctx, tx, now.Unix()); err != nil {
			return reply{}, err
		}
		var all, session int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*),COUNT(CASE WHEN actor=? AND device=? THEN 1 END)
			FROM sync_uploads WHERE committed_at IS NULL`, key.actor, key.device).Scan(&all, &session); err != nil {
			return reply{}, err
		}
		if all >= 16 || session >= 4 {
			return reply{http.StatusTooManyRequests, nil}, nil
		}
		expires := now.Add(24 * time.Hour).Unix()
		if _, err := tx.ExecContext(ctx, `INSERT INTO sync_uploads(actor,device,id,resource,path,request,request_digest,expires)
			VALUES(?,?,?,?,?,?,?,?)`, key.actor, key.device, key.id, input.Resource, input.Path, raw, digest, expires); err != nil {
			return reply{}, err
		}
		return uploadView(ctx, tx, uploadTransfer{uploadKey: key, request: input})
	}, true, false)
}

func authorizedUpload(ctx context.Context, tx *sql.Tx, user account, r *http.Request) (uploadTransfer, int, error) {
	id := r.PathValue("upload")
	if !validLowerHex(id, 32) {
		return uploadTransfer{}, http.StatusBadRequest, nil
	}
	key, err := uploadSession(ctx, tx, user, bearer(r), id)
	if err != nil {
		return uploadTransfer{}, 0, err
	}
	u, err := lookupUpload(ctx, tx, key)
	if errors.Is(err, sql.ErrNoRows) {
		return u, http.StatusNotFound, nil
	}
	if err != nil {
		return u, 0, err
	}
	status, err := storageAccess(ctx, tx, user, u.request.Resource, 2)
	if status != http.StatusOK || err != nil {
		return u, status, err
	}
	expired, err := uploadExpired(ctx, tx, u)
	if expired {
		return u, http.StatusGone, err
	}
	return u, http.StatusOK, err
}

func (s *state) uploadStatus(w http.ResponseWriter, r *http.Request) {
	s.transaction(w, r, func(ctx context.Context, tx *sql.Tx, user account, r *http.Request) (reply, error) {
		u, status, err := authorizedUpload(ctx, tx, user, r)
		if status != http.StatusOK || err != nil {
			return reply{status, nil}, err
		}
		if r.Method == http.MethodGet {
			return uploadView(ctx, tx, u)
		}
		if u.pending.Valid || u.committed.Valid {
			return reply{http.StatusConflict, nil}, nil
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM sync_uploads WHERE actor=? AND device=? AND id=?", u.actor, u.device, u.id)
		return reply{http.StatusNoContent, nil}, err
	}, true, false)
}

func (s *state) writeUploadBlock(w http.ResponseWriter, r *http.Request) {
	position, err := strconv.Atoi(r.PathValue("index"))
	if err != nil || position < 0 || position >= maxUploadBlocks {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	if encoding := r.Header.Get("Content-Encoding"); encoding != "" && !strings.EqualFold(encoding, "identity") {
		sendReply(w, reply{http.StatusUnsupportedMediaType, nil}, nil)
		return
	}
	if _, err := sessionAccount(r.Context(), s.db, bearer(r)); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			sendReply(w, reply{http.StatusUnauthorized, nil}, nil)
		} else {
			sendReply(w, reply{}, err)
		}
		return
	}
	// Bound concurrent buffering without holding SQLite's writer lock over the network.
	select {
	case s.uploadBlockSlots <- struct{}{}:
		defer func() { <-s.uploadBlockSlots }()
	default:
		sendReply(w, reply{http.StatusTooManyRequests, nil}, nil)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxTransferBlock))
	if err != nil {
		sendStorageError(w, err)
		return
	}
	s.transaction(w, r, func(ctx context.Context, tx *sql.Tx, user account, r *http.Request) (reply, error) {
		u, status, err := authorizedUpload(ctx, tx, user, r)
		if status != http.StatusOK || err != nil {
			return reply{status, nil}, err
		}
		if position >= len(u.request.Manifest.Blocks) {
			return reply{http.StatusBadRequest, nil}, nil
		}
		block := u.request.Manifest.Blocks[position]
		if len(body) != block.Size || transferDigest(body) != block.Digest {
			return reply{http.StatusUnprocessableEntity, nil}, nil
		}
		if !u.committed.Valid {
			_, err = tx.ExecContext(ctx, `INSERT INTO sync_upload_blocks VALUES(?,?,?,?,?) ON CONFLICT
				DO UPDATE SET content=excluded.content WHERE content<>excluded.content`,
				u.actor, u.device, u.id, position, body)
		}
		return reply{http.StatusNoContent, nil}, err
	}, true, false)
}

type uploadReader struct {
	ctx      context.Context
	db       *sql.DB
	u        uploadTransfer
	position int
	buffer   []byte
}

var errInvalidUploadBlock = errors.New("invalid or missing upload block")

func (r *uploadReader) Read(out []byte) (int, error) {
	if len(r.buffer) == 0 {
		if r.position == len(r.u.request.Manifest.Blocks) {
			return 0, io.EOF
		}
		err := r.db.QueryRowContext(r.ctx, `SELECT content FROM sync_upload_blocks
			WHERE actor=? AND device=? AND id=? AND position=?`,
			r.u.actor, r.u.device, r.u.id, r.position).Scan(&r.buffer)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, errInvalidUploadBlock
		}
		if err != nil {
			return 0, err
		}
		block := r.u.request.Manifest.Blocks[r.position]
		if len(r.buffer) != block.Size || transferDigest(r.buffer) != block.Digest {
			return 0, errInvalidUploadBlock
		}
		r.position++
	}
	copied := copy(out, r.buffer)
	r.buffer = r.buffer[copied:]
	return copied, nil
}

func (s *state) commitUpload(w http.ResponseWriter, r *http.Request) {
	if _, err := io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, 0)); err != nil {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	ctx, token := r.Context(), bearer(r)
	select {
	case s.storage.indexing <- struct{}{}:
		defer func() { <-s.storage.indexing }()
	default:
		sendReply(w, reply{http.StatusTooManyRequests, nil}, nil)
		return
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		sendReply(w, reply{}, err)
		return
	}
	user, err := sessionAccount(ctx, tx, token)
	if err != nil {
		tx.Rollback()
		if errors.Is(err, sql.ErrNoRows) {
			sendReply(w, reply{http.StatusUnauthorized, nil}, nil)
		} else {
			sendReply(w, reply{}, err)
		}
		return
	}
	u, status, err := authorizedUpload(ctx, tx, user, r)
	tx.Rollback()
	if status != http.StatusOK || err != nil {
		sendReply(w, reply{status, nil}, err)
		return
	}
	if u.committed.Valid {
		sendReply(w, reply{http.StatusOK, u.outcome}, nil)
		return
	}
	if u.pending.Valid {
		sendReply(w, reply{http.StatusServiceUnavailable, nil}, nil)
		return
	}
	result, err := s.publishUpload(ctx, token, u)
	if errors.Is(err, unix.ENOSPC) || errors.Is(err, unix.EDQUOT) {
		sendStorageError(w, err)
		return
	}
	sendReply(w, result, err)
}

func (s *state) publishUpload(ctx context.Context, token string, u uploadTransfer) (reply, error) {
	input := u.request
	op := preparedReplacement{preparedCreate: preparedCreate{
		resource: input.Resource, relative: input.Path, upload: &u,
		indexedRevision: indexedRevision{Revision: rand.Text(), Size: input.Manifest.Size},
	}}
	match := strconv.Quote(input.ExpectedRevision)
	prepare := func(persist bool) (int, error) {
		if input.ExpectedAbsent {
			return s.prepareCreate(ctx, token, &op.preparedCreate, persist)
		}
		return s.prepareReplacement(ctx, token, match, &op, persist)
	}
	status, err := prepare(false)
	if status != http.StatusOK || err != nil {
		return reply{status, nil}, err
	}
	reader := &uploadReader{ctx: ctx, db: s.db, u: u}
	if err := s.storage.stageCreation(ctx, &op.preparedCreate, reader); err != nil {
		if errors.Is(err, errInvalidUploadBlock) {
			return reply{http.StatusUnprocessableEntity, nil}, nil
		}
		return reply{}, err
	}
	if op.Digest != input.Manifest.Digest || op.Size != input.Manifest.Size {
		s.storage.discardPreparedCreate(op.preparedCreate)
		return reply{http.StatusUnprocessableEntity, nil}, nil
	}
	status, err = prepare(true)
	if status != http.StatusOK || err != nil {
		if err == nil {
			s.storage.discardPreparedCreate(op.preparedCreate)
		}
		return reply{status, nil}, err
	}
	if input.ExpectedAbsent {
		status, err = s.publishCreate(ctx, token, op.preparedCreate)
	} else {
		status, err = s.publishReplacement(ctx, token, op)
	}
	if status >= 200 && status < 300 && err == nil {
		return reply{http.StatusOK, op.indexedRevision}, nil
	}
	return reply{status, nil}, err
}

func attachSyncUpload(ctx context.Context, tx *sql.Tx, op preparedCreate) (int, error) {
	if op.upload == nil {
		return http.StatusOK, nil
	}
	u := op.upload
	result, err := tx.ExecContext(ctx, `UPDATE sync_uploads SET pending_revision=?
		WHERE actor=? AND device=? AND id=? AND request_digest=? AND pending_revision IS NULL
		AND committed_at IS NULL AND expires>?`, op.Revision, u.actor, u.device, u.id, u.digest, time.Now().Unix())
	if err != nil {
		return 0, err
	}
	count, err := result.RowsAffected()
	if count != 1 || err != nil {
		return http.StatusConflict, err
	}
	return http.StatusOK, nil
}

func finishSyncUpload(ctx context.Context, tx *sql.Tx, item indexedRevision) error {
	raw, err := json.Marshal(item)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, "UPDATE sync_uploads SET outcome=?,committed_at=? WHERE pending_revision=?",
		raw, time.Now().Unix(), item.Revision)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if count == 0 || err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM sync_upload_blocks WHERE (actor,device,id) IN
		(SELECT actor,device,id FROM sync_uploads WHERE pending_revision=?)`, item.Revision)
	return err
}
