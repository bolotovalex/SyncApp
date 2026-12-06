package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestMoveAcrossSharedFoldersAndRecover(t *testing.T) {
	ctx := context.Background()
	data, system := t.TempDir(), t.TempDir()
	s, err := openState(ctx, system)
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	s.storage, err = openFileStorage(data, system)
	if err != nil {
		t.Fatal(err)
	}
	defer s.storage.close()
	for _, folder := range []string{"team", "archive"} {
		if err := os.MkdirAll(filepath.Join(data, "shared", folder), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.createAdmin(ctx, "admin", strings.NewReader("administrator-fixture")); err != nil {
		t.Fatal(err)
	}
	h := routes(s)
	token := identityJSON[struct{ Token string }](t, identityRequest(t, h, "POST", "/api/v1/auth/login", "", `{"username":"admin","password":"administrator-fixture"}`, 201)).Token
	identityRequest(t, h, "PUT", "/api/v1/grants/team", token, `{"user_id":1,"permission":2}`, 204)
	const sourceURL = "/api/v1/storage/team/file.txt"
	put := httptest.NewRequest(http.MethodPut, sourceURL, strings.NewReader("original file"))
	put.Header.Set("Authorization", "Bearer "+token)
	put.Header.Set("If-None-Match", "*")
	created := httptest.NewRecorder()
	h.ServeHTTP(created, put)
	if created.Code != 201 {
		t.Fatalf("create status %d", created.Code)
	}
	old := identityJSON[indexedRevision](t, created.Body.Bytes())
	move := func(revision, target string, want int) {
		t.Helper()
		body := fmt.Sprintf(`{"destination_resource":"archive","destination_path":%q,"destination_absent":true}`, target)
		r := httptest.NewRequest(http.MethodPost, "/api/v1/storage-move/team/file.txt", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("If-Match", strconv.Quote(revision))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("move %s: got %d, want %d", target, w.Code, want)
		}
	}
	move(old.Revision, "file.txt", 403)
	identityRequest(t, h, "PUT", "/api/v1/grants/archive", token, `{"user_id":1,"permission":2}`, 204)
	move("stale", "file.txt", 409)
	occupied := filepath.Join(data, "shared", "archive", "occupied.txt")
	if err := os.WriteFile(occupied, []byte("external file"), 0600); err != nil {
		t.Fatal(err)
	}
	move(old.Revision, "occupied.txt", 409)
	if body, err := os.ReadFile(occupied); err != nil || string(body) != "external file" {
		t.Fatal("move overwrote destination")
	}

	if _, err := s.db.Exec(`CREATE TRIGGER stop_move_commit BEFORE INSERT ON change_log
		WHEN NEW.resource='archive' BEGIN SELECT RAISE(ABORT,'test move failure'); END`); err != nil {
		t.Fatal(err)
	}
	move(old.Revision, "file.txt", 503)
	const destinationURL = "/api/v1/storage/archive/file.txt"
	identityRequest(t, h, "GET", sourceURL, token, "", 503)
	identityRequest(t, h, "GET", destinationURL, token, "", 503)
	if _, err := s.db.Exec("DROP TRIGGER stop_move_commit"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.recoverMoves(ctx); err != nil {
			t.Fatal(err)
		}
	}
	identityRequest(t, h, "GET", sourceURL, token, "", 404)
	for _, url := range []string{sourceURL + "?revision=" + old.Revision, destinationURL} {
		if got := string(identityRequest(t, h, "GET", url, token, "", 200)); got != "original file" {
			t.Fatal("move did not preserve the working and historical bytes")
		}
	}
	var events int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM change_log").Scan(&events); err != nil || events != 3 {
		t.Fatalf("journal entries %d: %v", events, err)
	}
	var owner int64
	if err := s.db.QueryRow("SELECT owner FROM file_owners WHERE resource='archive' AND path='file.txt'").Scan(&owner); err != nil || owner != 1 {
		t.Fatalf("owner %d: %v", owner, err)
	}
}
