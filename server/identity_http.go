package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

type reply struct {
	status int
	body   any
}

func sendReply(w http.ResponseWriter, result reply, err error) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if err != nil {
		result = reply{http.StatusServiceUnavailable, nil}
	}
	if result.status >= 400 {
		http.Error(w, http.StatusText(result.status), result.status)
		return
	}
	if result.body == nil {
		w.WriteHeader(result.status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(result.status)
	_ = json.NewEncoder(w).Encode(result.body)
}

func readJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if decoder.Decode(dst) == nil && errors.Is(decoder.Decode(new(json.RawMessage)), io.EOF) {
		return true
	}
	sendReply(w, reply{http.StatusBadRequest, nil}, nil)
	return false
}

type identityOperation func(context.Context, *sql.Tx, account, *http.Request) (reply, error)

func (s *state) transaction(w http.ResponseWriter, r *http.Request, operation identityOperation, secure, admin bool) {
	ctx := r.Context()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		sendReply(w, reply{}, err)
		return
	}
	defer tx.Rollback()
	var user account
	if secure {
		user, err = sessionAccount(ctx, tx, bearer(r))
		switch {
		case errors.Is(err, sql.ErrNoRows):
			sendReply(w, reply{http.StatusUnauthorized, nil}, nil)
			return
		case err != nil:
			sendReply(w, reply{}, err)
			return
		case admin && !user.Admin:
			sendReply(w, reply{http.StatusForbidden, nil}, nil)
			return
		}
	}
	result, err := operation(ctx, tx, user, r)
	if err == nil && result.status < 400 {
		err = tx.Commit()
	}
	sendReply(w, result, err)
}

func bearer(r *http.Request) string {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || len(token) != 26 {
		return ""
	}
	return token
}

type accountQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func sessionAccount(ctx context.Context, db accountQuery, token string) (account, error) {
	var user account
	if token == "" {
		return user, sql.ErrNoRows
	}
	err := db.QueryRowContext(ctx, `SELECT u.id,u.username,u.admin,u.quota_bytes,u.totp
		FROM sessions s JOIN users u ON u.id=s.user_id WHERE s.digest=? AND s.expires>?`,
		secretDigest(token), time.Now().Unix()).Scan(&user.ID, &user.Username, &user.Admin, &user.Quota, &user.totp)
	return user, err
}

func (s *state) identityRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/auth/login", s.login)
	mux.HandleFunc("POST /api/v1/auth/register", s.register)
	mux.HandleFunc("POST /api/v1/auth/invitations", s.invite)
	mux.HandleFunc("POST /api/v1/auth/totp", s.enableTOTP)
	mux.HandleFunc("POST /api/v1/auth/totp/setup", s.setupTOTP)
	mux.HandleFunc("GET /api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		s.transaction(w, r, func(_ context.Context, _ *sql.Tx, user account, _ *http.Request) (reply, error) {
			return reply{http.StatusOK, user}, nil
		}, true, false)
	})
	mux.HandleFunc("DELETE /api/v1/auth/session", func(w http.ResponseWriter, r *http.Request) {
		s.transaction(w, r, func(ctx context.Context, tx *sql.Tx, user account, r *http.Request) (reply, error) {
			if _, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE digest=?", secretDigest(bearer(r))); err != nil {
				return reply{}, err
			}
			return reply{http.StatusNoContent, nil}, audit(ctx, tx, user.ID, "session.revoked", user.ID)
		}, true, false)
	})
	s.managementRoutes(mux)
}

