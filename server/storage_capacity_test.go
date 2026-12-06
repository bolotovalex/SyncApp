package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestFullRetentionPreservesCommittedRevision(t *testing.T) {
	const retainedPath = "/pd-retention-test"
	if os.Getenv("PERSONAL_DRIVE_TEST_FULL_RETENTION") != "1" {
		t.Skip("run with a disposable tmpfs mounted at " + retainedPath)
	}
	var volume unix.Statfs_t
	if err := unix.Statfs(retainedPath, &volume); err != nil {
		t.Fatal(err)
	}
	if volume.Type != unix.TMPFS_MAGIC || volume.Blocks*uint64(volume.Bsize) > 1024*1024 {
		t.Fatal("test requires a tmpfs of at most 1 MiB")
	}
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
	if err := s.storage.retained.Close(); err != nil {
		t.Fatal(err)
	}
	s.storage.retained, err = os.OpenRoot(retainedPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.createAdmin(ctx, "admin", strings.NewReader("administrator-fixture")); err != nil {
		t.Fatal(err)
	}
	h := routes(s)
	token := identityJSON[struct{ Token string }](t, identityRequest(t, h, "POST", "/api/v1/auth/login", "", `{"username":"admin","password":"administrator-fixture"}`, 201)).Token
	identityRequest(t, h, "PUT", "/api/v1/grants/team", token, `{"user_id":1,"permission":3}`, 204)
	dir := filepath.Join(data, "shared", "team")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	const fileURL = "/api/v1/storage/team/file"
	put := func(target, content, match string, want int) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodPut, target, strings.NewReader(content))
		request.Header.Set("Authorization", "Bearer "+token)
		if match == "" {
			request.Header.Set("If-None-Match", "*")
		} else {
			request.Header.Set("If-Match", strconv.Quote(match))
		}
		response := httptest.NewRecorder()
		h.ServeHTTP(response, request)
		if response.Code != want {
			t.Fatalf("PUT %s returned %d, want %d", target, response.Code, want)
		}
		return response
	}
	item := identityJSON[indexedRevision](t, put(fileURL, "committed", "", 201).Body.Bytes())
	filler, err := s.storage.retained.OpenFile("fixture-filler", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer s.storage.retained.Remove("fixture-filler")
	block := make([]byte, int(volume.Bsize))
	for {
		if _, err := filler.Write(block); errors.Is(err, unix.ENOSPC) {
			break
		} else if err != nil {
			filler.Close()
			t.Fatal(err)
		}
	}
	if err := filler.Close(); err != nil {
		t.Fatal(err)
	}
	put(fileURL, "replacement", item.Revision, 507)
	put(fileURL+"-new", "new", "", 507)
	target := filepath.Join(dir, "file")
	if got, err := os.ReadFile(target); err != nil || string(got) != "committed" {
		t.Fatalf("failed writes altered working content: %q, %v", got, err)
	}
	if err := os.WriteFile(target, []byte("external overwrite"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.reconcileExternalChanges(ctx); !errors.Is(err, unix.ENOSPC) {
		t.Fatalf("reconciliation returned %v, want ENOSPC", err)
	}
	if got := string(identityRequest(t, h, "GET", fileURL, token, "", 200)); got != "committed" {
		t.Fatalf("failed reconciliation changed current revision: %q", got)
	}
	var changes int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM change_log").Scan(&changes); err != nil || changes != 1 {
		t.Fatalf("journal contains %d entries after rejected writes: %v", changes, err)
	}
	if err := s.storage.retained.Remove("fixture-filler"); err != nil {
		t.Fatal(err)
	}
	if err := s.reconcileExternalChanges(ctx); err != nil {
		t.Fatal(err)
	}
	if got := string(identityRequest(t, h, "GET", fileURL, token, "", 200)); got != "external overwrite" {
		t.Fatalf("reconciliation did not recover once space was available: %q", got)
	}
	if got := string(identityRequest(t, h, "GET", fileURL+"?revision="+item.Revision, token, "", 200)); got != "committed" {
		t.Fatalf("original revision changed: %q", got)
	}
}
