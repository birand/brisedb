package brisedb

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestDatabaseDirectoryExclusiveOwnership(t *testing.T) {
	dir := t.TempDir()
	db, err := NewBriseDB(dir)
	if err != nil {
		t.Fatalf("open first database: %v", err)
	}
	defer db.Close()

	duplicate, err := NewBriseDB(dir)
	if duplicate != nil {
		duplicate.Close()
	}
	if !errors.Is(err, ErrDatabaseLocked) {
		t.Fatalf("open same directory: got error %v, want ErrDatabaseLocked", err)
	}

	other, err := NewBriseDB(t.TempDir())
	if err != nil {
		t.Fatalf("open distinct directory: %v", err)
	}
	if err := other.Close(); err != nil {
		t.Fatalf("close distinct database: %v", err)
	}
}

func TestDatabaseDirectoryReopensAfterClose(t *testing.T) {
	dir := t.TempDir()
	db, err := NewBriseDB(dir)
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close database: %v", err)
	}

	reopened, err := NewBriseDB(dir)
	if err != nil {
		t.Fatalf("reopen database: %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("close reopened database: %v", err)
	}
}

func TestDatabaseDirectoryReleasedAfterStartupFailure(t *testing.T) {
	dir := t.TempDir()
	walPath := filepath.Join(dir, "wal.log")
	if err := os.Mkdir(walPath, 0700); err != nil {
		t.Fatalf("block WAL creation: %v", err)
	}
	failed, err := NewBriseDB(dir)
	if failed != nil {
		failed.Close()
	}
	if err == nil {
		t.Fatal("opening database with a directory for its WAL succeeded")
	}
	if errors.Is(err, ErrDatabaseLocked) {
		t.Fatalf("first open unexpectedly reported a lock: %v", err)
	}
	if err := os.Remove(walPath); err != nil {
		t.Fatalf("remove WAL obstruction: %v", err)
	}

	db, err := NewBriseDB(dir)
	if err != nil {
		t.Fatalf("open database after startup failure: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close database: %v", err)
	}
}
