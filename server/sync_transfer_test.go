package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSyncTransferRecovery(t *testing.T) {
	ctx := context.Background()
	data, system := t.TempDir(), t.TempDir()
	s, err := openState(ctx, system)
	if err != nil {
		t.Fatal(err)
	}
	s.storage, err = openFileStorage(data, system)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.storage.close(); s.db.Close() }()
	if err := os.MkdirAll(filepath.Join(data, "shared", "team"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.createAdmin(ctx, "admin", strings.NewReader("administrator-fixture")); err != nil {
		t.Fatal(err)
	}
	h := routes(s)
	login := func(device string) string {
		t.Helper()
		return identityJSON[struct{ Token string }](t, identityRequest(t, h, "POST", "/api/v1/auth/login", "",
			`{"username":"admin","password":"administrator-fixture","device":"`+device+`"}`, 201)).Token
	}
	token := login("first")
	secondToken := login("second")
	identityRequest(t, h, "PUT", "/api/v1/grants/team", token, `{"user_id":1,"permission":3}`, 204)
	request := func(method, url, body string, status int) []byte {
		t.Helper()
		r := httptest.NewRequest(method, url, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s: %d, want %d", method, url, w.Code, status)
		}
		return w.Body.Bytes()
	}
	start := func(url string, input uploadRequest, status int) {
		t.Helper()
		raw, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		request("PUT", url, string(raw), status)
	}
	first := strings.Repeat("x", downloadBlockSize)
	const last = "last block"
	input := uploadRequest{Resource: "team", Path: "file", ExpectedAbsent: true, Manifest: transferManifest{
		Version: 1, Size: int64(len(first) + len(last)), Digest: transferDigest([]byte(first + last)),
		Blocks: []transferBlock{{len(first), transferDigest([]byte(first))}, {len(last), transferDigest([]byte(last))}},
	}}
	const upload = "/api/v1/sync/uploads/0123456789abcdef0123456789abcdef"
	start(upload, input, 200)
	start(upload, input, 200)
	different := input
	different.Path = "other"
	start(upload, different, 409)
	identityRequest(t, h, "GET", upload, secondToken, "", 404)
	request("PUT", upload+"/blocks/1", "corrupted!", 422)
	request("PUT", upload+"/blocks/1", last, 204)
	request("POST", upload+"/commit", "", 422)
	s.storage.close()
	if err := s.db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = openState(ctx, system)
	if err != nil {
		t.Fatal(err)
	}
	s.storage, err = openFileStorage(data, system)
	if err != nil {
		t.Fatal(err)
	}
	h = routes(s)
	resume := identityJSON[struct{ Missing []int }](t, request("GET", upload, "", 200))
	if len(resume.Missing) != 1 || resume.Missing[0] != 0 {
		t.Fatalf("resume did not preserve verified block: %v", resume.Missing)
	}
	request("PUT", upload+"/blocks/0", first, 204)
	request("PUT", upload+"/blocks/0", first, 204)
	if _, err := s.db.Exec(`CREATE TRIGGER stop_sync_transfer BEFORE INSERT ON change_log
		BEGIN SELECT RAISE(ABORT,'test transfer journal failure'); END`); err != nil {
		t.Fatal(err)
	}
	request("POST", upload+"/commit", "", 503)
	request("POST", upload+"/commit", "", 503)
	request("DELETE", upload, "", 409)
	if _, err := s.db.Exec("DROP TRIGGER stop_sync_transfer"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.recoverCreates(ctx); err != nil {
			t.Fatal(err)
		}
	}
	committed := identityJSON[indexedRevision](t, request("POST", upload+"/commit", "", 200))
	if committed.Revision == "" || committed.Digest != input.Manifest.Digest {
		t.Fatal("duplicate commit did not return the recovered outcome")
	}
	var journal int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM change_log").Scan(&journal); err != nil || journal != 1 {
		t.Fatalf("duplicate commit produced %d journal records: %v", journal, err)
	}
	const download = "/api/v1/sync/download/team/file"
	manifest := identityJSON[struct {
		Revision string
		Manifest transferManifest
	}](t, request("GET", download, "", 200))
	if manifest.Revision != committed.Revision || !manifest.Manifest.valid() || len(manifest.Manifest.Blocks) != 2 {
		t.Fatal("incorrect download manifest")
	}
	if got := request("GET", download+"?revision="+committed.Revision+"&block=0", "", 200); string(got) != first {
		t.Fatal("incorrect first download block")
	}

	const replace = "/api/v1/sync/uploads/1123456789abcdef0123456789abcdef"
	const stale = "/api/v1/sync/uploads/2123456789abcdef0123456789abcdef"
	const canceled = "/api/v1/sync/uploads/3123456789abcdef0123456789abcdef"
	const corrupt = "/api/v1/sync/uploads/4123456789abcdef0123456789abcdef"
	input.ExpectedAbsent, input.ExpectedRevision = false, committed.Revision
	const next = "new revision"
	input.Manifest = transferManifest{1, int64(len(next)), transferDigest([]byte(next)), []transferBlock{{len(next), transferDigest([]byte(next))}}}
	start(replace, input, 200)
	start(stale, input, 200)
	start(canceled, input, 200)
	request("DELETE", canceled, "", 204)
	request("POST", canceled+"/commit", "", 404)
	wrongWhole := input
	wrongWhole.Manifest.Digest = transferDigest(nil)
	start(corrupt, wrongWhole, 200)
	request("PUT", corrupt+"/blocks/0", next, 204)
	request("POST", corrupt+"/commit", "", 422)
	request("PUT", replace+"/blocks/0", next, 204)
	request("PUT", stale+"/blocks/0", next, 204)
	replaced := identityJSON[indexedRevision](t, request("POST", replace+"/commit", "", 200))
	if replaced.Revision == committed.Revision || replaced.Digest != input.Manifest.Digest {
		t.Fatal("replacement did not publish new revision")
	}
	request("POST", stale+"/commit", "", 409)
	if got := request("GET", download+"?revision="+committed.Revision+"&block=1", "", 200); string(got) != last {
		t.Fatal("resumed download did not use the requested immutable revision")
	}
	oldBlob := filepath.Join(system, "retained", committed.Revision)
	if err := os.WriteFile(oldBlob, []byte(first+strings.Repeat("x", len(last))), 0600); err != nil {
		t.Fatal(err)
	}
	request("GET", download+"?revision="+committed.Revision+"&block=0", "", 503)
	if err := os.WriteFile(oldBlob, []byte(first+last), 0600); err != nil {
		t.Fatal(err)
	}
	identityRequest(t, h, "PUT", "/api/v1/sync/policy", token, `{"retention_days":1}`, 204)
	if _, err := s.db.Exec("UPDATE sync_uploads SET committed_at=? WHERE id=?", time.Now().Add(-48*time.Hour).Unix(),
		strings.TrimPrefix(upload, "/api/v1/sync/uploads/")); err != nil {
		t.Fatal(err)
	}
	request("POST", upload+"/commit", "", 410)
	if err := s.cleanSyncJournal(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	request("POST", upload+"/commit", "", 404)
	if got := request("GET", download+"?revision="+replaced.Revision+"&block=0", "", 200); string(got) != next {
		t.Fatal("expired outcome replay changed the new revision")
	}
	identityRequest(t, h, "PUT", "/api/v1/grants/team", token, `{"user_id":1,"permission":1}`, 204)
	request("POST", replace+"/commit", "", 403)
}
