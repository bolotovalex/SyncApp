package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"database/sql"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"time"
)

func totpCode(secret []byte, step int64) string {
	var counter [8]byte
	binary.BigEndian.PutUint64(counter[:], uint64(step))
	mac := hmac.New(sha1.New, secret)
	mac.Write(counter[:])
	digest := mac.Sum(nil)
	offset := digest[len(digest)-1] & 15
	number := binary.BigEndian.Uint32(digest[offset:]) & 0x7fffffff
	return fmt.Sprintf("%06d", number%1000000)
}

func matchingStep(secret []byte, code string, now time.Time) int64 {
	current := now.Unix() / 30
	for step := current + 1; step >= current-1; step-- {
		if subtle.ConstantTimeCompare([]byte(totpCode(secret, step)), []byte(code)) == 1 {
			return step
		}
	}
	return -1
}

func consumeSecondFactor(ctx context.Context, tx *sql.Tx, id int64, secret []byte, code string, now time.Time) (bool, error) {
	var result sql.Result
	var err error
	switch len(code) {
	case 6:
		step := matchingStep(secret, code, now)
		if step < 0 {
			return false, nil
		}
		result, err = tx.ExecContext(ctx, "UPDATE users SET last_totp_step=? WHERE id=? AND last_totp_step<?", step, id, step)
	case 26:
		result, err = tx.ExecContext(ctx, "DELETE FROM recovery_codes WHERE user_id=? AND digest=?", id, secretDigest(code))
	default:
		return false, nil
	}
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

func (s *state) setupTOTP(w http.ResponseWriter, r *http.Request) {
	s.transaction(w, r, func(ctx context.Context, tx *sql.Tx, user account, _ *http.Request) (reply, error) {
		if len(user.totp) > 0 {
			return reply{http.StatusConflict, nil}, nil
		}
		secret := make([]byte, 20)
		rand.Read(secret)
		if _, err := tx.ExecContext(ctx, "UPDATE users SET pending_totp=? WHERE id=?", secret, user.ID); err != nil {
			return reply{}, err
		}
		return reply{http.StatusCreated, map[string]string{"secret": base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(secret)}}, nil
	}, true, false)
}

func (s *state) enableTOTP(w http.ResponseWriter, r *http.Request) {
	var input struct{ Code string }
	if !readJSON(w, r, &input) {
		return
	}
	if !s.passwordGate.enter() {
		retryAuthentication(w)
		return
	}
	success := false
	defer func() { s.passwordGate.leave(success) }()
	s.transaction(w, r, func(ctx context.Context, tx *sql.Tx, user account, r *http.Request) (reply, error) {
		var secret []byte
		err := tx.QueryRowContext(ctx, "SELECT pending_totp FROM users WHERE id=? AND totp IS NULL AND pending_totp IS NOT NULL", user.ID).Scan(&secret)
		if errors.Is(err, sql.ErrNoRows) {
			return reply{http.StatusConflict, nil}, nil
		}
		if err != nil {
			return reply{}, err
		}
		step := matchingStep(secret, input.Code, time.Now())
		if step < 0 {
			return reply{http.StatusUnauthorized, nil}, nil
		}
		if _, err := tx.ExecContext(ctx, "UPDATE users SET totp=?,pending_totp=NULL,last_totp_step=? WHERE id=?", secret, step, user.ID); err != nil {
			return reply{}, err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE user_id=? AND digest<>?", user.ID, secretDigest(bearer(r))); err != nil {
			return reply{}, err
		}
		codes := make([]string, 8)
		for i := range codes {
			codes[i] = rand.Text()
			if _, err := tx.ExecContext(ctx, "INSERT INTO recovery_codes VALUES(?,?)", user.ID, secretDigest(codes[i])); err != nil {
				return reply{}, err
			}
		}
		success = true
		return reply{http.StatusCreated, map[string][]string{"recovery_codes": codes}}, audit(ctx, tx, user.ID, "totp.enabled", user.ID)
	}, true, false)
}
