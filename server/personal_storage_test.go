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

func TestPersonalStorageIsolationAndQuota(t *testing.T) {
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
	admin := identityJSON[struct{ Token string }](t, identityRequest(t, h, "POST", "/api/v1/auth/login", "", `{"username":"admin","password":"administrator-fixture"}`, 201)).Token
	invite := identityJSON[map[string]string](t, identityRequest(t, h, "POST", "/api/v1/auth/invitations", admin, `{"username":"member"}`, 201))["invitation"]
	member := identityJSON[account](t, identityRequest(t, h, "POST", "/api/v1/auth/register", "",
		fmt.Sprintf(`{"invitation":%q,"password":"member-password-fixture"}`, invite), 201))
	token := identityJSON[struct{ Token string }](t, identityRequest(t, h, "POST", "/api/v1/auth/login", "", `{"username":"member","password":"member-password-fixture"}`, 201)).Token
	resource := fmt.Sprintf("personal:%d", member.ID)
	identityRequest(t, h, "PUT", fmt.Sprintf("/api/v1/users/%d/quota", member.ID), admin, `{"quota_bytes":8}`, 204)
	put := func(owner, name, body string, want int) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPut, "/api/v1/storage/"+resource+"/"+name, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+owner)
		r.Header.Set("If-None-Match", "*")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("personal put %s: got %d, want %d", name, w.Code, want)
		}
	}
	put(admin, "denied", "x", 403)
	put(token, "own.txt", "1234", 201)
	root := filepath.Join(data, "users", fmt.Sprint(member.ID))
	if got, err := os.ReadFile(filepath.Join(root, "own.txt")); err != nil || string(got) != "1234" {
		t.Fatal("personal file missing from its ordinary root")
	}
	identityRequest(t, h, "GET", "/api/v1/storage/"+resource+"/own.txt", admin, "", 403)
	identityRequest(t, h, "GET", "/api/v1/storage-children/"+resource+"/", admin, "", 403)
	identityRequest(t, h, "GET", "/api/v1/storage-trash/"+resource, admin, "", 403)
	if err := os.WriteFile(filepath.Join(root, "external.txt"), []byte("5678"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.discoverExternalFiles(ctx, nil); err != nil {
		t.Fatal(err)
	}
	identityRequest(t, h, "GET", "/api/v1/storage/"+resource+"/external.txt", token, "", 200)
	put(token, "quota.txt", "x", 507)
	if err := os.MkdirAll(filepath.Join(data, "shared", "team"), 0700); err != nil {
		t.Fatal(err)
	}
	identityRequest(t, h, "PUT", "/api/v1/grants/team", admin, `{"user_id":1,"permission":3}`, 204)
	identityRequest(t, h, "PUT", "/api/v1/grants/team", admin, fmt.Sprintf(`{"user_id":%d,"permission":2}`, member.ID), 204)
	write := func(url, body string) []byte {
		t.Helper()
		r := httptest.NewRequest(http.MethodPut, url, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+admin)
		r.Header.Set("If-None-Match", "*")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 201 {
			t.Fatalf("fixture %s: status %d", url, w.Code)
		}
		return w.Body.Bytes()
	}
	item := identityJSON[indexedRevision](t, write("/api/v1/storage/team/cross.txt", "x"))
	move := func(url, revision, name string, want int) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, url, strings.NewReader(fmt.Sprintf(
			`{"destination_resource":%q,"destination_path":%q,"destination_absent":true}`, resource, name)))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("If-Match", strconv.Quote(revision))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("cross-resource move: got %d, want %d", w.Code, want)
		}
	}
	const fileMove = "/api/v1/storage-move/team/cross.txt"
	move(fileMove, item.Revision, "cross.txt", 507)
	quotaURL := fmt.Sprintf("/api/v1/users/%d/quota", member.ID)
	identityRequest(t, h, "PUT", quotaURL, admin, `{"quota_bytes":9}`, 204)
	if _, err := s.db.Exec(`CREATE TRIGGER stop_cross_move BEFORE INSERT ON change_log
		WHEN NEW.path='cross.txt' AND NEW.kind='upsert' BEGIN SELECT RAISE(ABORT,'test cross move failure'); END`); err != nil {
		t.Fatal(err)
	}
	move(fileMove, item.Revision, "cross.txt", 503)
	put(token, "reserved.txt", "x", 507)
	if _, err := s.db.Exec("DROP TRIGGER stop_cross_move"); err != nil {
		t.Fatal(err)
	}
	if err := s.recoverMoves(ctx); err != nil {
		t.Fatal(err)
	}
	identityRequest(t, h, "GET", "/api/v1/storage/"+resource+"/cross.txt", token, "", 200)
	var owner int64
	if err := s.db.QueryRow("SELECT owner FROM file_owners WHERE resource=? AND path='cross.txt'", resource).Scan(&owner); err != nil || owner != member.ID {
		t.Fatalf("new personal owner %d, err %v", owner, err)
	}
	write("/api/v1/storage-folders/team/tree", "")
	write("/api/v1/storage/team/tree/nested.txt", "yz")
	tree := identityJSON[map[string]string](t, identityRequest(t, h, "GET", "/api/v1/storage-folders/team/tree", token, "", 200))["revision"]
	const treeMove = "/api/v1/storage-folder-move/team/tree"
	move(treeMove, tree, "new-tree", 507)
	identityRequest(t, h, "PUT", quotaURL, admin, `{"quota_bytes":11}`, 204)
	move(treeMove, tree, "new-tree", 201)
	identityRequest(t, h, "GET", "/api/v1/storage/"+resource+"/new-tree/nested.txt", token, "", 200)
	if err := s.db.QueryRow("SELECT owner FROM file_owners WHERE resource=? AND path='new-tree/nested.txt'", resource).Scan(&owner); err != nil || owner != member.ID {
		t.Fatalf("new personal tree owner %d, err %v", owner, err)
	}
	put(token, "full.txt", "x", 507)
}
