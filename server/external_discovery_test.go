package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestExternalDiscoveryAndInotify(t *testing.T) {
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
	folder := filepath.Join(data, "shared", "team", "nested")
	if err := os.MkdirAll(folder, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(folder, "empty"), 0700); err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(folder, "initial.txt")
	if err := os.WriteFile(fixture, []byte("first external file"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(system, "server.sqlite"), filepath.Join(folder, "symlink")); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(data, "outside")
	if err := os.WriteFile(outside, []byte("outside share"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(outside, filepath.Join(folder, "hardlink")); err != nil {
		t.Fatal(err)
	}

	watcher, err := startExternalWatcher(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer watcher.close()
	if err := s.discoverExternalFiles(ctx, watcher); err != nil {
		t.Fatal(err)
	}
	watcher.finishSweep()
	created := filepath.Join(folder, "new.txt")
	if err := os.WriteFile(created, []byte("new external file"), 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-watcher.hints:
	case <-time.After(3 * time.Second):
		t.Fatal("inotify did not report the nested close-write")
	}
	for range 2 {
		if err := s.discoverExternalFiles(ctx, watcher); err != nil {
			t.Fatal(err)
		}
		watcher.finishSweep()
	}
	var count int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM change_log WHERE actor IS NULL AND kind='upsert' AND is_directory=0").Scan(&count); err != nil || count != 2 {
		t.Fatalf("external index events %d, err %v", count, err)
	}
	if err := s.db.QueryRow("SELECT COUNT(*) FROM change_log WHERE actor IS NULL AND is_directory=1").Scan(&count); err != nil || count != 2 {
		t.Fatalf("external directory events %d, err %v", count, err)
	}
	if err := os.Remove(filepath.Join(folder, "empty")); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.reconcileMissingFolders(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.db.QueryRow("SELECT COUNT(*) FROM folder_trash WHERE resource='team' AND path='nested/empty'").Scan(&count); err != nil || count != 1 {
		t.Fatalf("external folder trash entries %d, err %v", count, err)
	}
	if err := s.db.QueryRow("SELECT COUNT(*) FROM change_log WHERE actor IS NULL AND is_directory=1 AND kind='delete'").Scan(&count); err != nil || count != 1 {
		t.Fatalf("external folder delete events %d, err %v", count, err)
	}
	item, err := currentRevision(ctx, s.db, "team", "nested/new.txt")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(system, "retained", item.Revision)); err != nil || string(got) != "new external file" {
		t.Fatal("discovery did not preserve the new file")
	}
	if err := os.WriteFile(created, []byte("overwrite"), 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(system, "retained", item.Revision)); err != nil || string(got) != "new external file" {
		t.Fatal("external overwrite changed the independent copy")
	}
}
