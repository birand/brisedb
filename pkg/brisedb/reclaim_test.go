package brisedb

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
)

func TestReclaimUnusedVolumes(t *testing.T) {
	dir := t.TempDir()
	opts := DBOptions{MaxVolumeSize: 1}
	db, err := NewBriseDB(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if db != nil {
			_ = db.Close()
		}
	})
	s := db.NewSession()
	// Each write rotates to a separate volume. The first becomes unreferenced,
	// the second remains live, and the third is unreferenced but current.
	for _, kv := range [][2]string{{"old", "old"}, {"live", "kept"}, {"current", "last"}} {
		if err := s.Set(kv[0], kv[1]); err != nil {
			t.Fatal(err)
		}
	}
	ids := make(map[string]uint32)
	for _, key := range []string{"old", "live", "current"} {
		addr, _, ok := db.hindex.Get(key)
		if !ok {
			t.Fatalf("missing index entry for %s", key)
		}
		ids[key] = addr.VolumeID
	}
	stats := db.VolumeStats()
	for _, key := range []string{"old", "current"} {
		if err := s.Delete(key); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = nil
	path := func(id uint32) string { return filepath.Join(dir, "volumes", fmt.Sprintf("vol-%06d.data", id)) }
	before := make(map[uint32]int64)
	var want []ReclaimVolume
	for _, volume := range stats {
		info, err := os.Stat(path(volume.VolumeID))
		if err != nil {
			t.Fatal(err)
		}
		before[volume.VolumeID] = info.Size()
		if info.Size() > 0 && volume.VolumeID != ids["live"] && volume.VolumeID != ids["current"] {
			want = append(want, ReclaimVolume{VolumeID: volume.VolumeID, Bytes: uint64(info.Size())})
		}
	}
	sort.Slice(want, func(i, j int) bool { return want[i].VolumeID < want[j].VolumeID })
	if len(want) == 0 {
		t.Fatal("fixture has no reclaimable volume")
	}
	metadata := make(map[string][]byte)
	for _, name := range []string{"index.hash", "wal.log", "vol-registry.json", checkpointStateFile} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		metadata[name] = data
	}
	dry, err := ReclaimUnusedVolumes(dir, false)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if !reflect.DeepEqual(dry, want) {
		t.Fatalf("dry run = %+v, want %+v", dry, want)
	}
	for name, before := range metadata {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || !bytes.Equal(data, before) {
			t.Fatalf("dry run changed %s: %v", name, err)
		}
	}
	for id, size := range before {
		info, err := os.Stat(path(id))
		if err != nil || info.Size() != size {
			t.Fatalf("dry run changed volume %d: info=%v err=%v", id, info, err)
		}
	}
	got, err := ReclaimUnusedVolumes(dir, true)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("apply = %+v, want %+v", got, want)
	}
	for _, candidate := range want {
		if _, err := os.Stat(path(candidate.VolumeID)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("reclaimed volume %d still exists: %v", candidate.VolumeID, err)
		}
	}
	for id := range before {
		if id == ids["old"] {
			continue
		}
		if _, err := os.Stat(path(id)); err != nil {
			t.Fatalf("retained volume %d: %v", id, err)
		}
	}
	db, err = NewBriseDB(dir, opts)
	if err != nil {
		t.Fatalf("reopen after reclaim: %v", err)
	}
	if value, ok := db.NewSession().Get("live"); !ok || value != "kept" {
		t.Fatalf("live value = %q, %v", value, ok)
	}
	if err := db.NewSession().Set("new", "written"); err != nil {
		t.Fatalf("write after reclaim: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = nil
	if err := os.Remove(filepath.Join(dir, "index.hash")); err != nil {
		t.Fatal(err)
	}
	db, err = NewBriseDB(dir, opts)
	if err != nil {
		t.Fatalf("second reopen: %v", err)
	}
	for key, want := range map[string]string{"live": "kept", "new": "written"} {
		if value, ok := db.NewSession().Get(key); !ok || value != want {
			t.Fatalf("%s = %q, %v; want %q", key, value, ok, want)
		}
	}
}

func TestReclaimUnusedVolumesRejectsOpenDatabase(t *testing.T) {
	dir := t.TempDir()
	db, err := NewBriseDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, apply := range []bool{false, true} {
		if _, err := ReclaimUnusedVolumes(dir, apply); !errors.Is(err, ErrDatabaseLocked) {
			t.Fatalf("apply=%v: error = %v, want ErrDatabaseLocked", apply, err)
		}
	}
}
