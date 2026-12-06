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
	"time"
)

func TestIndexRetainsExternalContent(t *testing.T) {
	ctx := context.Background()
	data, system := t.TempDir(), t.TempDir()
	s, err := openState(ctx, system)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		s.db.Close()
		if s.storage != nil {
			s.storage.close()
		}
	}()
	s.storage, err = openFileStorage(data, system)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.createAdmin(ctx, "admin", strings.NewReader("administrator-fixture")); err != nil {
		t.Fatal(err)
	}
	h := routes(s)
	token := identityJSON[struct{ Token string }](t, identityRequest(t, h, "POST", "/api/v1/auth/login", "", `{"username":"admin","password":"administrator-fixture"}`, 201)).Token
	identityRequest(t, h, "PUT", "/api/v1/grants/team", token, `{"user_id":1,"permission":3}`, 204)
	const url = "/api/v1/storage/team/folder/notes.txt"
	const original = "first revision"
	const updated = "external edit"
	folder := filepath.Join(data, "shared", "team", "folder")
	if err := os.MkdirAll(folder, 0700); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(folder, "notes.txt")
	if err := os.WriteFile(name, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	post := func(target, header, value string, want int) indexedRevision {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, target, nil)
		r.Header.Set("Authorization", "Bearer "+token)
		if header != "" {
			r.Header.Set(header, value)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("index %s: got %d, want %d", target, w.Code, want)
		}
		if want == 201 {
			return identityJSON[indexedRevision](t, w.Body.Bytes())
		}
		return indexedRevision{}
	}
	identityRequest(t, h, "GET", url, "", "", 401)
	post(url, "", "", 428)
	first := post(url, "If-None-Match", "*", 201)
	var ancestorBefore string
	if err := s.db.QueryRow("SELECT revision FROM folder_revisions WHERE resource='team' AND path='folder'").Scan(&ancestorBefore); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(updated), 0600); err != nil {
		t.Fatal(err)
	}
	if got := string(identityRequest(t, h, "GET", url, token, "", 200)); got != original {
		t.Fatal("external overwrite changed advertised bytes")
	}
	post(url, "If-None-Match", "*", 409)
	second := post(url, "If-Match", strconv.Quote(first.Revision), 201)
	if first.Digest == second.Digest || first.Revision == second.Revision {
		t.Fatal("revision did not change")
	}
	if got := string(identityRequest(t, h, "GET", url+"?revision="+first.Revision, token, "", 200)); got != original {
		t.Fatal("the previously indexed bytes were not retained")
	}
	identityRequest(t, h, "GET", "/api/v1/storage/team/other.txt?revision="+first.Revision, token, "", 404)
	var ancestorAfter string
	if err := s.db.QueryRow("SELECT revision FROM folder_revisions WHERE resource='team' AND path='folder'").Scan(&ancestorAfter); err != nil {
		t.Fatal(err)
	}
	if ancestorBefore == ancestorAfter {
		t.Fatal("ancestor revision did not change")
	}
	post(url, "If-Match", strconv.Quote(first.Revision), 409)
	if _, err := s.db.Exec(`CREATE TRIGGER reject_storage_publication BEFORE INSERT ON change_log
		BEGIN SELECT RAISE(ABORT, 'test journal failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte("failed publication"), 0600); err != nil {
		t.Fatal(err)
	}
	post(url, "If-Match", strconv.Quote(second.Revision), 503)
	if got := string(identityRequest(t, h, "GET", url, token, "", 200)); got != updated {
		t.Fatal("failed journal commit replaced the advertised bytes")
	}
	if _, err := s.db.Exec("DROP TRIGGER reject_storage_publication"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(name); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(system, "server.sqlite"), name); err != nil {
		t.Fatal(err)
	}
	post(url, "If-Match", strconv.Quote(second.Revision), 400)
	post("/api/v1/storage/team/%2e%2e/folder/notes.txt", "If-None-Match", "*", 400)
	identityRequest(t, h, "GET", "/api/v1/storage/other/folder/notes.txt", token, "", 403)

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
	h = routes(s)
	if got := string(identityRequest(t, h, "GET", url, token, "", 200)); got != updated {
		t.Fatal("retained revision did not survive restart")
	}
	var entries int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM change_log").Scan(&entries); err != nil || entries != 2 {
		t.Fatalf("journal count %d, err %v", entries, err)
	}
	restore := func(want int) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/api/v1/storage-restore/team/folder/recovered.txt",
			strings.NewReader(fmt.Sprintf(`{"source_path":"folder/notes.txt","revision":%q}`, first.Revision)))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("If-None-Match", "*")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("restore: got %d, want %d", w.Code, want)
		}
	}
	restore(http.StatusCreated)
	restore(http.StatusConflict)
	if got := string(identityRequest(t, h, "GET", "/api/v1/storage/team/folder/recovered.txt", token, "", 200)); got != original {
		t.Fatal("restored bytes do not match the retained version")
	}
	policy := identityJSON[historyPolicy](t, identityRequest(t, h, "GET", "/api/v1/storage-policy/history", token, "", 200))
	if policy.AgeDays != 30 || policy.Count != 20 {
		t.Fatal("wrong history retention defaults")
	}
	if err := s.cleanHistory(ctx, time.Now().Add(29*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	identityRequest(t, h, "GET", url+"?revision="+first.Revision, token, "", 200)
	if err := s.cleanHistory(ctx, time.Now().Add(31*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	identityRequest(t, h, "GET", url+"?revision="+first.Revision, token, "", 404)
	if _, err := os.Stat(filepath.Join(system, "retained", first.Revision)); !os.IsNotExist(err) {
		t.Fatal("old private copy was not removed")
	}
	if err := os.Remove(name); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(updated), 0600); err != nil {
		t.Fatal(err)
	}
	third := post(url, "If-Match", strconv.Quote(second.Revision), 201)
	identityRequest(t, h, "PUT", "/api/v1/storage-policy/history", token, `{"max_age_days":30,"max_previous_versions":0}`, 204)
	if err := s.cleanHistory(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	identityRequest(t, h, "GET", url+"?revision="+second.Revision, token, "", 404)
	const recoveredURL = "/api/v1/storage/team/folder/recovered.txt"
	recovered, err := currentRevision(ctx, s.db, "team", "folder/recovered.txt")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(folder, "recovered.txt")); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.reconcileExternalChanges(ctx); err != nil {
			t.Fatal(err)
		}
	}
	identityRequest(t, h, "GET", recoveredURL, token, "", 404)
	if !strings.Contains(string(identityRequest(t, h, "GET", "/api/v1/storage-trash/team", token, "", 200)), recovered.Revision) {
		t.Fatal("external deletion did not appear in trash")
	}
	identityRequest(t, h, "GET", "/api/v1/storage-trash/other", token, "", 403)
	var deletes int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM change_log WHERE kind='delete' AND actor IS NULL").Scan(&deletes); err != nil || deletes != 1 {
		t.Fatalf("delete events %d, err %v", deletes, err)
	}
	if err := s.cleanHistory(ctx, time.Now().Add(29*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := string(identityRequest(t, h, "GET", recoveredURL+"?revision="+recovered.Revision, token, "", 200)); got != original {
		t.Fatal("history cleanup removed content referenced by trash")
	}
	identityRequest(t, h, "PUT", "/api/v1/storage-policy/trash", token, `{"max_age_days":null}`, 204)
	if err := s.cleanHistory(ctx, time.Now().Add(31*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	identityRequest(t, h, "GET", recoveredURL+"?revision="+recovered.Revision, token, "", 200)
	identityRequest(t, h, "PUT", "/api/v1/storage-policy/trash", token, `{"max_age_days":30}`, 204)
	if err := s.cleanHistory(ctx, time.Now().Add(31*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	identityRequest(t, h, "GET", recoveredURL+"?revision="+recovered.Revision, token, "", 404)
	const external = "external replacement"
	if err := os.WriteFile(name, []byte(external), 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.reconcileExternalChanges(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if got := string(identityRequest(t, h, "GET", url, token, "", 200)); got != external {
		t.Fatal("periodic reconciliation did not index an external overwrite")
	}
	latest, err := currentRevision(ctx, s.db, "team", "folder/notes.txt")
	if err != nil || latest.Revision == third.Revision {
		t.Fatal("external overwrite did not create a revision")
	}
	var overwrites int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM change_log WHERE kind='upsert' AND actor IS NULL").Scan(&overwrites); err != nil || overwrites != 1 {
		t.Fatalf("external overwrite events %d, err %v", overwrites, err)
	}
	if err := os.WriteFile(filepath.Join(system, "retained", latest.Revision), []byte(strings.Repeat("x", len(external))), 0600); err != nil {
		t.Fatal(err)
	}
	identityRequest(t, h, "GET", url, token, "", 503)
}
