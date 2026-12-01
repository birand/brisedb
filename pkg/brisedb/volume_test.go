package brisedb

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

// helper: open a VolumeManager with a tiny rotation threshold.
func newTestVM(t *testing.T, maxSize uint64, extraDrives ...string) *VolumeManager {
	t.Helper()
	primary := filepath.Join(t.TempDir(), "volumes")
	drives := append([]string{primary}, extraDrives...)
	vm, err := newVolumeManager(drives, maxSize)
	if err != nil {
		t.Fatalf("newVolumeManager: %v", err)
	}
	t.Cleanup(func() { vm.Close() })
	return vm
}

func TestVolumeManager_WriteRead(t *testing.T) {
	vm := newTestVM(t, 0) // default size limit

	for i := 0; i < 10; i++ {
		data := []byte(fmt.Sprintf("value-%d", i))
		addr, err := vm.Write(data)
		if err != nil {
			t.Fatalf("Write %d: %v", i, err)
		}
		got, err := vm.Read(addr)
		if err != nil {
			t.Fatalf("Read %d: %v", i, err)
		}
		if string(got) != string(data) {
			t.Errorf("want %q, got %q", data, got)
		}
	}
}

func TestNewDatabaseUsesPrivateStoragePermissions(t *testing.T) {
	root := t.TempDir()
	dir, drive := filepath.Join(root, "db"), filepath.Join(root, "extra")
	db, err := NewBriseDB(dir, DBOptions{ExtraDrives: []string{drive}})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.NewSession().Set("key", "value"); err != nil {
		t.Fatal(err)
	}
	if err := db.Compact(); err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, volume := range db.VolumeStats() {
		paths = append(paths, volume.Path)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	paths = append(paths, dir, drive, filepath.Join(dir, "volumes"),
		filepath.Join(dir, "wal.log"), filepath.Join(dir, "index.hash"),
		filepath.Join(dir, "vol-registry.json"), filepath.Join(dir, checkpointStateFile))
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got&0077 != 0 {
			t.Errorf("%s has permissions %04o, want owner-only access", path, got)
		}
	}
}

func TestVolumeReadRejectsAddressWithWrongSize(t *testing.T) {
	vm := newTestVM(t, 0)
	addr, err := vm.Write([]byte("value"))
	if err != nil {
		t.Fatal(err)
	}
	addr.Size = 128 << 10
	if _, err := vm.Read(addr); err == nil {
		t.Fatal("volume read accepted a size different from the record header")
	}
}

func TestKeyLengthLimitPreservesIndex(t *testing.T) {
	_, session, cleanup := setupTestDB(t)
	defer cleanup()
	key := strings.Repeat("k", MaxKeyBytes)
	if err := session.Set(key, "kept"); err != nil {
		t.Fatal(err)
	}
	if err := session.Set(key+"x", "rejected"); err == nil {
		t.Fatal("accepted a key beyond the encoded length limit")
	}
	keys, err := session.Keys("*")
	if err != nil || len(keys) != 1 || keys[0] != key {
		t.Fatalf("index after rejected key: %d keys, error = %v", len(keys), err)
	}
}

