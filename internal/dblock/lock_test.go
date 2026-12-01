package dblock

import (
	"errors"
	"testing"
)

func TestAcquireExcludesSecondLockUntilClose(t *testing.T) {
	dir := t.TempDir()

	first, err := Acquire(dir)
	if err != nil {
		t.Fatalf("Acquire(%q): %v", dir, err)
	}
	defer first.Close()

	second, err := Acquire(dir)
	if second != nil {
		_ = second.Close()
		t.Fatal("Acquire returned a second lock while the first lock was held")
	}
	if !errors.Is(err, ErrLocked) {
		t.Fatalf("second Acquire error = %v, want ErrLocked", err)
	}

	if err := first.Close(); err != nil {
		t.Fatalf("Close first lock: %v", err)
	}

	third, err := Acquire(dir)
	if err != nil {
		t.Fatalf("Acquire after closing first lock: %v", err)
	}
	if third == nil {
		t.Fatal("Acquire after closing first lock returned a nil lock")
	}
	if err := third.Close(); err != nil {
		t.Fatalf("Close third lock: %v", err)
	}
}

func TestAcquireLocksDirectoriesIndependently(t *testing.T) {
	firstDir := t.TempDir()
	secondDir := t.TempDir()

	first, err := Acquire(firstDir)
	if err != nil {
		t.Fatalf("Acquire(%q): %v", firstDir, err)
	}
	defer first.Close()

	second, err := Acquire(secondDir)
	if err != nil {
		t.Fatalf("Acquire(%q) while another directory is locked: %v", secondDir, err)
	}
	if second == nil {
		t.Fatal("Acquire for an independent directory returned a nil lock")
	}
	if err := second.Close(); err != nil {
		t.Fatalf("Close second lock: %v", err)
	}
}
