package main

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSyncMetadataIdempotency(t *testing.T) {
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
	if err := s.createAdmin(ctx, "admin", strings.NewReader("administrator-fixture")); err != nil {
		t.Fatal(err)
	}
	h := routes(s)
	token := identityJSON[struct{ Token string }](t, identityRequest(t, h, "POST", "/api/v1/auth/login", "", `{"username":"admin","password":"administrator-fixture"}`, 201)).Token
	for _, resource := range []string{"team", "archive"} {
		if err := os.MkdirAll(filepath.Join(data, "shared", resource), 0700); err != nil {
			t.Fatal(err)
		}
		identityRequest(t, h, "PUT", "/api/v1/grants/"+resource, token, `{"user_id":1,"permission":3}`, 204)
	}
	request := func(method, url, key, revision, body string, want int) []byte {
		t.Helper()
		r := httptest.NewRequest(method, url, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Idempotency-Key", key)
		if revision == "" {
			r.Header.Set("If-None-Match", "*")
		} else {
			r.Header.Set("If-Match", strconv.Quote(revision))
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: %d, want %d", method, url, w.Code, want)
		}
		return w.Body.Bytes()
	}
	const key = "1234567890abcdef1234567890abcdef"
	const source = "/api/v1/storage-folders/team/folder"
	const move = "/api/v1/storage-folder-move/team/folder"
	const dest = "/api/v1/storage-folders/archive/folder"
	created := identityJSON[map[string]string](t, request("PUT", source, key, "", "", 201))
	if replay := identityJSON[map[string]string](t, request("PUT", source, key, "", "", 201)); replay["revision"] != created["revision"] {
		t.Fatal("folder creation replay returned a different revision")
	}
	request("PUT", source+"-other", key, "", "", 409)
	const body = `{"destination_resource":"archive","destination_path":"folder","destination_absent":true}`
	if _, err := s.db.Exec(`CREATE TRIGGER stop_meta_commit BEFORE INSERT ON change_log
		WHEN NEW.resource='archive' BEGIN SELECT RAISE(ABORT,'test metadata journal failure'); END`); err != nil {
		t.Fatal(err)
	}
	request("POST", move, key, created["revision"], body, 503)
	request("POST", move, key, created["revision"], body, 503)
	if _, err := s.db.Exec("DROP TRIGGER stop_meta_commit"); err != nil {
		t.Fatal(err)
	}
	if err := s.recoverTreeMoves(ctx); err != nil {
		t.Fatal(err)
	}
	const reordered = `{ "destination_path":"folder", "destination_absent":true, "destination_resource":"archive" }`
	moved := identityJSON[map[string]string](t, request("POST", move, key, created["revision"], reordered, 201))
	if moved["revision"] == "" || moved["revision"] == created["revision"] {
		t.Fatal("move recovery did not save its outcome")
	}
	identityRequest(t, h, "PUT", "/api/v1/grants/archive", token, `{"user_id":1,"permission":1}`, 204)
	request("POST", move, key, created["revision"], body, 403)
	identityRequest(t, h, "PUT", "/api/v1/grants/archive", token, `{"user_id":1,"permission":3}`, 204)
	request("DELETE", dest+"?recursive=true", key, moved["revision"], "", 204)
	request("DELETE", dest+"?recursive=true", key, moved["revision"], "", 204)
	request("DELETE", dest, key, moved["revision"], "", 409)
	var events int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM change_log").Scan(&events); err != nil || events != 4 {
		t.Fatalf("replayed mutations changed the journal: %d, %v", events, err)
	}
	identityRequest(t, h, "PUT", "/api/v1/sync/policy", token, `{"retention_days":1}`, 204)
	if _, err := s.db.Exec("UPDATE sync_mutations SET committed_at=? WHERE operation='delete-folder'",
		time.Now().Add(-48*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	request("DELETE", dest+"?recursive=true", key, moved["revision"], "", 410)
	if err := s.cleanSyncJournal(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	request("DELETE", dest+"?recursive=true", key, moved["revision"], "", 409)
}
