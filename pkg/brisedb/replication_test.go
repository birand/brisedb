package brisedb

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

func TestApplyReplicationSnapshotEntryReusesMatchingPayload(t *testing.T) {
	db, session, cleanup := setupTestDB(t)
	defer cleanup()
	expires := time.Now().Add(time.Hour).UnixNano()
	entry := walEntry{Type: "SET", Key: "key", Data: []byte{0, 1, 255}, ExpiresAt: expires}
	encode := func() []byte {
		t.Helper()
		data, err := json.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	measure := func() (NeedleAddr, int64, uint64, int64) {
		t.Helper()
		addr, expiry, ok := db.hindex.Get("key")
		if !ok {
			t.Fatal("key missing from index")
		}
		stats, err := db.StorageStats()
		if err != nil {
			t.Fatal(err)
		}
		wal, err := db.walFile.Stat()
		if err != nil {
			t.Fatal(err)
		}
		return addr, expiry, stats.VolumeBytes, wal.Size()
	}
	if err := db.ApplyReplicationSnapshotEntry(encode()); err != nil {
		t.Fatal(err)
	}
	addr, _, volumeBytes, walBytes := measure()
	if err := db.ApplyReplicationSnapshotEntry(encode()); err != nil {
		t.Fatal(err)
	}
	gotAddr, gotExpiry, gotVolume, gotWAL := measure()
	if gotAddr != addr || gotExpiry != expires || gotVolume != volumeBytes || gotWAL != walBytes {
		t.Fatalf("matching snapshot changed storage: addr %v -> %v, expiry %d, volume %d -> %d, WAL %d -> %d", addr, gotAddr, gotExpiry, volumeBytes, gotVolume, walBytes, gotWAL)
	}

	entry.ExpiresAt = expires + int64(time.Hour)
	if err := db.ApplyReplicationSnapshotEntry(encode()); err != nil {
		t.Fatal(err)
	}
	gotAddr, gotExpiry, gotVolume, gotWAL = measure()
	if gotAddr != addr || gotExpiry != entry.ExpiresAt || gotVolume != volumeBytes || gotWAL <= walBytes {
		t.Fatalf("expiry update: addr %v -> %v, expiry %d, volume %d -> %d, WAL %d -> %d", addr, gotAddr, gotExpiry, volumeBytes, gotVolume, walBytes, gotWAL)
	}

	entry.Data = []byte{0, 2, 255}
	if err := db.ApplyReplicationSnapshotEntry(encode()); err != nil {
		t.Fatal(err)
	}
	gotAddr, gotExpiry, gotVolume, _ = measure()
	if gotAddr == addr || gotExpiry != entry.ExpiresAt || gotVolume <= volumeBytes {
		t.Fatalf("changed payload: addr %v -> %v, expiry %d, volume %d -> %d", addr, gotAddr, gotExpiry, volumeBytes, gotVolume)
	}
	if got, ok := session.Get("key"); !ok || got != string(entry.Data) {
		t.Fatalf("changed value = %q, present = %t", got, ok)
	}
}

func TestReplicationWALFailurePreservesPreviousValue(t *testing.T) {
	db, session, cleanup := setupTestDB(t)
	defer cleanup()
	if err := db.ApplyReplicationEntry([]byte(`{"Type":"SET","Key":"key","Value":"kept"}`)); err != nil {
		t.Fatal(err)
	}
	if err := db.walFile.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.ApplyReplicationEntry([]byte(`{"Type":"SET","Key":"key","Value":"next"}`)); err == nil {
		t.Fatal("replication acknowledged a WAL write failure")
	}
	if got, ok := session.Get("key"); !ok || got != "kept" {
		t.Fatalf("replica after failed WAL write = %q, present = %t", got, ok)
	}
}

func TestReplicationConcurrentWritesPreserveKeyOrder(t *testing.T) {
	primary, session, closePrimary := setupTestDB(t)
	defer closePrimary()
	replica, replicaSession, closeReplica := setupTestDB(t)
	defer closeReplica()

	const writers = 32
	entries := make(chan []byte, writers)
	primary.Replication().Register(entries)
	defer primary.Replication().Unregister(entries)
	start := make(chan struct{})
	results := make(chan error, writers)
	for i := 0; i < writers; i++ {
		go func(i int) {
			<-start
			writer := primary.NewSession()
			if i%2 == 0 {
				writer.BeginTransaction()
			}
			err := writer.Set("shared", fmt.Sprint(i))
			if err == nil && i%2 == 0 {
				err = writer.CommitTransaction()
			}
			results <- err
		}(i)
	}
	close(start)
	for i := 0; i < writers; i++ {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if got := len(entries); got != writers {
		t.Fatalf("received %d replication entries, want %d", got, writers)
	}
	for i := 0; i < writers; i++ {
		if err := replica.ApplyReplicationEntry(<-entries); err != nil {
			t.Fatal(err)
		}
	}
	want, primaryOK := session.Get("shared")
	got, replicaOK := replicaSession.Get("shared")
	if !primaryOK || !replicaOK || got != want {
		t.Fatalf("replica = %q, present = %t; primary = %q, present = %t", got, replicaOK, want, primaryOK)
	}
}

func TestPersistReplicationRestoresLocallyExpiredKey(t *testing.T) {
	primary, writer, closePrimary := setupTestDB(t)
	defer closePrimary()
	replica, reader, closeReplica := setupTestDB(t)
	defer closeReplica()
	if err := writer.SetEX("key", "value", time.Hour); err != nil {
		t.Fatal(err)
	}
	updates := make(chan []byte, 1)
	primary.Replication().Register(updates)
	defer primary.Replication().Unregister(updates)
	if err := replica.ApplyReplicationEntry([]byte(`{"Type":"SET","Key":"key","Value":"value","ExpiresAt":1}`)); err != nil {
		t.Fatal(err)
	}
	replica.evictExpired()
	if removed, err := writer.PersistWithError("key"); err != nil || !removed {
		t.Fatalf("PERSIST = %t, %v", removed, err)
	}
	select {
	case entry := <-updates:
		if err := replica.ApplyReplicationEntry(entry); err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatal("PERSIST produced no replication update")
	}
	if got, ok := reader.Get("key"); !ok || got != "value" || reader.TTL("key") != -1 {
		t.Fatalf("replica value = %q, present = %t, TTL = %d", got, ok, reader.TTL("key"))
	}
}

func TestReplicationManager_FanoutAndRegister(t *testing.T) {
	rm := newReplicationManager()

	ch1 := make(chan []byte, 10)
	ch2 := make(chan []byte, 10)
	rm.Register(ch1)
	rm.Register(ch2)

	if rm.count() != 2 {
		t.Fatalf("want 2 replicas, got %d", rm.count())
	}

	rm.fanout([]byte("hello"))

	for i, ch := range []chan []byte{ch1, ch2} {
		select {
		case got := <-ch:
			if string(got) != "hello" {
				t.Errorf("ch%d: want hello, got %s", i+1, got)
			}
		default:
			t.Errorf("ch%d: no message received", i+1)
		}
	}
}

func TestReplicationManager_Unregister(t *testing.T) {
	rm := newReplicationManager()
	ch := make(chan []byte, 10)
	rm.Register(ch)
	rm.Unregister(ch)

	rm.fanout([]byte("msg"))
	select {
	case <-ch:
		t.Error("received message after Unregister")
	default:
	}
}

func TestReplicationManager_DisconnectsSlowReplica(t *testing.T) {
	rm := newReplicationManager()
	slow := make(chan []byte, 1)
	fast := make(chan []byte, 2)
	stale := rm.Register(slow)
	rm.Register(fast)
	rm.fanout([]byte("first"))

	// fanout must not block
	done := make(chan struct{})
	go func() {
		rm.fanout([]byte("second"))
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("fanout blocked on slow replica")
	}
	select {
	case <-stale:
	default:
		t.Fatal("slow replica was not signaled")
	}
	if rm.count() != 1 {
		t.Fatal("slow replica was not removed")
	}
	if len(fast) != 2 {
		t.Fatalf("fast replica received %d entries, want 2", len(fast))
	}
}

func TestSnapshot(t *testing.T) {
	walPath := t.TempDir()
	db, err := NewBriseDB(walPath)
	if err != nil {
		t.Fatalf("NewBriseDB: %v", err)
	}
	defer db.Close()

	s := db.NewSession()
	s.Set("a", "1")
	s.Set("b", "2")
	s.SetEX("dead", "x", 50*time.Millisecond)
	time.Sleep(60 * time.Millisecond)

	entries := db.Snapshot()
	if len(entries) != 2 {
		t.Fatalf("snapshot: want 2 entries (excluding expired), got %d", len(entries))
	}
}

func TestBeginReplicationReportsUnreadableSnapshot(t *testing.T) {
	db, session, cleanup := setupTestDB(t)
	defer cleanup()
	if err := session.Set("present", "value"); err != nil {
		t.Fatal(err)
	}
	if err := db.volumes.Close(); err != nil {
		t.Fatal(err)
	}
	updates := make(chan []byte, 1)
	defer db.Replication().Unregister(updates)
	if _, _, err := db.BeginReplication(updates); err == nil {
		t.Fatal("unreadable snapshot was accepted")
	}
}

func TestApplyReplicationEntry(t *testing.T) {
	srcPath := t.TempDir()
	dstPath := t.TempDir()

	src, err := NewBriseDB(srcPath)
	if err != nil {
		t.Fatalf("src NewBriseDB: %v", err)
	}
	defer src.Close()

	dst, err := NewBriseDB(dstPath)
	if err != nil {
		t.Fatalf("dst NewBriseDB: %v", err)
	}
	defer dst.Close()

	src.NewSession().Set("k", "v")

	for _, entry := range src.Snapshot() {
		if err := dst.ApplyReplicationEntry(entry); err != nil {
			t.Fatalf("ApplyReplicationEntry: %v", err)
		}
	}

	val, ok := dst.NewSession().Get("k")
	if !ok || val != "v" {
		t.Errorf("replica: want v, got %q (found=%v)", val, ok)
	}
}