func (s *state) invite(w http.ResponseWriter, r *http.Request) {
	var input struct{ Username string }
	if !readJSON(w, r, &input) {
		return
	}
	if !validUsername.MatchString(input.Username) {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	s.transaction(w, r, func(ctx context.Context, tx *sql.Tx, user account, _ *http.Request) (reply, error) {
		token := rand.Text()
		now := time.Now()
		if _, err := tx.ExecContext(ctx, "DELETE FROM invitations WHERE expires<=? OR username=?", now.Unix(), input.Username); err != nil {
			return reply{}, err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO invitations VALUES(?,?,?)", secretDigest(token), input.Username, now.Add(24*time.Hour).Unix()); err != nil {
			return reply{}, err
		}
		return reply{http.StatusCreated, map[string]string{"invitation": token}}, audit(ctx, tx, user.ID, "invitation.created", nil)
	}, true, true)
}

func (s *state) register(w http.ResponseWriter, r *http.Request) {
	var input struct{ Invitation, Password string }
	if !readJSON(w, r, &input) {
		return
	}
	if len(input.Invitation) != 26 || !validPassword(input.Password) {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	digest := secretDigest(input.Invitation)
	var exists int
	err := s.db.QueryRowContext(r.Context(), "SELECT 1 FROM invitations WHERE digest=? AND expires>?", digest, time.Now().Unix()).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		sendReply(w, reply{http.StatusUnauthorized, nil}, nil)
		return
	}
	if err != nil {
		sendReply(w, reply{}, err)
		return
	}
	if !s.passwordGate.enter() {
		retryAuthentication(w)
		return
	}
	defer s.passwordGate.leave(true)
	salt := make([]byte, 16)
	rand.Read(salt)
	hash := derivePassword(input.Password, salt)
	defer clear(hash)
	s.transaction(w, r, func(ctx context.Context, tx *sql.Tx, _ account, _ *http.Request) (reply, error) {
		var username string
		err := tx.QueryRowContext(ctx, "DELETE FROM invitations WHERE digest=? AND expires>? RETURNING username", digest, time.Now().Unix()).Scan(&username)
		if errors.Is(err, sql.ErrNoRows) {
			return reply{http.StatusUnauthorized, nil}, nil
		}
		if err != nil {
			return reply{}, err
		}
		var id int64
		err = tx.QueryRowContext(ctx, "INSERT INTO users(username,salt,password_hash) VALUES (?,?,?) ON CONFLICT(username) DO NOTHING RETURNING id", username, salt, hash).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return reply{http.StatusConflict, nil}, nil
		}
		if err != nil {
			return reply{}, err
		}
		return reply{http.StatusCreated, account{ID: id, Username: username}}, audit(ctx, tx, id, "user.registered", id)
	}, false, false)
}

func (s *state) login(w http.ResponseWriter, r *http.Request) {
	var input struct{ Username, Password, Code, Device string }
	if !readJSON(w, r, &input) {
		return
	}
	if !validUsername.MatchString(input.Username) || !validPassword(input.Password) || len(input.Device) > 128 {
		sendReply(w, reply{http.StatusUnauthorized, nil}, nil)
		return
	}
	if !s.passwordGate.enter() {
		retryAuthentication(w)
		return
	}
	success := false
	defer func() { s.passwordGate.leave(success) }()
	user, ok, err := s.checkPassword(r.Context(), input.Username, input.Password)
	if err != nil || !ok {
		sendReply(w, reply{http.StatusUnauthorized, nil}, err)
		return
	}
	s.transaction(w, r, func(ctx context.Context, tx *sql.Tx, _ account, _ *http.Request) (reply, error) {
		var secret []byte
		if err := tx.QueryRowContext(ctx, "SELECT totp FROM users WHERE id=?", user.ID).Scan(&secret); err != nil {
			return reply{}, err
		}
		if len(secret) > 0 {
			valid, err := consumeSecondFactor(ctx, tx, user.ID, secret, input.Code, time.Now())
			if err != nil {
				return reply{}, err
			}
			if !valid {
				return reply{http.StatusUnauthorized, nil}, nil
			}
		}
		now := time.Now()
		expires := now.Add(30 * 24 * time.Hour).Unix()
		token, id := rand.Text(), rand.Text()
		if _, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE expires<=?", now.Unix()); err != nil {
			return reply{}, err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO sessions VALUES (?,?,?,?,?)", secretDigest(token), user.ID, expires, id, input.Device); err != nil {
			return reply{}, err
		}
		success = true
		return reply{http.StatusCreated, map[string]any{"token": token, "expires": expires, "id": id}}, audit(ctx, tx, user.ID, "session.created", user.ID)
	}, false, false)
}
