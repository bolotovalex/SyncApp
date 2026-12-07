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
)

func TestSyncSnapshotJournalAndExpiry(t *testing.T) {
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
	token := identityJSON[struct{ Token string }](t, identityRequest(t, h, "POST", "/api/v1/auth/login", "", `{"username":"admin","password":"administrator-fixture"}`, 201)).Token
	for _, resource := range []string{"team", "other"} {
		identityRequest(t, h, "PUT", "/api/v1/grants/"+resource, token, `{"user_id":1,"permission":3}`, 204)
		if err := os.MkdirAll(filepath.Join(data, "shared", resource), 0700); err != nil {
			t.Fatal(err)
		}
	}
	create := func(resource, name string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPut, "/api/v1/storage/"+resource+"/"+name, strings.NewReader(name))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("If-None-Match", "*")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 201 {
			t.Fatalf("create %s: %d", name, w.Code)
		}
	}
	get := func(url string, want int) []byte {
		t.Helper()
		return identityRequest(t, h, "GET", url, token, "", want)
	}
	const snapshot = "/api/v1/sync/snapshot/team"
	const journal = "/api/v1/sync/journal/team?cursor="
	initial := identityJSON[syncSnapshotPage](t, get(snapshot, 200))
	if len(initial.Entries) != 0 || initial.JournalCursor == "" {
		t.Fatal("empty snapshot did not supply a journal cursor")
	}
	create("team", "a")
	create("other", "private")
	create("team", "b")
	first := identityJSON[syncSnapshotPage](t, get(snapshot+"?limit=1", 200))
	if len(first.Entries) != 1 || first.Entries[0].Path != "a" || first.Next == "" || first.JournalCursor != "" {
		t.Fatal("invalid first snapshot page")
	}
	second := identityJSON[syncSnapshotPage](t, get(snapshot+"?limit=1&cursor="+first.Next, 200))
	if len(second.Entries) != 1 || second.Entries[0].Path != "b" || second.JournalCursor == "" || second.Next != "" {
		t.Fatal("invalid final snapshot page")
	}
	create("team", "c")
	get(snapshot+"?cursor="+first.Next, 409)
	page := identityJSON[syncJournalPage](t, get(journal+initial.JournalCursor+"&limit=2", 200))
	if len(page.Entries) != 2 || page.Entries[0].Path != "a" || page.Entries[1].Path != "b" || !page.HasMore {
		t.Fatal("journal ordering, filtering, or pagination failed")
	}
	if page.Entries[0].Digest == nil || *page.Entries[0].Digest != transferDigest([]byte("a")) ||
		page.Entries[0].Size == nil || *page.Entries[0].Size != 1 {
		t.Fatal("journal did not include retained file metadata")
	}
	tail := identityJSON[syncJournalPage](t, get(journal+page.Next, 200))
	if len(tail.Entries) != 1 || tail.Entries[0].Path != "c" || tail.HasMore {
		t.Fatal("journal continuation skipped or duplicated an entry")
	}
	fromSnapshot := identityJSON[syncJournalPage](t, get(journal+second.JournalCursor, 200))
	if len(fromSnapshot.Entries) != 1 || fromSnapshot.Entries[0].Path != "c" {
		t.Fatal("journal did not resume at the snapshot watermark")
	}
	get("/api/v1/sync/journal/other?cursor="+tail.Next, 400)
	get(journal+"!"+tail.Next, 400)

	identityRequest(t, h, "PUT", "/api/v1/sync/policy", token, `{"retention_days":1}`, 204)
	if _, err := s.db.Exec("UPDATE change_log SET committed_at=? WHERE path='a'", time.Now().Add(-48*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	get(journal+initial.JournalCursor, 410)
	if err := s.cleanSyncJournal(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	var old int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM change_log WHERE path='a'").Scan(&old); err != nil || old != 0 {
		t.Fatalf("expired journal row count %d: %v", old, err)
	}
	get(journal+initial.JournalCursor, 410)
	recovered := identityJSON[syncSnapshotPage](t, get(snapshot, 200))
	if len(recovered.Entries) != 3 {
		t.Fatal("snapshot after expiry lost live entries")
	}
	identityRequest(t, h, "PUT", "/api/v1/grants/team", token, `{"user_id":1,"permission":1}`, 204)
	get(journal+recovered.JournalCursor, 409)
	identityRequest(t, h, "PUT", "/api/v1/grants/team", token, `{"user_id":1,"permission":0}`, 204)
	get(journal+recovered.JournalCursor, 403)
}
