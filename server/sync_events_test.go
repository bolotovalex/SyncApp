package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestSyncEventsReconnectAndRevocation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	serverLifetime, stopServer := context.WithCancel(ctx)
	defer stopServer()
	data, system := t.TempDir(), t.TempDir()
	s, err := openState(serverLifetime, system)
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
	if err := os.MkdirAll(filepath.Join(data, "shared", "team"), 0700); err != nil {
		t.Fatal(err)
	}
	h := routes(s)
	server := httptest.NewTLSServer(h)
	defer server.Close()
	token := identityJSON[struct{ Token string }](t, identityRequest(t, h, "POST", "/api/v1/auth/login", "", `{"username":"admin","password":"administrator-fixture"}`, 201)).Token
	identityRequest(t, h, "PUT", "/api/v1/grants/team", token, `{"user_id":1,"permission":3}`, 204)
	const events = "/api/v1/sync/events/"
	identityRequest(t, h, "GET", events+"team", "", "", 401)
	identityRequest(t, h, "GET", events+"other", token, "", 403)
	eventURL := "wss" + strings.TrimPrefix(server.URL, "https") + events + "team"
	foreign, response, err := websocket.Dial(ctx, eventURL, &websocket.DialOptions{
		HTTPClient: server.Client(),
		HTTPHeader: http.Header{"Authorization": {"Bearer " + token}, "Origin": {"https://foreign.invalid"}},
	})
	if foreign != nil {
		foreign.CloseNow()
	}
	if response != nil {
		response.Body.Close()
	}
	if err == nil || response == nil || response.StatusCode != 403 {
		t.Fatalf("cross-origin upgrade was not denied: %v", err)
	}
	dial := func() *websocket.Conn {
		t.Helper()
		conn, _, err := websocket.Dial(ctx, eventURL, &websocket.DialOptions{
			HTTPClient: server.Client(),
			HTTPHeader: http.Header{"Authorization": {"Bearer " + token}},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.CloseNow() })
		return conn
	}
	hint := func(conn *websocket.Conn) {
		t.Helper()
		kind, payload, err := conn.Read(ctx)
		if err != nil || kind != websocket.MessageText || string(payload) != `{"type":"journal_changed"}` {
			t.Fatalf("unexpected hint %s %q: %v", kind, payload, err)
		}
	}
	create := func(path string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPut, "/api/v1/storage/team/"+path, strings.NewReader(path))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("If-None-Match", "*")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 201 {
			t.Fatalf("create %s: %d", path, w.Code)
		}
	}
	snapshot := identityJSON[syncSnapshotPage](t, identityRequest(t, h, "GET", "/api/v1/sync/snapshot/team", token, "", 200))
	conn := dial()
	hint(conn)
	create("received")
	hint(conn)
	const journal = "/api/v1/sync/journal/team?cursor="
	page := identityJSON[syncJournalPage](t, identityRequest(t, h, "GET", journal+snapshot.JournalCursor, token, "", 200))
	if len(page.Entries) != 1 || page.Entries[0].Path != "received" {
		t.Fatal("live hint did not lead to the committed change")
	}
	if err := conn.Close(websocket.StatusNormalClosure, ""); err != nil {
		t.Fatal(err)
	}
	create("missed")
	reconnected := dial()
	hint(reconnected)
	replay := identityJSON[syncJournalPage](t, identityRequest(t, h, "GET", journal+page.Next, token, "", 200))
	if len(replay.Entries) != 1 || replay.Entries[0].Path != "missed" {
		t.Fatal("reconnect did not recover the missed event")
	}
	identityRequest(t, h, "PUT", "/api/v1/grants/team", token, `{"user_id":1,"permission":0}`, 204)
	if _, _, err := reconnected.Read(ctx); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("revoked subscription did not close: %v", err)
	}
	identityRequest(t, h, "PUT", "/api/v1/grants/team", token, `{"user_id":1,"permission":1}`, 204)
	active := dial()
	hint(active)
	stopServer()
	shutdownTimeout, cancelShutdown := context.WithTimeout(ctx, 3*time.Second)
	defer cancelShutdown()
	if _, _, err := active.Read(shutdownTimeout); err == nil || shutdownTimeout.Err() != nil {
		t.Fatalf("shutdown did not close the active subscription promptly: %v", err)
	}
}
