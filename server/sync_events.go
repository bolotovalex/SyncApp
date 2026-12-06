package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/coder/websocket"
)

const (
	syncEventConnectionLimit = 64
	syncEventPollInterval    = 2 * time.Second
	syncEventPingInterval    = 20 * time.Second
)

func (s *state) syncEvents(w http.ResponseWriter, r *http.Request) {
	resource := r.PathValue("resource")
	if !validStorageResource(resource) {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	token := bearer(r)
	_, status, err := s.syncEventPosition(r.Context(), token, resource)
	if status != http.StatusOK || err != nil {
		sendReply(w, reply{status, nil}, err)
		return
	}
	select {
	case s.syncEventSlots <- struct{}{}:
		defer func() { <-s.syncEventSlots }()
	default:
		sendReply(w, reply{http.StatusTooManyRequests, nil}, nil)
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	lifetime, cancelLifetime := context.WithCancel(r.Context())
	defer cancelLifetime()
	stop := context.AfterFunc(s.shutdown, cancelLifetime)
	defer stop()
	ctx := conn.CloseRead(lifetime)
	poll := time.NewTicker(syncEventPollInterval)
	defer poll.Stop()
	ping := time.NewTicker(syncEventPingInterval)
	defer ping.Stop()
	var seen int64 = -1
	for {
		position, status, err := s.syncEventPosition(ctx, token, resource)
		if err != nil {
			return
		}
		if status != http.StatusOK {
			_ = conn.Close(websocket.StatusPolicyViolation, "access ended")
			return
		}
		if position > seen {
			writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := conn.Write(writeCtx, websocket.MessageText, []byte(`{"type":"journal_changed"}`))
			cancel()
			if err != nil {
				return
			}
			seen = position
		}
		select {
		case <-ctx.Done():
			return
		case <-poll.C:
		case <-ping.C:
			pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := conn.Ping(pingCtx)
			cancel()
			if err != nil {
				return
			}
		}
	}
}

func (s *state) syncEventPosition(ctx context.Context, token, resource string) (int64, int, error) {
	if token == "" {
		return 0, http.StatusUnauthorized, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	user, err := sessionAccount(ctx, tx, token)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, http.StatusUnauthorized, nil
	}
	if err != nil {
		return 0, 0, err
	}
	status, err := storageAccess(ctx, tx, user, resource, 1)
	if status != http.StatusOK || err != nil {
		return 0, status, err
	}
	var position int64
	err = tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(sequence),0) FROM change_log WHERE resource=?", resource).Scan(&position)
	return position, status, err
}
