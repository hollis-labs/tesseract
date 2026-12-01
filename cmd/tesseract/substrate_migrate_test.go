package main

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/hollis-labs/libs/core/util/queue/driver/sqlite"

	_ "modernc.org/sqlite"
)

func TestCopySQLiteSnapshotPreservesAllBytesAndRefusesOverwrite(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "old.db")
	snapshot := filepath.Join(dir, "snapshot.db")
	target := filepath.Join(dir, "new.db")
	db, err := sql.Open("sqlite", old)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := sqlite.New(db, sqlite.Opts{}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), "INSERT INTO jobs (type, payload, available_at, created_at) VALUES ('fixture', x'002aff', 100, 90)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), "VACUUM INTO ?", snapshot); err != nil {
		t.Fatal(err)
	}
	digest, err := copySQLiteSnapshot(t.Context(), snapshot, target)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	expected := sha256.Sum256(before)
	if !bytes.Equal(before, after) || !bytes.Equal(expected[:], digest) {
		t.Fatal("snapshot bytes or digest changed")
	}
	if _, err := copySQLiteSnapshot(t.Context(), snapshot, target); !os.IsExist(err) {
		t.Fatalf("overwrite should fail with destination already exists, got %v", err)
	}
}

func TestCopySQLiteSnapshotRejectsInvalidSource(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "bad.db")
	target := filepath.Join(dir, "new.db")
	if err := os.WriteFile(source, []byte("not sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := copySQLiteSnapshot(t.Context(), source, target); err == nil {
		t.Fatal("invalid snapshot accepted")
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("destination should not exist after invalid import, got %v", err)
	}
}

func TestCopySQLiteSnapshotRejectsOtherValidDatabase(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "corpus.db")
	target := filepath.Join(dir, "queue.db")
	db, err := sql.Open("sqlite", source)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), "CREATE TABLE records (id INTEGER PRIMARY KEY)"); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := copySQLiteSnapshot(t.Context(), source, target); err == nil {
		t.Fatal("corpus database was accepted as a queue snapshot")
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("invalid source published a destination: %v", err)
	}
}