func TestReadBlobAtDoesNotCacheEntireBlob(t *testing.T) {
	db, err := NewBriseDB(t.TempDir(), DBOptions{CacheSize: 2 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	session := db.NewSession()
	payload := make([]byte, 1<<20)
	copy(payload[len(payload)-4:], "tail")
	if err := session.SetBlob("large", payload, 0); err != nil {
		t.Fatal(err)
	}
	meta, ok := session.GetBlobMeta("large")
	if !ok {
		t.Fatal("missing blob metadata")
	}
	got, err := session.ReadBlobAt(meta.Addr, int64(len(payload)-4), 100)
	if err != nil || string(got) != "tail" {
		t.Fatalf("range = %q, error = %v, want tail", got, err)
	}
	if stats := db.CacheStats(); stats.Entries != 0 {
		t.Fatalf("partial read populated the full-blob cache: %+v", stats)
	}
}

func TestStreamedBlobChecksumSurvivesCompactionAndRecovery(t *testing.T) {
	dir := t.TempDir()
	db, err := NewBriseDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	session := db.NewSession()
	if err := session.SetBlobStream("stream", strings.NewReader("good"), 4, 0); err != nil {
		t.Fatal(err)
	}
	before, ok := session.GetBlobMeta("stream")
	if !ok || before.Addr.Checksum == 0 {
		t.Fatal("missing checksum for streamed blob")
	}
	if err := db.Compact(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "index.hash")); err != nil {
		t.Fatal(err)
	}
	recovered, err := NewBriseDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.Close()
	reader := recovered.NewSession()
	after, ok := reader.GetBlobMeta("stream")
	if !ok || before.Addr != after.Addr {
		t.Fatalf("recovered address = %+v, want %+v", after.Addr, before.Addr)
	}
	if got, err := reader.ReadBlobAt(after.Addr, 0, -1); err != nil || string(got) != "good" {
		t.Fatalf("recovered blob = %q, error = %v, want good", got, err)
	}
}

func TestHashIndexReadsLegacyAndChecksummedEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.hash")
	old, err := openHashIndex(path, 8)
	if err != nil {
		t.Fatal(err)
	}
	legacy := NeedleAddr{VolumeID: 1, Size: 4}
	if err := old.Set("legacy", legacy, 0); err != nil {
		old.Close()
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteAt([]byte(hiLegacyMagic+"\x01\x00\x00\x00"), 0)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	index, err := openHashIndex(path, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	checksummed := NeedleAddr{VolumeID: 1, Offset: 12, Size: 4, Checksum: 1}
	if err := index.Set("new", checksummed, 0); err != nil {
		t.Fatal(err)
	}
	got := make(map[string]NeedleAddr)
	err = index.ForEach(time.Now(), func(key string, addr NeedleAddr, _ int64) bool {
		got[key] = addr
		return true
	})
	if err != nil || len(got) != 2 || got["legacy"] != legacy || got["new"] != checksummed {
		t.Fatalf("mixed index = %+v, error = %v", got, err)
	}
}

func TestVolume_FailedStreamPreservesAppendPosition(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "volume.data")
	v, err := openVolume(0, dir, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { v.close() }()

	first, err := v.write([]byte("first"))
	if err != nil {
		t.Fatal(err)
	}
	wantOffset := v.size()
	interrupted := errors.New("upload interrupted")
	for _, tc := range []struct {
		name string
		r    io.Reader
		size int64
	}{
		{"short stream", strings.NewReader("blob"), 6},
		{"long stream", strings.NewReader("blob"), 2},
		{"negative size", strings.NewReader("blob"), -1},
		{"reader error", io.MultiReader(strings.NewReader("blob"), iotest.ErrReader(interrupted)), 6},
	} {
		if _, err := v.writeStream(tc.r, tc.size); err == nil {
			t.Fatalf("writeStream accepted %s", tc.name)
		}
		info, err := v.f.Stat()
		if err != nil {
			t.Fatal(err)
		}
		if uint64(info.Size()) != wantOffset {
			t.Fatalf("after %s, file size = %d, want %d", tc.name, info.Size(), wantOffset)
		}
	}

	next, err := v.writeStream(strings.NewReader("next"), 4)
	if err != nil {
		t.Fatal(err)
	}
	if next.Offset != wantOffset {
		t.Fatalf("next record offset = %d, want %d", next.Offset, wantOffset)
	}
	if err := v.close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := openVolume(0, dir, path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.close()
	for _, record := range []struct {
		addr NeedleAddr
		want string
	}{{first, "first"}, {next, "next"}} {
		got, err := reopened.read(record.addr)
		if err != nil || string(got) != record.want {
			t.Fatalf("reopened read at %d = %q, %v; want %q", record.addr.Offset, got, err, record.want)
		}
	}
}

func TestVolumeManager_VolumeRotation(t *testing.T) {
	// Set max size so small that every write triggers a new volume.
	// Each entry is [8-byte header + payload]; payload is 5 bytes → 13 bytes total.
	// Threshold = 10 bytes forces rotation after the first write.
	vm := newTestVM(t, 10)

	addrs := make([]NeedleAddr, 5)
	for i := range addrs {
		data := []byte(fmt.Sprintf("hello"))
		addr, err := vm.Write(data)
		if err != nil {
			t.Fatalf("Write %d: %v", i, err)
		}
		addrs[i] = addr
	}

	// Each write should have gone into a different volume (IDs 0..4)
	seen := map[uint32]bool{}
	for _, a := range addrs {
		seen[a.VolumeID] = true
	}
	if len(seen) < 2 {
		t.Errorf("expected multiple volume IDs due to rotation, got %v", seen)
	}

	// All values must still be readable
	for i, addr := range addrs {
		got, err := vm.Read(addr)
		if err != nil {
			t.Fatalf("Read %d: %v", i, err)
		}
		if string(got) != "hello" {
			t.Errorf("entry %d: want hello, got %q", i, got)
		}
	}
}

func TestVolumeManager_MultipleDrives(t *testing.T) {
	drive2 := t.TempDir()
	vm := newTestVM(t, 0, drive2)

	const n = 20
	addrs := make([]NeedleAddr, n)
	for i := range addrs {
		data := []byte(fmt.Sprintf("val-%d", i))
		addr, err := vm.Write(data)
		if err != nil {
			t.Fatalf("Write %d: %v", i, err)
		}
		addrs[i] = addr
	}

	// With 2 drives, volumes should be spread across both drives
	stats := vm.Stats()
	drives := map[string]bool{}
	for _, s := range stats {
		drives[s.Drive] = true
	}
	if len(drives) < 2 {
		t.Errorf("expected writes on 2 drives, only saw: %v", drives)
	}

	// All values must be readable
	for i, addr := range addrs {
		got, err := vm.Read(addr)
		if err != nil {
			t.Fatalf("Read %d: %v", i, err)
		}
		if string(got) != fmt.Sprintf("val-%d", i) {
			t.Errorf("entry %d: want val-%d, got %q", i, i, got)
		}
	}
}

func TestVolumeManager_Persistence(t *testing.T) {
	dir := t.TempDir()
	primary := filepath.Join(dir, "volumes")

	// Write data then close
	vm1, err := newVolumeManager([]string{primary}, 0)
	if err != nil {
		t.Fatalf("open vm1: %v", err)
	}
	addr, err := vm1.Write([]byte("persistent"))
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	vm1.Close()

	// Reopen and read
	vm2, err := newVolumeManager([]string{primary}, 0)
	if err != nil {
		t.Fatalf("open vm2: %v", err)
	}
	defer vm2.Close()

	got, err := vm2.Read(addr)
	if err != nil {
		t.Fatalf("Read after reopen: %v", err)
	}
	if string(got) != "persistent" {
		t.Errorf("want persistent, got %q", got)
	}
}

func TestVolumeManager_Stats(t *testing.T) {
	vm := newTestVM(t, 0)

	vm.Write([]byte("a"))
	vm.Write([]byte("bb"))

	stats := vm.Stats()
	if len(stats) == 0 {
		t.Fatal("expected at least one volume in stats")
	}
	for _, s := range stats {
		if s.Size == 0 {
			t.Errorf("volume %d has zero size in stats", s.VolumeID)
		}
		if _, err := os.Stat(s.Path); err != nil {
			t.Errorf("volume file %s not found: %v", s.Path, err)
		}
	}
}

func TestDBOptions_ExtraDrives(t *testing.T) {
	drive1 := t.TempDir()
	drive2 := t.TempDir()

	db, err := NewBriseDB(t.TempDir(), DBOptions{
		ExtraDrives:   []string{drive1, drive2},
		MaxVolumeSize: 10, // tiny threshold to force rotation
	})
	if err != nil {
		t.Fatalf("NewBriseDB: %v", err)
	}
	defer db.Close()

	s := db.NewSession()
	for i := 0; i < 30; i++ {
		if err := s.Set(fmt.Sprintf("k%d", i), fmt.Sprintf("v%d", i)); err != nil {
			t.Fatalf("Set %d: %v", i, err)
		}
	}

	// Verify all values are readable
	for i := 0; i < 30; i++ {
		key := fmt.Sprintf("k%d", i)
		want := fmt.Sprintf("v%d", i)
		val, ok := s.Get(key)
		if !ok || val != want {
			t.Errorf("Get %s: want %q, got %q (ok=%v)", key, want, val, ok)
		}
	}

	// Verify volumes exist across multiple drives
	stats := db.VolumeStats()
	drivesSeen := map[string]bool{}
	for _, vi := range stats {
		drivesSeen[vi.Drive] = true
	}
	if len(drivesSeen) < 2 {
		t.Errorf("expected writes on ≥2 drives, got %v", drivesSeen)
	}
}

func TestDBOptions_Persistence_MultipleDrives(t *testing.T) {
	dataDir := t.TempDir()
	drive2 := t.TempDir()

	db, err := NewBriseDB(dataDir, DBOptions{ExtraDrives: []string{drive2}})
	if err != nil {
		t.Fatalf("NewBriseDB: %v", err)
	}
	s := db.NewSession()
	s.Set("foo", "bar")
	s.Set("baz", "qux")
	db.Close()

	// Reopen with same drives
	db2, err := NewBriseDB(dataDir, DBOptions{ExtraDrives: []string{drive2}})
	if err != nil {
		t.Fatalf("NewBriseDB reload: %v", err)
	}
	defer db2.Close()

	s2 := db2.NewSession()
	for _, tc := range []struct{ k, v string }{{"foo", "bar"}, {"baz", "qux"}} {
		val, ok := s2.Get(tc.k)
		if !ok || val != tc.v {
			t.Errorf("after reload: Get %s = (%q, %v), want (%q, true)", tc.k, val, ok, tc.v)
		}
	}
}
