package brisedb

import (
	"testing"
	"time"
)

func TestStorageStatsTracksLiveAndReclaimableBytes(t *testing.T) {
	db, session, cleanup := setupTestDB(t)
	defer cleanup()

	check := func(stage string, volume, live, reclaimable uint64) {
		t.Helper()
		stats, err := db.StorageStats()
		if err != nil {
			t.Fatalf("%s: StorageStats: %v", stage, err)
		}
		if stats.VolumeBytes != volume || stats.LiveBytes != live || stats.ReclaimableBytes != reclaimable {
			t.Fatalf("%s: got volume=%d live=%d reclaimable=%d; want %d, %d, %d", stage,
				stats.VolumeBytes, stats.LiveBytes, stats.ReclaimableBytes, volume, live, reclaimable)
		}
	}

	check("empty", 0, 0, 0)
	if err := session.Set("a", "abc"); err != nil {
		t.Fatal(err)
	}
	check("insert", 11, 11, 0) // eight-byte record header plus payload
	if err := session.Set("a", "hello"); err != nil {
		t.Fatal(err)
	}
	check("overwrite", 24, 13, 11)
	if err := session.Set("b", "xy"); err != nil {
		t.Fatal(err)
	}
	check("second key", 34, 23, 11)
	if err := session.Delete("a"); err != nil {
		t.Fatal(err)
	}
	check("delete", 34, 10, 24)
}

func TestStorageStatsPersistReusesPayload(t *testing.T) {
	db, session, cleanup := setupTestDB(t)
	defer cleanup()

	if err := session.SetEX("key", "value", time.Minute); err != nil {
		t.Fatal(err)
	}
	before, err := db.StorageStats()
	if err != nil {
		t.Fatal(err)
	}
	if !session.Persist("key") {
		t.Fatal("Persist did not remove the expiry")
	}
	after, err := db.StorageStats()
	if err != nil {
		t.Fatal(err)
	}
	if before.VolumeBytes != 13 || before.LiveBytes != 13 || before.ReclaimableBytes != 0 {
		t.Fatalf("before Persist: unexpected stats %+v", before)
	}
	if after.VolumeBytes != before.VolumeBytes || after.LiveBytes != before.LiveBytes || after.ReclaimableBytes != before.ReclaimableBytes {
		t.Fatalf("Persist changed storage stats: before %+v, after %+v", before, after)
	}
}
