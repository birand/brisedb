package brisedb

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestStorageQuotaCountsRecordHeaders(t *testing.T) {
	db, err := NewBriseDB(t.TempDir(), DBOptions{MaxStorageBytes: 20})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := db.NewSession()
	if err := s.SetBlob("first", []byte("ab"), 0); err != nil {
		t.Fatal(err)
	}
	if err := s.SetBlobStream("second", strings.NewReader("cd"), 2, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.SetBlob("third", nil, 0); err == nil {
		t.Fatal("accepted record beyond quota")
	}
}

func TestStorageQuotaZeroIsUnlimited(t *testing.T) {
	db, err := NewBriseDB(t.TempDir(), DBOptions{MaxStorageBytes: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for i := 0; i < 20; i++ {
		if err := db.NewSession().SetBlob(fmt.Sprint(i), make([]byte, 1024), 0); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStorageQuotaCountsExistingBytesOnReopen(t *testing.T) {
	dir := t.TempDir()
	db, err := NewBriseDB(dir, DBOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.NewSession().SetBlob("first", []byte("ab"), 0); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = NewBriseDB(dir, DBOptions{MaxStorageBytes: 19})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.NewSession().SetBlob("second", []byte("ab"), 0); err == nil {
		t.Fatal("reopened database ignored existing volume bytes")
	}
	if err := db.NewSession().SetBlob("second", []byte("a"), 0); err != nil {
		t.Fatal(err)
	}
}

func TestStorageQuotaFailedStreamReleasesReservation(t *testing.T) {
	db, err := NewBriseDB(t.TempDir(), DBOptions{MaxStorageBytes: 12})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := db.NewSession()
	if err := s.SetBlobStream("bad", strings.NewReader("x"), 4, 0); err == nil {
		t.Fatal("accepted short stream")
	}
	if err := s.SetBlobStream("good", strings.NewReader("good"), 4, 0); err != nil {
		t.Fatalf("reservation not released: %v", err)
	}
}

func TestStorageQuotaConcurrentWrites(t *testing.T) {
	const limit = 120
	db, err := NewBriseDB(t.TempDir(), DBOptions{MaxStorageBytes: limit})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const n = 40
	start := make(chan struct{})
	results := make(chan error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results <- db.NewSession().SetBlob(fmt.Sprint(i), []byte("data"), 0)
		}(i)
	}
	close(start)
	wg.Wait()
	close(results)
	success := 0
	for err := range results {
		if err == nil {
			success++
		}
	}
	if success != limit/12 {
		t.Fatalf("successful writes = %d, want %d", success, limit/12)
	}
	var total uint64
	for _, v := range db.VolumeStats() {
		total += v.Size
	}
	if total > limit {
		t.Fatalf("volume bytes = %d, exceeds quota %d", total, limit)
	}
}
