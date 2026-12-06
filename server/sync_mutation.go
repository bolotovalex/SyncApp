package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"
)

func migrateSyncMutations(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `CREATE TABLE sync_mutations (
		actor INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		device TEXT NOT NULL, operation TEXT NOT NULL, key TEXT NOT NULL, digest TEXT NOT NULL,
		prepared TEXT NOT NULL UNIQUE, status INTEGER, body BLOB, committed_at INTEGER,
		PRIMARY KEY(actor,device,operation,key)
	)`); err != nil {
		return err
	}
	for _, entry := range []struct{ table, column string }{
		{"prepared_creates", "revision"}, {"prepared_folders", "revision"}, {"prepared_deletes", "staged"},
		{"prepared_moves", "revision"}, {"prepared_tree_moves", "revision"},
	} {
		query := "CREATE TRIGGER release_sync_mutation_" + entry.table + " AFTER DELETE ON " + entry.table +
			" BEGIN DELETE FROM sync_mutations WHERE prepared=OLD." + entry.column + " AND committed_at IS NULL; END"
		if _, err := tx.ExecContext(ctx, query); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, "PRAGMA user_version=22")
	return err
}

type syncMutationContextKey struct{}

type syncMutation struct {
	uploadKey
	operation, digest string
}

type mutationRequest struct {
	Resource, Path    string
	IfMatch, IfAbsent []string
	Recursive         string
	Body              json.RawMessage
}

func (s *state) idempotentMutation(operation string, hasBody, move bool, handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		headers := r.Header.Values("Idempotency-Key")
		if len(headers) == 0 {
			handler(w, r)
			return
		}
		resource, relative, ok := storageTarget(r)
		if !ok || len(headers) != 1 || !validLowerHex(headers[0], 32) {
			sendReply(w, reply{http.StatusBadRequest, nil}, nil)
			return
		}
		request := mutationRequest{
			Resource: resource, Path: relative, IfMatch: r.Header.Values("If-Match"),
			IfAbsent: r.Header.Values("If-None-Match"), Recursive: r.URL.Query().Get("recursive"),
		}
		var destination string
		if hasBody {
			raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
			if err != nil {
				sendReply(w, reply{http.StatusBadRequest, nil}, nil)
				return
			}
			var body map[string]any
			if json.Unmarshal(raw, &body) != nil || body == nil {
				sendReply(w, reply{http.StatusBadRequest, nil}, nil)
				return
			}
			destination, _ = body["destination_resource"].(string)
			if move && !validStorageResource(destination) {
				sendReply(w, reply{http.StatusBadRequest, nil}, nil)
				return
			}
			request.Body, err = json.Marshal(body)
			if err != nil {
				sendReply(w, reply{}, err)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
		}
		data, err := json.Marshal(request)
		if err != nil {
			sendReply(w, reply{}, err)
			return
		}
		mutation := syncMutation{operation: operation, digest: transferDigest(data)}
		outcome, err := s.lookupMutation(r, &mutation, headers[0], resource, destination)
		if err != nil || outcome.status != 0 {
			sendReply(w, outcome, err)
			return
		}
		handler(w, r.WithContext(context.WithValue(r.Context(), syncMutationContextKey{}, mutation)))
	}
}

func (s *state) lookupMutation(r *http.Request, mutation *syncMutation, key, resource, destination string) (reply, error) {
	ctx, token := r.Context(), bearer(r)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return reply{}, err
	}
	defer tx.Rollback()
	user, status, err := deletionAccess(ctx, tx, token, resource)
	if status != http.StatusOK || err != nil {
		return reply{status, nil}, err
	}
	if destination != "" {
		status, err := storageAccess(ctx, tx, user, destination, 2)
		if status != http.StatusOK || err != nil {
			return reply{status, nil}, err
		}
	}
	mutation.uploadKey, err = uploadSession(ctx, tx, user, token, key)
	if err != nil {
		return reply{}, err
	}
	var digest string
	var code sql.NullInt64
	var body []byte
	var expired sql.NullBool
	err = tx.QueryRowContext(ctx, `SELECT digest,status,body,
		committed_at <= ?-(SELECT retention_days*86400 FROM sync_state WHERE singleton=1)
		FROM sync_mutations WHERE actor=? AND device=? AND operation=? AND key=?`, time.Now().Unix(),
		mutation.actor, mutation.device, mutation.operation, mutation.id).Scan(&digest, &code, &body, &expired)
	if errors.Is(err, sql.ErrNoRows) {
		return reply{}, nil
	}
	if err != nil {
		return reply{}, err
	}
	if expired.Bool {
		return reply{http.StatusGone, nil}, nil
	}
	if mutation.digest != digest {
		return reply{http.StatusConflict, nil}, nil
	}
	if !code.Valid {
		return reply{http.StatusServiceUnavailable, nil}, nil
	}
	if body == nil {
		return reply{int(code.Int64), nil}, nil
	}
	return reply{int(code.Int64), json.RawMessage(body)}, nil
}

func attachSyncMutation(ctx context.Context, tx *sql.Tx, prepared string) (int, error) {
	mutation, ok := ctx.Value(syncMutationContextKey{}).(syncMutation)
	if !ok {
		return http.StatusOK, nil
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO sync_mutations(actor,device,operation,key,digest,prepared)
		VALUES(?,?,?,?,?,?) ON CONFLICT(actor,device,operation,key) DO NOTHING`,
		mutation.actor, mutation.device, mutation.operation, mutation.id, mutation.digest, prepared)
	if err != nil {
		return 0, err
	}
	count, err := result.RowsAffected()
	if count != 1 || err != nil {
		return http.StatusConflict, err
	}
	return http.StatusOK, nil
}

func finishSyncMutation(ctx context.Context, tx *sql.Tx, prepared string, status int, body any) error {
	var raw []byte
	if body != nil {
		var err error
		raw, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, "UPDATE sync_mutations SET status=?,body=?,committed_at=? WHERE prepared=?",
		status, raw, time.Now().Unix(), prepared)
	return err
}
