package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestCrossFilesystemMoveRecovery(t *testing.T) {
	if os.Getenv("PERSONAL_DRIVE_TEST_CROSS_MOUNT") != "1" {
		t.Skip("run in a disposable Linux container with a tmpfs at /pd-cross-test/shared/archive")
	}
	const data = "/pd-cross-test"
	sourceDir, destinationDir := filepath.Join(data, "shared", "source"), filepath.Join(data, "shared", "archive")
	if err := os.Mkdir(sourceDir, 0700); err != nil {
		t.Fatal(err)
	}
	var sourceStat, destinationStat unix.Stat_t
	if err := unix.Stat(sourceDir, &sourceStat); err != nil {
		t.Fatal(err)
	}
	if err := unix.Stat(destinationDir, &destinationStat); err != nil {
		t.Fatal(err)
	}
	if sourceStat.Dev == destinationStat.Dev {
		t.Fatal("mount fixture did not provide separate filesystems")
	}
	ctx := context.Background()
	system := t.TempDir()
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
	for _, resource := range []string{"source", "archive"} {
		identityRequest(t, h, "PUT", "/api/v1/grants/"+resource, token, `{"user_id":1,"permission":3}`, 204)
	}
	const content = "verified cross-mount content"
	sourceFile := filepath.Join(sourceDir, "document.txt")
	if err := os.WriteFile(sourceFile, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	index := httptest.NewRequest(http.MethodPost, "/api/v1/storage/source/document.txt", nil)
	index.Header.Set("Authorization", "Bearer "+token)
	index.Header.Set("If-None-Match", "*")
	indexed := httptest.NewRecorder()
	h.ServeHTTP(indexed, index)
	if indexed.Code != 201 {
		t.Fatalf("index status %d", indexed.Code)
	}
	before := identityJSON[indexedRevision](t, indexed.Body.Bytes())
	if _, err := s.db.Exec(`CREATE TRIGGER stop_cross_commit BEFORE INSERT ON change_log
		WHEN NEW.resource='archive' BEGIN SELECT RAISE(ABORT,'test cross mount failure'); END`); err != nil {
		t.Fatal(err)
	}
	move := httptest.NewRequest(http.MethodPost, "/api/v1/storage-move/source/document.txt",
		strings.NewReader(`{"destination_resource":"archive","destination_path":"document.txt","destination_absent":true}`))
	move.Header.Set("Authorization", "Bearer "+token)
	move.Header.Set("If-Match", strconv.Quote(before.Revision))
	response := httptest.NewRecorder()
	h.ServeHTTP(response, move)
	if response.Code != 503 {
		t.Fatalf("move interrupted status %d", response.Code)
	}
	const targetURL = "/api/v1/storage/archive/document.txt"
	identityRequest(t, h, "GET", targetURL, token, "", 503)
	if got, err := os.ReadFile(filepath.Join(destinationDir, "document.txt")); err != nil || string(got) != content {
		t.Fatal("durable destination copy missing")
	}
	if _, err := os.Stat(sourceFile); !os.IsNotExist(err) {
		t.Fatal("source path was not retired")
	}
	if _, err := s.db.Exec("DROP TRIGGER stop_cross_commit"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.recoverMoves(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if got := string(identityRequest(t, h, "GET", targetURL, token, "", 200)); got != content {
		t.Fatal("recovered cross-filesystem bytes differed")
	}
	identityRequest(t, h, "GET", "/api/v1/storage/source/document.txt?revision="+before.Revision, token, "", 200)
	if err := s.cleanCrossMoveStaging(ctx); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM cross_move_cleanup").Scan(&count); err != nil || count != 0 {
		t.Fatalf("cross-move cleanup records %d: %v", count, err)
	}
	if err := s.db.QueryRow("SELECT COUNT(*) FROM change_log").Scan(&count); err != nil || count != 3 {
		t.Fatalf("journal entries %d: %v", count, err)
	}

	if err := os.WriteFile(sourceFile, []byte("unindexed destination"), 0600); err != nil {
		t.Fatal(err)
	}
	var current string
	if err := s.db.QueryRow("SELECT revision FROM indexed_files WHERE resource='archive' AND path='document.txt'").Scan(&current); err != nil {
		t.Fatal(err)
	}
	move = httptest.NewRequest(http.MethodPost, "/api/v1/storage-move/archive/document.txt",
		strings.NewReader(`{"destination_resource":"source","destination_path":"document.txt","destination_absent":true}`))
	move.Header.Set("Authorization", "Bearer "+token)
	move.Header.Set("If-Match", strconv.Quote(current))
	response = httptest.NewRecorder()
	h.ServeHTTP(response, move)
	if response.Code != 409 {
		t.Fatalf("occupied move destination status %d", response.Code)
	}
	if err := s.db.QueryRow("SELECT COUNT(*) FROM cross_move_cleanup").Scan(&count); err != nil || count != 1 {
		t.Fatalf("aborted move cleanup records %d: %v", count, err)
	}
	if err := s.cleanCrossMoveStaging(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(sourceFile); err != nil || string(got) != "unindexed destination" {
		t.Fatal("aborted move altered the destination")
	}
	if got := string(identityRequest(t, h, "GET", targetURL, token, "", 200)); got != content {
		t.Fatal("aborted move altered the source")
	}
}
