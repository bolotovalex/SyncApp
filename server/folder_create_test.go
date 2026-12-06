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

func TestFolderCreationRecoveryAndAncestorRevision(t *testing.T) {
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
	root := filepath.Join(data, "shared", "team")
	if err := os.MkdirAll(filepath.Join(root, "existing"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.createAdmin(ctx, "admin", strings.NewReader("administrator-fixture")); err != nil {
		t.Fatal(err)
	}
	h := routes(s)
	token := identityJSON[struct{ Token string }](t, identityRequest(t, h, "POST", "/api/v1/auth/login", "", `{"username":"admin","password":"administrator-fixture"}`, 201)).Token
	identityRequest(t, h, "PUT", "/api/v1/grants/team", token, `{"user_id":1,"permission":2}`, 204)
	const base = "/api/v1/storage-folders/team/"
	create := func(name string, want int) string {
		t.Helper()
		r := httptest.NewRequest(http.MethodPut, base+name, nil)
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("If-None-Match", "*")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("mkdir %s: got %d, want %d", name, w.Code, want)
		}
		if want != 201 {
			return ""
		}
		return identityJSON[map[string]string](t, w.Body.Bytes())["revision"]
	}
	create("existing", 409)
	create("missing/nested", 404)
	initial := create("parent", 201)
	create("parent", 409)
	if _, err := s.db.Exec(`CREATE TRIGGER stop_folder_commit BEFORE INSERT ON change_log
		WHEN NEW.is_directory=1 BEGIN SELECT RAISE(ABORT,'test folder failure'); END`); err != nil {
		t.Fatal(err)
	}
	create("parent/child", 503)
	identityRequest(t, h, "GET", base+"parent/child", token, "", 503)
	if _, err := s.db.Exec("DROP TRIGGER stop_folder_commit"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.recoverFolders(ctx); err != nil {
			t.Fatal(err)
		}
	}
	identityRequest(t, h, "GET", base+"parent/child", token, "", 200)
	changed := identityJSON[map[string]string](t, identityRequest(t, h, "GET", base+"parent", token, "", 200))["revision"]
	if changed == initial {
		t.Fatal("ancestor revision did not change")
	}
	put := httptest.NewRequest(http.MethodPut, "/api/v1/storage/team/parent/child", strings.NewReader("cannot replace directory"))
	put.Header.Set("Authorization", "Bearer "+token)
	put.Header.Set("If-None-Match", "*")
	response := httptest.NewRecorder()
	h.ServeHTTP(response, put)
	if response.Code != 409 {
		t.Fatalf("file collision status %d", response.Code)
	}
	var events int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM change_log WHERE is_directory=1").Scan(&events); err != nil || events != 2 {
		t.Fatalf("directory events %d: %v", events, err)
	}
	remove := func(name, revision string, want int) {
		t.Helper()
		r := httptest.NewRequest(http.MethodDelete, base+name, nil)
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("If-Match", strconv.Quote(revision))
		response := httptest.NewRecorder()
		h.ServeHTTP(response, r)
		if response.Code != want {
			t.Fatalf("folder delete %s: got %d, want %d", name, response.Code, want)
		}
	}
	remove("parent", initial, 409)
	remove("parent", changed, 409)
	child := identityJSON[map[string]string](t, identityRequest(t, h, "GET", base+"parent/child", token, "", 200))["revision"]
	if _, err := s.db.Exec(`CREATE TRIGGER stop_folder_delete BEFORE INSERT ON change_log
		WHEN NEW.is_directory=1 AND NEW.kind='delete' BEGIN SELECT RAISE(ABORT,'test folder delete failure'); END`); err != nil {
		t.Fatal(err)
	}
	remove("parent/child", child, 503)
	identityRequest(t, h, "GET", base+"parent/child", token, "", 503)
	if _, err := s.db.Exec("DROP TRIGGER stop_folder_delete"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.recoverFolders(ctx); err != nil {
			t.Fatal(err)
		}
	}
	identityRequest(t, h, "GET", base+"parent/child", token, "", 404)
	if body := string(identityRequest(t, h, "GET", "/api/v1/storage-trash/team", token, "", 200)); !strings.Contains(body, `"is_directory":true`) || !strings.Contains(body, child) {
		t.Fatal("folder did not appear in trash")
	}
	restore := func(want int) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/api/v1/storage-folder-restore/team/parent/child",
			strings.NewReader(fmt.Sprintf(`{"source_path":"parent/child","revision":%q}`, child)))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("If-None-Match", "*")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("folder restore status %d, want %d", w.Code, want)
		}
	}
	restore(201)
	restore(409)
	if err := s.cleanHistory(ctx, time.Now().Add(31*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	restore(404)
}
