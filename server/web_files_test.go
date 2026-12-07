package main

import (
	"context"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestEmbeddedFileManagerAndResourceAccess(t *testing.T) {
	ctx := context.Background()
	system := t.TempDir()
	s, err := openState(ctx, system)
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	s.storage, err = openFileStorage(t.TempDir(), system)
	if err != nil {
		t.Fatal(err)
	}
	defer s.storage.close()
	if err := s.createAdmin(ctx, "admin", strings.NewReader("administrator-fixture")); err != nil {
		t.Fatal(err)
	}
	h := routes(s)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/files", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "vue.runtime.global.prod.js") ||
		strings.Contains(w.Header().Get("Content-Security-Policy"), "unsafe-eval") {
		t.Fatal("embedded application or strict script policy missing")
	}
	identityRequest(t, h, "GET", "/files/assets/files.js", "", "", 200)
	identityRequest(t, h, "GET", "/files/assets/missing", "", "", 404)
	identityRequest(t, h, "GET", "/api/v1/storage-resources", "", "", 401)
	token := identityJSON[struct{ Token string }](t, identityRequest(t, h, "POST", "/api/v1/auth/login", "",
		`{"username":"admin","password":"administrator-fixture"}`, 201)).Token
	identityRequest(t, h, "PUT", "/api/v1/grants/team", token, `{"user_id":1,"permission":1}`, 204)
	items := identityJSON[[]webResource](t, identityRequest(t, h, "GET", "/api/v1/storage-resources", token, "", 200))
	if len(items) != 2 || items[0] != (webResource{"personal:1", 3}) || items[1] != (webResource{"team", 1}) {
		t.Fatalf("unexpected resource list: %+v", items)
	}
	identityRequest(t, h, "GET", "/api/v1/storage-children/other/", token, "", 403)
	const file = "/api/v1/storage/personal:1/notes.txt"
	put := func(text, name, condition string) indexedRevision {
		t.Helper()
		r := httptest.NewRequest("PUT", file, strings.NewReader(text))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set(name, condition)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 200 && w.Code != 201 {
			t.Fatalf("write file status %d", w.Code)
		}
		return identityJSON[indexedRevision](t, w.Body.Bytes())
	}
	first := put("old", "If-None-Match", "*")
	second := put("new bytes", "If-Match", strconv.Quote(first.Revision))
	type version struct {
		Revision string
		Current  bool
	}
	versions := identityJSON[[]version](t, identityRequest(t, h, "GET", "/api/v1/storage-versions/personal:1/notes.txt", token, "", 200))
	if len(versions) != 2 || versions[0] != (version{second.Revision, true}) || versions[1] != (version{first.Revision, false}) {
		t.Fatalf("unexpected versions: %+v", versions)
	}
	identityRequest(t, h, "GET", "/api/v1/storage-versions/other/notes.txt", token, "", 403)
}
