package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestCreateQuotaAndRecovery(t *testing.T) {
	ctx := context.Background()
	data, system := t.TempDir(), t.TempDir()
	s, err := openState(ctx, system)
	if err != nil {
		t.Fatal(err)
	}
	storage, err := openFileStorage(data, system)
	if err != nil {
		s.db.Close()
		t.Fatal(err)
	}
	s.storage = storage
	defer func() { s.db.Close(); s.storage.close() }()
	if err := s.createAdmin(ctx, "admin", strings.NewReader("administrator-fixture")); err != nil {
		t.Fatal(err)
	}
	h := routes(s)
	token := identityJSON[struct{ Token string }](t, identityRequest(t, h, "POST", "/api/v1/auth/login", "", `{"username":"admin","password":"administrator-fixture"}`, 201)).Token
	identityRequest(t, h, "PUT", "/api/v1/grants/team", token, `{"user_id":1,"permission":3}`, 204)
	identityRequest(t, h, "PUT", "/api/v1/users/1/quota", token, `{"quota_bytes":8}`, 204)
	dir := filepath.Join(data, "shared", "team")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}

	put := func(name, body string, want int) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPut, "/api/v1/storage/team/"+name, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("If-None-Match", "*")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("PUT %s: got %d, want %d", name, w.Code, want)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "external"), []byte("existing"), 0600); err != nil {
		t.Fatal(err)
	}
	put("external", "mine", 409)
	if bytes, err := os.ReadFile(filepath.Join(dir, "external")); err != nil || string(bytes) != "existing" {
		t.Fatal("existing file was modified")
	}
	put("one", "1234", 201)
	put("too-big", "12345", 507)
	put("one", "same", 409)

	if _, err := s.db.Exec(`CREATE TRIGGER reject_create_commit BEFORE INSERT ON change_log
		BEGIN SELECT RAISE(ABORT, 'test journal failure'); END`); err != nil {
		t.Fatal(err)
	}
	put("two", "5678", 503)
	identityRequest(t, h, "GET", "/api/v1/storage/team/two", token, "", 503)
	put("reserved-quota", "x", 507)
	if _, err := s.db.Exec("DROP TRIGGER reject_create_commit"); err != nil {
		t.Fatal(err)
	}
	s.storage.close()
	if err := s.db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openState(ctx, system)
	if err != nil {
		t.Fatal(err)
	}
	s = reopened
	s.storage, err = openFileStorage(data, system)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.recoverCreates(ctx); err != nil {
			t.Fatal(err)
		}
	}
	h = routes(s)
	if got := string(identityRequest(t, h, "GET", "/api/v1/storage/team/two", token, "", 200)); got != "5678" {
		t.Fatal("recovery did not publish the exact staged bytes")
	}
	put("over-quota", "x", 507)
	stage := func(name string) preparedCreate {
		t.Helper()
		op := preparedCreate{resource: "team", relative: name, indexedRevision: indexedRevision{Revision: "test-" + name}}
		if err := s.storage.stageCreation(ctx, &op, strings.NewReader("")); err != nil {
			t.Fatal(err)
		}
		if status, err := s.prepareCreate(ctx, token, &op, true); status != http.StatusOK || err != nil {
			t.Fatalf("prepare %s failed: %d %v", name, status, err)
		}
		return op
	}
	beforeRename := stage("before-rename")
	ambiguous := stage("ambiguous")
	if err := os.Remove(filepath.Join(data, stagingDirectory, ambiguous.Revision)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ambiguous.relative), []byte("external edit"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.recoverCreates(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(system, "retained", beforeRename.Revision)); !os.IsNotExist(err) {
		t.Fatal("aborted operation still has a private copy")
	}
	if _, err := os.Stat(filepath.Join(system, "retained", ambiguous.Revision)); err != nil {
		t.Fatal("ambiguous operation lost its retained copy")
	}
	if bytes, err := os.ReadFile(filepath.Join(dir, ambiguous.relative)); err != nil || string(bytes) != "external edit" {
		t.Fatal("recovery modified external bytes")
	}
	put("ambiguous", "", 409)
	identityRequest(t, h, "GET", "/api/v1/storage/team/one", token, "", 200)
	var events int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM change_log").Scan(&events); err != nil || events != 2 {
		t.Fatalf("journal entries %d: %v", events, err)
	}
	item, err := currentRevision(ctx, s.db, "team", "one")
	if err != nil {
		t.Fatal(err)
	}
	remove := func(expect string, want int) {
		t.Helper()
		r := httptest.NewRequest(http.MethodDelete, "/api/v1/storage/team/one", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("If-Match", expect)
		response := httptest.NewRecorder()
		h.ServeHTTP(response, r)
		if response.Code != want {
			t.Fatalf("delete status %d, want %d", response.Code, want)
		}
	}
	remove(`"stale"`, 409)
	if _, err := s.db.Exec(`CREATE TRIGGER stop_delete_commit BEFORE INSERT ON change_log
		WHEN NEW.kind='delete' BEGIN SELECT RAISE(ABORT,'test delete failure'); END`); err != nil {
		t.Fatal(err)
	}
	remove(strconv.Quote(item.Revision), 503)
	identityRequest(t, h, "GET", "/api/v1/storage/team/one", token, "", 503)
	if _, err := s.db.Exec("DROP TRIGGER stop_delete_commit"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.recoverDeletes(ctx); err != nil {
			t.Fatal(err)
		}
	}
	identityRequest(t, h, "GET", "/api/v1/storage/team/one", token, "", 404)
	var staged string
	if err := s.db.QueryRow("SELECT staged FROM storage_trash WHERE revision=?", item.Revision).Scan(&staged); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(data, stagingDirectory, staged)); err != nil || string(got) != "1234" {
		t.Fatal("deleted working content was not preserved")
	}
	put("freed-quota", "x", 201)
	if err := s.cleanHistory(ctx, time.Now().Add(31*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(data, stagingDirectory, staged)); !os.IsNotExist(err) {
		t.Fatal("expired trash staging was not removed")
	}
	old, err := currentRevision(ctx, s.db, "team", "two")
	if err != nil {
		t.Fatal(err)
	}
	replace := func(revision, body string, want int) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPut, "/api/v1/storage/team/two", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("If-Match", strconv.Quote(revision))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("replace status %d, want %d", w.Code, want)
		}
	}
	replace("old", "new", 409)
	replace(old.Revision, "12345678", 507)
	if _, err := s.db.Exec(`CREATE TRIGGER stop_replace_commit BEFORE INSERT ON change_log
		BEGIN SELECT RAISE(ABORT,'test replace failure'); END`); err != nil {
		t.Fatal(err)
	}
	replace(old.Revision, "123456", 503)
	identityRequest(t, h, "GET", "/api/v1/storage/team/two", token, "", 503)
	if _, err := s.db.Exec("DROP TRIGGER stop_replace_commit"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.recoverReplacements(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if got := string(identityRequest(t, h, "GET", "/api/v1/storage/team/two", token, "", 200)); got != "123456" {
		t.Fatal("replacement bytes did not survive recovery")
	}
	if got := string(identityRequest(t, h, "GET", "/api/v1/storage/team/two?revision="+old.Revision, token, "", 200)); got != "5678" {
		t.Fatal("replacement lost old revision")
	}
	latest, err := currentRevision(ctx, s.db, "team", "two")
	if err != nil {
		t.Fatal(err)
	}
	replace(old.Revision, "stale", 409)
	replace(latest.Revision, "latest", 200)
	latest, err = currentRevision(ctx, s.db, "team", "two")
	if err != nil {
		t.Fatal(err)
	}
	working := filepath.Join(dir, "two")
	if err := os.WriteFile(working, []byte("external edit"), 0600); err != nil {
		t.Fatal(err)
	}
	replace(latest.Revision, "client", 409)
	if got, err := os.ReadFile(working); err != nil || string(got) != "external edit" {
		t.Fatal("replacement overwrote an external change")
	}
}
