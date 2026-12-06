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
	restored := identityJSON[map[string]string](t, identityRequest(t, h, "GET", base+"parent/child", token, "", 200))["revision"]
	remove("parent/child", restored, 204)
	manualURL := "/api/v1/storage-trash/team/" + restored
	identityRequest(t, h, "DELETE", manualURL, token, "", 403)
	identityRequest(t, h, "PUT", "/api/v1/grants/team", token, `{"user_id":1,"permission":3}`, 204)
	identityRequest(t, h, "DELETE", manualURL, token, "", 204)
	identityRequest(t, h, "DELETE", manualURL, token, "", 404)
	if err := s.cleanHistory(ctx, time.Now().Add(31*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	restore(404)
	create("pages", 201)
	if _, err := s.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i<100)
		INSERT INTO folder_revisions SELECT 'team',printf('pages/paged-%03d',i),printf('test-%03d',i) FROM n`); err != nil {
		t.Fatal(err)
	}
	const listing = "/api/v1/storage-children/team/pages"
	page := identityJSON[folderPage](t, identityRequest(t, h, "GET", listing, token, "", 200))
	if len(page.Entries) != 100 || page.Next != "paged-099" || !page.Entries[0].Directory {
		t.Fatal("folder listing did not paginate immediate children")
	}
	next := func(want int) []byte {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, listing+"?after="+page.Next, nil)
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("If-Match", strconv.Quote(page.Revision))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("folder page status %d, want %d", w.Code, want)
		}
		return w.Body.Bytes()
	}
	secondPage := identityJSON[folderPage](t, next(200))
	if len(secondPage.Entries) != 1 || secondPage.Entries[0].Name != "paged-100" || secondPage.Next != "" {
		t.Fatal("wrong last page")
	}
	create("pages/new", 201)
	next(409)

	staleTree := create("tree", 201)
	create("tree/nested", 201)
	create("tree/empty", 201)
	fileRequest := httptest.NewRequest(http.MethodPut, "/api/v1/storage/team/tree/nested/file.txt", strings.NewReader("retained subtree bytes"))
	fileRequest.Header.Set("Authorization", "Bearer "+token)
	fileRequest.Header.Set("If-None-Match", "*")
	fileResponse := httptest.NewRecorder()
	h.ServeHTTP(fileResponse, fileRequest)
	if fileResponse.Code != 201 {
		t.Fatalf("tree file setup status %d", fileResponse.Code)
	}
	fileRevision := identityJSON[indexedRevision](t, fileResponse.Body.Bytes()).Revision
	treeRevision := identityJSON[map[string]string](t, identityRequest(t, h, "GET", base+"tree", token, "", 200))["revision"]
	recursiveDelete := func(revision string, want int) {
		t.Helper()
		r := httptest.NewRequest(http.MethodDelete, base+"tree?recursive=true", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("If-Match", strconv.Quote(revision))
		response := httptest.NewRecorder()
		h.ServeHTTP(response, r)
		if response.Code != want {
			t.Fatalf("recursive delete: got %d, want %d", response.Code, want)
		}
	}
	recursiveDelete(staleTree, 409)
	external := filepath.Join(root, "tree", "external.txt")
	if err := os.WriteFile(external, []byte("unindexed"), 0600); err != nil {
		t.Fatal(err)
	}
	recursiveDelete(treeRevision, 409)
	if err := os.Remove(external); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TRIGGER stop_recursive_commit BEFORE INSERT ON change_log
		WHEN NEW.kind='delete' BEGIN SELECT RAISE(ABORT,'test recursive failure'); END`); err != nil {
		t.Fatal(err)
	}
	recursiveDelete(treeRevision, 503)
	identityRequest(t, h, "GET", "/api/v1/storage/team/tree/nested/file.txt", token, "", 503)
	if _, err := s.db.Exec("DROP TRIGGER stop_recursive_commit"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.recoverFolders(ctx); err != nil {
			t.Fatal(err)
		}
	}
	identityRequest(t, h, "GET", base+"tree", token, "", 404)
	if err := s.cleanStagedTrees(ctx); err != nil {
		t.Fatal(err)
	}
	var pending int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM staged_tree_cleanup").Scan(&pending); err != nil || pending != 0 {
		t.Fatal("verified staged tree was not cleaned")
	}
	if got := string(identityRequest(t, h, "GET", "/api/v1/storage/team/tree/nested/file.txt?revision="+fileRevision, token, "", 200)); got != "retained subtree bytes" {
		t.Fatal("recursive delete did not preserve the retained file")
	}
	restoreTree := func(want int) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/api/v1/storage-folder-restore/team/restored",
			strings.NewReader(fmt.Sprintf(`{"source_path":"tree","revision":%q}`, treeRevision)))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("If-None-Match", "*")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("tree restore: got %d, want %d", w.Code, want)
		}
	}
	identityRequest(t, h, "PUT", "/api/v1/users/1/quota", token, `{"quota_bytes":0}`, 204)
	restoreTree(507)
	identityRequest(t, h, "PUT", "/api/v1/users/1/quota", token, `{"quota_bytes":null}`, 204)
	if _, err := s.db.Exec(`CREATE TRIGGER stop_restore_commit BEFORE INSERT ON change_log
		WHEN NEW.path='restored/nested/file.txt' BEGIN SELECT RAISE(ABORT,'test restore failure'); END`); err != nil {
		t.Fatal(err)
	}
	restoreTree(503)
	identityRequest(t, h, "GET", base+"restored", token, "", 503)
	if _, err := s.db.Exec("DROP TRIGGER stop_restore_commit"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.recoverFolders(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if got := string(identityRequest(t, h, "GET", "/api/v1/storage/team/restored/nested/file.txt", token, "", 200)); got != "retained subtree bytes" {
		t.Fatal("aggregate restore did not recover file bytes")
	}
	identityRequest(t, h, "GET", base+"restored/empty", token, "", 200)
	restoreTree(409)

	archivePath := filepath.Join(data, "shared", "archive")
	if err := os.MkdirAll(filepath.Join(archivePath, "taken"), 0700); err != nil {
		t.Fatal(err)
	}
	restoredTree := identityJSON[map[string]string](t, identityRequest(t, h, "GET", base+"restored", token, "", 200))["revision"]
	moveTree := func(revision, target string, want int) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/api/v1/storage-folder-move/team/restored",
			strings.NewReader(fmt.Sprintf(`{"destination_resource":"archive","destination_path":%q,"destination_absent":true}`, target)))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("If-Match", strconv.Quote(revision))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("tree move to %s: got %d, want %d", target, w.Code, want)
		}
	}
	moveTree(restoredTree, "moved", 403)
	identityRequest(t, h, "PUT", "/api/v1/grants/archive", token, `{"user_id":1,"permission":2}`, 204)
	moveTree(treeRevision, "moved", 409)
	moveTree(restoredTree, "taken", 409)
	if _, err := s.db.Exec(`CREATE TRIGGER stop_tree_move BEFORE INSERT ON change_log
		WHEN NEW.resource='archive' BEGIN SELECT RAISE(ABORT,'test tree move failure'); END`); err != nil {
		t.Fatal(err)
	}
	moveTree(restoredTree, "moved", 503)
	identityRequest(t, h, "GET", base+"restored", token, "", 503)
	identityRequest(t, h, "GET", "/api/v1/storage-folders/archive/moved", token, "", 503)
	if _, err := s.db.Exec("DROP TRIGGER stop_tree_move"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.recoverTreeMoves(ctx); err != nil {
			t.Fatal(err)
		}
	}
	identityRequest(t, h, "GET", base+"restored", token, "", 404)
	identityRequest(t, h, "GET", "/api/v1/storage-folders/archive/moved/empty", token, "", 200)
	if got := string(identityRequest(t, h, "GET", "/api/v1/storage/archive/moved/nested/file.txt", token, "", 200)); got != "retained subtree bytes" {
		t.Fatal("moved tree did not preserve file contents")
	}
	var moveEvents int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM change_log WHERE resource='archive' AND path='moved'").Scan(&moveEvents); err != nil || moveEvents != 1 {
		t.Fatalf("moved folder events %d, err %v", moveEvents, err)
	}
}
