package main

import (
	"context"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestPublicLinksRequirePasswordAndStopAfterRevisionChangeOrRevocation(t *testing.T) {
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
	token := identityJSON[struct{ Token string }](t, identityRequest(t, h, "POST", "/api/v1/auth/login", "",
		`{"username":"admin","password":"administrator-fixture"}`, 201)).Token
	send := func(method, url, body, header, value string, want int) []byte {
		t.Helper()
		r := httptest.NewRequest(method, url, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set(header, value)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s returned %d, want %d", method, url, w.Code, want)
		}
		return w.Body.Bytes()
	}
	const file = "/api/v1/storage/personal:1/notes.txt"
	const share = "/api/v1/storage-links/personal:1/notes.txt"
	first := identityJSON[indexedRevision](t, send("PUT", file, "shared bytes", "If-None-Match", "*", 201))
	publish := func(revision, body string) map[string]string {
		t.Helper()
		return identityJSON[map[string]string](t, send("POST", share, body, "If-Match", strconv.Quote(revision), 201))
	}
	locked := publish(first.Revision, `{"password":"fixture-password","expiry_days":1}`)
	downloadPath := func(link map[string]string) string {
		return "/api/v1/public-links/download/" + strings.TrimPrefix(link["url"], "/share/")
	}
	endpoint := downloadPath(locked)
	identityRequest(t, h, "GET", endpoint, "", "", 401)
	if got := identityRequest(t, h, "POST", endpoint, "", `{"password":"fixture-password"}`, 200); string(got) != "shared bytes" {
		t.Fatalf("unexpected public bytes %q", got)
	}
	identityRequest(t, h, "POST", endpoint, "", `{"password":"wrong-fixture-password"}`, 401)
	identityRequest(t, h, "POST", endpoint, "", `{"password":"fixture-password"}`, 429)
	s.linkPasswordGate.retry = time.Time{}
	items := identityJSON[[]publicLink](t, identityRequest(t, h, "GET", "/api/v1/storage-links", token, "", 200))
	if len(items) != 1 || items[0].ID != locked["id"] || !items[0].Protected || items[0].Expires == nil {
		t.Fatalf("unexpected public link listing: %+v", items)
	}
	second := identityJSON[indexedRevision](t, send("PUT", file, "updated bytes", "If-Match", strconv.Quote(first.Revision), 200))
	identityRequest(t, h, "POST", endpoint, "", `{"password":"fixture-password"}`, 404)
	unprotected := publish(second.Revision, `{}`)
	identityRequest(t, h, "GET", downloadPath(unprotected), "", "", 200)
	identityRequest(t, h, "DELETE", "/api/v1/storage-links/"+unprotected["id"], token, "", 204)
	identityRequest(t, h, "GET", downloadPath(unprotected), "", "", 404)
	if _, err := s.db.Exec("UPDATE public_links SET expires=0 WHERE id=?", locked["id"]); err != nil {
		t.Fatal(err)
	}
	identityRequest(t, h, "GET", endpoint, "", "", 404)
}
