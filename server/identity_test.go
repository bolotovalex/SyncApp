package main

import (
	"context"
	"database/sql"
	"encoding/base32"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func identityRequest(t *testing.T, handler http.Handler, method, path, token, body string, want int) []byte {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != want {
		t.Fatalf("%s %s: got status %d, want %d", method, path, response.Code, want)
	}
	return response.Body.Bytes()
}

func identityJSON[T any](t *testing.T, body []byte) T {
	t.Helper()
	var item T
	if err := json.Unmarshal(body, &item); err != nil {
		t.Fatal(err)
	}
	return item
}

func TestIdentityLifecycle(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s, err := openState(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.db.Close() }()
	if err := s.createAdmin(ctx, "admin", strings.NewReader("administrator-fixture")); err != nil {
		t.Fatal(err)
	}
	h := routes(s)
	admin := identityJSON[struct{ Token string }](t, identityRequest(t, h, "POST", "/api/v1/auth/login", "", `{"username":"admin","password":"administrator-fixture"}`, 201)).Token
	invite := identityJSON[map[string]string](t, identityRequest(t, h, "POST", "/api/v1/auth/invitations", admin, `{"username":"member"}`, 201))["invitation"]
	register := fmt.Sprintf(`{"invitation":%q,"password":"member-password-fixture"}`, invite)
	member := identityJSON[account](t, identityRequest(t, h, "POST", "/api/v1/auth/register", "", register, 201))
	identityRequest(t, h, "POST", "/api/v1/auth/register", "", register, 401)
	login := `{"username":"member","password":"member-password-fixture","device":"test PC"}`
	session := identityJSON[map[string]json.RawMessage](t, identityRequest(t, h, "POST", "/api/v1/auth/login", "", login, 201))
	token := identityJSON[string](t, session["token"])
	device := identityJSON[string](t, session["id"])
	identityRequest(t, h, "POST", "/api/v1/groups", token, `{"name":"family"}`, 403)
	identityRequest(t, h, "GET", "/api/v1/grants/family", token, "", 403)
	group := identityJSON[struct{ ID int64 }](t, identityRequest(t, h, "POST", "/api/v1/groups", admin, `{"name":"family"}`, 201))
	membership := fmt.Sprintf("/api/v1/groups/%d/members/%d", group.ID, member.ID)
	identityRequest(t, h, "PUT", membership, admin, "", 204)
	identityRequest(t, h, "PUT", "/api/v1/grants/family", admin, fmt.Sprintf(`{"group_id":%d,"permission":2}`, group.ID), 204)
	granted := identityJSON[map[string]int](t, identityRequest(t, h, "GET", "/api/v1/grants/family", token, "", 200))
	if granted["permission"] != 2 {
		t.Fatal("wrong effective permission")
	}
	identityRequest(t, h, "DELETE", membership, admin, "", 204)
	identityRequest(t, h, "GET", "/api/v1/grants/family", token, "", 403)
	identityRequest(t, h, "PUT", fmt.Sprintf("/api/v1/users/%d/quota", member.ID), admin, `{"quota_bytes":4096}`, 204)
	identityRequest(t, h, "DELETE", "/api/v1/auth/devices/"+device, admin, "", 404)
	identityRequest(t, h, "GET", "/api/v1/audit", token, "", 403)

	if err := s.db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openState(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	s = reopened
	h = routes(s)
	me := identityJSON[account](t, identityRequest(t, h, "GET", "/api/v1/auth/me", token, "", 200))
	if me.ID != member.ID || me.Quota == nil || *me.Quota != 4096 {
		t.Fatal("account or quota missing after restart")
	}
	identityRequest(t, h, "DELETE", "/api/v1/auth/devices/"+device, token, "", 204)
	identityRequest(t, h, "GET", "/api/v1/auth/me", token, "", 401)
	events := string(identityRequest(t, h, "GET", "/api/v1/audit", admin, "", 200))
	if !strings.Contains(events, "session.revoked") {
		t.Fatal("missing audit event")
	}
	for _, secret := range []string{token, admin, invite, "administrator-fixture", "member-password-fixture"} {
		if strings.Contains(events, secret) {
			t.Fatal("audit response contains a secret")
		}
	}
}

func TestTOTPAndRecovery(t *testing.T) {
	ctx := context.Background()
	s, err := openState(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	if err := s.createAdmin(ctx, "admin", strings.NewReader("administrator-fixture")); err != nil {
		t.Fatal(err)
	}
	h := routes(s)
	login := `{"username":"admin","password":"administrator-fixture"}`
	first := identityJSON[map[string]json.RawMessage](t, identityRequest(t, h, "POST", "/api/v1/auth/login", "", login, 201))
	old := identityJSON[string](t, first["token"])
	second := identityJSON[map[string]json.RawMessage](t, identityRequest(t, h, "POST", "/api/v1/auth/login", "", login, 201))
	token := identityJSON[string](t, second["token"])
	setup := identityJSON[map[string]string](t, identityRequest(t, h, "POST", "/api/v1/auth/totp/setup", token, "", 201))
	secret, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(setup["secret"])
	if err != nil {
		t.Fatal(err)
	}
	code := totpCode(secret, time.Now().Unix()/30)
	enabled := identityJSON[map[string][]string](t, identityRequest(t, h, "POST", "/api/v1/auth/totp", token, fmt.Sprintf(`{"code":%q}`, code), 201))
	identityRequest(t, h, "GET", "/api/v1/auth/me", old, "", 401)
	identityRequest(t, h, "GET", "/", token, "", 200)
	if ok, err := s.authenticate(ctx, "admin", "administrator-fixture"); ok || err != nil {
		t.Fatal("Basic auth bypassed TOTP")
	}
	withRecovery := strings.TrimSuffix(login, "}") + fmt.Sprintf(`,"code":%q}`, enabled["recovery_codes"][0])
	identityRequest(t, h, "POST", "/api/v1/auth/login", "", withRecovery, 201)
	identityRequest(t, h, "POST", "/api/v1/auth/login", "", withRecovery, 401)
	identityRequest(t, h, "POST", "/api/v1/auth/login", "", login, 429)
}

func TestTOTPReferenceVector(t *testing.T) {
	if got := totpCode([]byte("12345678901234567890"), 1); got != "287082" {
		t.Fatalf("TOTP at step 1 = %q", got)
	}
}

func TestIdentityMigratesExistingAdministrator(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := url.URL{Scheme: "file", Path: filepath.Join(root, "server.sqlite")}
	db, err := sql.Open("sqlite", path.String())
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		"CREATE TABLE server_identity (singleton INTEGER PRIMARY KEY, id TEXT NOT NULL)",
		"INSERT INTO server_identity VALUES (1,'preexisting-server')",
		"CREATE TABLE bootstrap_admin (singleton INTEGER PRIMARY KEY, username TEXT, salt BLOB, password_hash BLOB)",
		"CREATE TABLE tls_authority (singleton INTEGER PRIMARY KEY, certificate BLOB NOT NULL, private_key BLOB NOT NULL)",
		"PRAGMA user_version=2",
	} {
		if _, err := db.Exec(statement); err != nil {
			db.Close()
			t.Fatal(err)
		}
	}
	salt := []byte("16-byte-test-key")
	if _, err := db.Exec("INSERT INTO bootstrap_admin VALUES (1,?,?,?)", "old-admin", salt, derivePassword("preexisting-fixture", salt)); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := openState(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	if s.id != "preexisting-server" {
		t.Fatal("migration changed server identity")
	}
	ok, err := s.authenticate(ctx, "old-admin", "preexisting-fixture")
	if err != nil || !ok {
		t.Fatal("administrator credentials did not survive migration")
	}
}
