package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
}
