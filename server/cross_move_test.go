package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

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

	for _, name := range []string{"tree", "tree/empty"} {
		request := httptest.NewRequest(http.MethodPut, "/api/v1/storage-folders/source/"+name, nil)
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("If-None-Match", "*")
		result := httptest.NewRecorder()
		h.ServeHTTP(result, request)
		if result.Code != 201 {
			t.Fatalf("create folder %s: %d", name, result.Code)
		}
	}
	request := httptest.NewRequest(http.MethodPut, "/api/v1/storage/source/tree/item.txt", strings.NewReader(content))
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("If-None-Match", "*")
	result := httptest.NewRecorder()
	h.ServeHTTP(result, request)
	if result.Code != 201 {
		t.Fatalf("create tree file: %d", result.Code)
	}
	tree := identityJSON[map[string]string](t, identityRequest(t, h, "GET", "/api/v1/storage-folders/source/tree", token, "", 200))
	if _, err := s.db.Exec(`CREATE TRIGGER stop_cross_tree BEFORE INSERT ON change_log
		WHEN NEW.resource='archive' BEGIN SELECT RAISE(ABORT,'test cross tree failure'); END`); err != nil {
		t.Fatal(err)
	}
	request = httptest.NewRequest(http.MethodPost, "/api/v1/storage-folder-move/source/tree",
		strings.NewReader(`{"destination_resource":"archive","destination_path":"tree","destination_absent":true}`))
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("If-Match", strconv.Quote(tree["revision"]))
	result = httptest.NewRecorder()
	h.ServeHTTP(result, request)
	if result.Code != 503 {
		t.Fatalf("interrupted tree move: %d", result.Code)
	}
	if _, err := os.Stat(filepath.Join(sourceDir, "tree")); !os.IsNotExist(err) {
		t.Fatal("source tree was not retired")
	}
	if bytes, err := os.ReadFile(filepath.Join(destinationDir, "tree", "item.txt")); err != nil || string(bytes) != content {
		t.Fatalf("destination tree was not published: %v", err)
	}
	if _, err := s.db.Exec("DROP TRIGGER stop_cross_tree"); err != nil {
		t.Fatal(err)
	}
	var moveID string
	if err := s.db.QueryRow("SELECT revision FROM cross_tree_moves").Scan(&moveID); err != nil {
		t.Fatal(err)
	}
	// Recreate the interrupted state in which only the destination rename persisted.
	staged := filepath.Join(sourceDir, mountStageDirectory, moveID)
	original := filepath.Join(sourceDir, "tree")
	if err := os.Rename(staged, original); err != nil {
		t.Fatal(err)
	}
	originalFile := filepath.Join(original, "item.txt")
	if err := os.WriteFile(originalFile, []byte("external edit"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.recoverTreeMoves(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(originalFile); err != nil || string(got) != "external edit" {
		t.Fatal("recovery altered an externally edited source")
	}
	identityRequest(t, h, "GET", "/api/v1/storage/archive/tree/item.txt", token, "", 503)
	if err := os.WriteFile(originalFile, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.recoverTreeMoves(ctx); err != nil {
			t.Fatal(err)
		}
	}
	identityRequest(t, h, "GET", "/api/v1/storage-folders/archive/tree/empty", token, "", 200)
	if got := string(identityRequest(t, h, "GET", "/api/v1/storage/archive/tree/item.txt", token, "", 200)); got != content {
		t.Fatal("recovered tree file differed")
	}
	if err := s.cleanCrossTreeStaging(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow("SELECT COUNT(*) FROM cross_tree_cleanup").Scan(&count); err != nil || count != 0 {
		t.Fatalf("cross-tree cleanup records %d: %v", count, err)
	}

	const mountedURL = "/api/v1/storage/archive/mounted.txt"
	mutate := func(method, url, body, revision string, want int) []byte {
		t.Helper()
		r := httptest.NewRequest(method, url, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		if revision == "" {
			r.Header.Set("If-None-Match", "*")
		} else {
			r.Header.Set("If-Match", strconv.Quote(revision))
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: %d, want %d", method, url, w.Code, want)
		}
		return w.Body.Bytes()
	}
	created := identityJSON[indexedRevision](t, mutate(http.MethodPut, mountedURL, "first", "", 201))
	if _, err := s.db.Exec(`CREATE TRIGGER stop_mounted_replace BEFORE INSERT ON change_log
		WHEN NEW.path='mounted.txt' BEGIN SELECT RAISE(ABORT,'test mounted replacement failure'); END`); err != nil {
		t.Fatal(err)
	}
	mutate(http.MethodPut, mountedURL, "second", created.Revision, 503)
	if _, err := s.db.Exec("DROP TRIGGER stop_mounted_replace"); err != nil {
		t.Fatal(err)
	}
	var pendingRevision string
	if err := s.db.QueryRow("SELECT revision FROM prepared_replacements WHERE resource='archive' AND path='mounted.txt'").Scan(&pendingRevision); err != nil {
		t.Fatal(err)
	}
	identityRequest(t, h, "PUT", "/api/v1/storage-policy/history", token, `{"max_age_days":30,"max_previous_versions":0}`, 204)
	if err := s.cleanHistory(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	for revision, want := range map[string]string{created.Revision: "first", pendingRevision: "second"} {
		file, err := s.storage.retained.Open(revision)
		if err != nil {
			t.Fatal(err)
		}
		bytes, err := io.ReadAll(file)
		file.Close()
		if err != nil || string(bytes) != want {
			t.Fatalf("cleanup altered live or prepared content %q: %v", revision, err)
		}
	}
	for range 2 {
		if err := s.recoverReplacements(ctx); err != nil {
			t.Fatal(err)
		}
	}
	replaced, err := currentRevision(ctx, s.db, "archive", "mounted.txt")
	if err != nil || replaced.Revision == created.Revision {
		t.Fatalf("replacement revision was not recovered: %v", err)
	}
	mutate(http.MethodDelete, mountedURL, "", replaced.Revision, 204)
	identityRequest(t, h, "GET", mountedURL, token, "", 404)
	mutate(http.MethodPost, "/api/v1/storage-restore/archive/restored.txt",
		`{"source_path":"mounted.txt","revision":"`+replaced.Revision+`"}`, "", 201)
	if got := string(identityRequest(t, h, "GET", "/api/v1/storage/archive/restored.txt", token, "", 200)); got != "second" {
		t.Fatalf("restored mounted bytes %q", got)
	}
	if err := s.cleanCrossMoveStaging(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow("SELECT COUNT(*) FROM cross_move_cleanup").Scan(&count); err != nil || count != 0 {
		t.Fatalf("mounted file cleanup records %d: %v", count, err)
	}
	const mountedFolder = "/api/v1/storage-folders/archive/tree"
	mutate(http.MethodPut, mountedFolder+"/added", "", "", 201)
	folder := identityJSON[map[string]string](t, identityRequest(t, h, "GET", mountedFolder, token, "", 200))
	if _, err := s.db.Exec(`CREATE TRIGGER stop_mounted_folder_delete BEFORE INSERT ON change_log
		WHEN NEW.resource='archive' AND NEW.kind='delete' BEGIN SELECT RAISE(ABORT,'test mounted folder deletion failure'); END`); err != nil {
		t.Fatal(err)
	}
	mutate(http.MethodDelete, mountedFolder+"?recursive=true", "", folder["revision"], 503)
	if _, err := s.db.Exec("DROP TRIGGER stop_mounted_folder_delete"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.recoverFolders(ctx); err != nil {
			t.Fatal(err)
		}
	}
	identityRequest(t, h, "GET", mountedFolder, token, "", 404)
	mutate(http.MethodPost, "/api/v1/storage-folder-restore/archive/tree",
		`{"source_path":"tree","revision":"`+folder["revision"]+`"}`, "", 201)
	identityRequest(t, h, "GET", mountedFolder+"/added", token, "", 200)
	if got := string(identityRequest(t, h, "GET", "/api/v1/storage/archive/tree/item.txt", token, "", 200)); got != content {
		t.Fatalf("restored mounted tree bytes %q", got)
	}
	if err := s.cleanCrossTreeStaging(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow("SELECT COUNT(*) FROM cross_tree_cleanup").Scan(&count); err != nil || count != 0 {
		t.Fatalf("mounted folder cleanup records %d: %v", count, err)
	}
}
