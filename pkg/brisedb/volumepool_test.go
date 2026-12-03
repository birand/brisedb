package brisedb

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/birand/brisedb/pkg/volumeserver"
)

// newTestPool creates a VolumePool backed by a temp-dir VolumeManager.
func newTestPool(t *testing.T, rf int, remotes ...*volumeserver.Client) *VolumePool {
	t.Helper()
	vm := newTestVM(t, 0)
	pool, err := newVolumePool(vm, remotes, t.TempDir(), rf, 0)
	if err != nil {
		t.Fatalf("newVolumePool: %v", err)
	}
	return pool
}

// newTestVolumeServer starts an httptest server wrapping a fresh VolumeManager.
func newTestVolumeServer(t *testing.T) (*httptest.Server, *VolumeManager) {
	t.Helper()
	vm := newTestVM(t, 0)
	backend := &volumeserver.FuncBackend{
		WriteFn: func(data []byte) (volumeserver.WriteResult, error) {
			addr, err := vm.Write(data)
			return volumeserver.WriteResult{VolumeID: addr.VolumeID, Offset: addr.Offset, Size: addr.Size}, err
		},
		WriteToVolumeFn: func(id uint32, data []byte) (volumeserver.WriteResult, error) {
			addr, err := vm.WriteToVolume(id, data)
			return volumeserver.WriteResult{VolumeID: addr.VolumeID, Offset: addr.Offset, Size: addr.Size}, err
		},
		ReadFn: func(volID uint32, offset, size uint64) ([]byte, error) {
			return vm.Read(NeedleAddr{VolumeID: volID, Offset: offset, Size: size})
		},
		ReadRangeFn: func(volID uint32, offset, size, start, length uint64) ([]byte, error) {
			return vm.ReadRange(NeedleAddr{VolumeID: volID, Offset: offset, Size: size}, start, length)
		},
		OpenBlobFn: func(volID uint32, offset, size uint64) (io.ReadCloser, error) {
			reader, err := vm.OpenBlob(NeedleAddr{VolumeID: volID, Offset: offset, Size: size})
			if err != nil {
				return nil, err
			}
			return io.NopCloser(reader), nil
		},
		SyncVolumeFn: vm.SyncVolume,
		StatsFn:      func() []volumeserver.VolumeStat { return nil },
	}
	ts := httptest.NewServer(volumeserver.New(backend, nil).Handler())
	t.Cleanup(ts.Close)
	return ts, vm
}

func TestFsyncAlwaysWaitsForRemotePayloadBeforeWAL(t *testing.T) {
	vm := newTestVM(t, 0)
	syncStarted := make(chan struct{})
	releaseSync := make(chan struct{})
	backend := &volumeserver.FuncBackend{
		WriteToVolumeFn: func(id uint32, data []byte) (volumeserver.WriteResult, error) {
			addr, err := vm.WriteToVolume(id, data)
			return volumeserver.WriteResult{VolumeID: addr.VolumeID, Offset: addr.Offset, Size: addr.Size}, err
		},
		SyncVolumeFn: func(id uint32) error {
			close(syncStarted)
			<-releaseSync
			return vm.SyncVolume(id)
		},
	}
	remote := httptest.NewServer(volumeserver.New(backend, nil).Handler())
	defer remote.Close()
	db, err := NewBriseDB(t.TempDir(), DBOptions{
		Fsync: FsyncAlways, VolumeServers: []string{remote.URL}, ReplicationFactor: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	done := make(chan struct{})
	var writeErr error
	go func() {
		defer close(done)
		writeErr = db.NewSession().Set("pending-sync", "payload")
	}()
	released := false
	defer func() {
		if !released {
			close(releaseSync)
		}
		<-done
	}()
	select {
	case <-syncStarted:
	case <-done:
		t.Fatalf("write finished before requesting remote sync: %v", writeErr)
	case <-time.After(5 * time.Second):
		t.Fatal("write did not request remote sync")
	}
	wal, err := os.ReadFile(db.walPath)
	if err != nil || bytes.Contains(wal, []byte("pending-sync")) {
		t.Fatalf("write reached WAL before remote sync: %q, %v", wal, err)
	}
	if _, ok := db.NewSession().Get("pending-sync"); ok {
		t.Fatal("write reached the index before remote sync")
	}
	// The deferred release also joins the goroutine on an assertion failure.
	select {
	case <-done:
		t.Fatalf("write returned before remote sync: %v", writeErr)
	default:
	}
	close(releaseSync)
	released = true
	<-done
	if writeErr != nil {
		t.Fatal(writeErr)
	}
	wal, err = os.ReadFile(db.walPath)
	if err != nil || !bytes.Contains(wal, []byte("pending-sync")) {
		t.Fatalf("synced write missing from WAL: %q, %v", wal, err)
	}
}

func TestFsyncAlwaysRejectsLocalSyncFailure(t *testing.T) {
	dir := t.TempDir()
	db, err := NewBriseDB(dir, DBOptions{Fsync: FsyncAlways})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	volume := db.volumes.local.driveCurrent[0]
	originalDrive := volume.drive
	volume.drive = filepath.Join(dir, "missing-drive")
	session := db.NewSession()
	err = session.SetBlobStream("key", bytes.NewReader([]byte("data")), 4, 0)
	volume.drive = originalDrive
	if err == nil {
		t.Fatal("stream append succeeded without syncing its volume directory")
	}
	if _, ok := session.GetBlobMeta("key"); ok {
		t.Fatal("failed sync published the blob")
	}
}

func TestVolumePool_LocalWriteRead(t *testing.T) {
	pool := newTestPool(t, 1)

	data := []byte("local blob")
	addr, err := pool.Write(data)
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	got, err := pool.Read(addr)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if string(got) != string(data) {
		t.Errorf("want %q, got %q", data, got)
	}
}

func TestVolumePool_LocalStreamsDoNotCreateGroups(t *testing.T) {
	vm := newTestVM(t, 1) // Every successful append forces the next stream to rotate.
	pool, err := newVolumePool(vm, nil, t.TempDir(), 1, 0)
	if err != nil {
		t.Fatal(err)
	}

	type entry struct {
		addr NeedleAddr
		data string
	}
	var entries []entry
	stream := func(data string) {
		t.Helper()
		addr, err := pool.WriteStream(bytes.NewBufferString(data), int64(len(data)))
		if err != nil {
			t.Fatalf("WriteStream: %v", err)
		}
		entries = append(entries, entry{addr, data})
	}

	initialGroups, initialNext := len(pool.registry), pool.nextID
	stream("first")
	stream("second")
	if entries[0].addr.VolumeID == entries[1].addr.VolumeID {
		t.Fatal("expected local volume rotation")
	}
	if len(pool.registry) != initialGroups || pool.nextID != initialNext || pool.activeGroup != nil {
		t.Fatal("local streams changed the group registry")
	}
	if _, err := os.Stat(pool.registryPath); !os.IsNotExist(err) {
		t.Fatalf("local streams created registry file: %v", err)
	}

	addr, err := pool.Write([]byte("ordinary"))
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	entries = append(entries, entry{addr, "ordinary"})
	registry, err := os.ReadFile(pool.registryPath)
	if err != nil {
		t.Fatal(err)
	}
	groups, next, active := len(pool.registry), pool.nextID, pool.activeGroup
	stream("after ordinary write")
	if len(pool.registry) != groups || pool.nextID != next || pool.activeGroup != active {
		t.Fatal("local stream changed group state after ordinary write")
	}
	after, err := os.ReadFile(pool.registryPath)
	if err != nil || !bytes.Equal(after, registry) {
		t.Fatalf("local stream changed registry file: %v", err)
	}
	for _, e := range entries {
		got, err := pool.Read(e.addr)
		if err != nil || string(got) != e.data {
			t.Fatalf("Read(%+v) = %q, %v; want %q", e.addr, got, err, e.data)
		}
	}
}

func TestVolumePool_RemoteWriteRead(t *testing.T) {
	ts, _ := newTestVolumeServer(t)
	pool := newTestPool(t, 1, volumeserver.NewClient(ts.URL))

	var addrs []NeedleAddr
	for i := 0; i < 4; i++ {
		data := []byte(fmt.Sprintf("blob-%d", i))
		addr, err := pool.Write(data)
		if err != nil {
			t.Fatalf("Write %d: %v", i, err)
		}
		addrs = append(addrs, addr)
	}

	for i, addr := range addrs {
		got, err := pool.Read(addr)
		if err != nil {
			t.Fatalf("Read %d: %v", i, err)
		}
		want := fmt.Sprintf("blob-%d", i)
		if string(got) != want {
			t.Errorf("entry %d: want %q, got %q", i, want, got)
		}
	}
}

func TestVolumePool_Replication_WritesAllMembers(t *testing.T) {
	ts1, vm1 := newTestVolumeServer(t)
	client1 := volumeserver.NewClient(ts1.URL)

	// ReplicationFactor=2: local primary + 1 remote replica
	pool := newTestPool(t, 2, client1)

	data := []byte("replicated blob")
	addr, err := pool.Write(data)
	if err != nil {
		t.Fatalf("Write: %v", err)
	}

	// Verify readable via pool (uses primary)
	got, err := pool.Read(addr)
	if err != nil {
		t.Fatalf("Read via pool: %v", err)
	}
	if string(got) != string(data) {
		t.Errorf("pool read: want %q, got %q", data, got)
	}

	// Verify the replica also has the data at the same offset
	repData, err := vm1.Read(NeedleAddr{VolumeID: addr.VolumeID, Offset: addr.Offset, Size: addr.Size})
	if err != nil {
		t.Fatalf("Read from replica directly: %v", err)
	}
	if string(repData) != string(data) {
		t.Errorf("replica direct read: want %q, got %q", data, repData)
	}
}

func TestVolumePool_Replication_Failover(t *testing.T) {
	ts1, _ := newTestVolumeServer(t)
	client1 := volumeserver.NewClient(ts1.URL)

	// ReplicationFactor=2: local primary + 1 remote replica
	pool := newTestPool(t, 2, client1)

	data := []byte("failover blob")
	addr, err := pool.Write(data)
	if err != nil {
		t.Fatalf("Write: %v", err)
	}

	// Kill the local primary by closing its volumes
	pool.local.Close()

	// Read should fail over to the remote replica
	got, err := pool.Read(addr)
	if err != nil {
		t.Fatalf("Read after primary failure: %v", err)
	}
	if string(got) != string(data) {
		t.Errorf("failover read: want %q, got %q", data, got)
	}
	part, err := pool.readRange(addr, 2, 3)
	if err != nil || string(part) != "ilo" {
		t.Fatalf("failover range read = %q, error = %v, want ilo", part, err)
	}
}

func TestVolumePool_ReplicasWithBadChecksumAreSkipped(t *testing.T) {
	ts, replica := newTestVolumeServer(t)
	pool := newTestPool(t, 2, volumeserver.NewClient(ts.URL))
	addr, err := pool.Write([]byte("good"))
	if err != nil {
		t.Fatal(err)
	}
	if addr.Checksum == 0 {
		t.Fatal("write did not record a checksum")
	}
	corrupt := func(manager *VolumeManager) {
		t.Helper()
		v, err := manager.volumeForRead(addr.VolumeID)
		if err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile(v.path, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.WriteAt([]byte("evil"), int64(addr.Offset+8)); err != nil {
			t.Fatal(err)
		}
	}
	corrupt(pool.local)
	if got, err := pool.Read(addr); err != nil || string(got) != "good" {
		t.Fatalf("failover read = %q, error = %v, want good", got, err)
	}
	stream, err := pool.openBlob(context.Background(), addr)
	if err != nil {
		t.Fatal(err)
	}
	staged, ok := stream.(stagedBlob)
	if !ok {
		stream.Close()
		t.Fatal("download did not fail over to the remote copy")
	}
	data, err := io.ReadAll(stream)
	if closeErr := stream.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil || string(data) != "good" {
		t.Fatalf("downloaded blob = %q, error = %v, want good", data, err)
	}
	if _, err := os.Stat(staged.Name()); !os.IsNotExist(err) {
		t.Fatalf("temporary download file remains: %v", err)
	}
	corrupt(replica)
	if got, err := pool.Read(addr); err == nil {
		t.Fatalf("all copies are corrupt, read returned %q", got)
	}
	if stream, err := pool.openBlob(context.Background(), addr); err == nil {
		stream.Close()
		t.Fatal("a corrupt copy was returned for download")
	}
}

func TestVolumePool_ConcurrentReplicatedWritesFailOver(t *testing.T) {
	ts, _ := newTestVolumeServer(t)
	pool := newTestPool(t, 2, volumeserver.NewClient(ts.URL))

	type result struct {
		addr NeedleAddr
		data string
		err  error
	}
	const writers = 24
	results := make(chan result, writers)
	start := make(chan struct{})
	for i := 0; i < writers; i++ {
		go func(i int) {
			<-start
			data := fmt.Sprintf("blob-%02d", i)
			addr, err := pool.Write([]byte(data))
			results <- result{addr, data, err}
		}(i)
	}
	close(start)
	written := make([]result, 0, writers)
	for i := 0; i < writers; i++ {
		r := <-results
		if r.err != nil {
			t.Error(r.err)
			continue
		}
		written = append(written, r)
	}

	if err := pool.local.Close(); err != nil {
		t.Fatal(err)
	}
	for _, r := range written {
		got, err := pool.Read(r.addr)
		if err != nil || string(got) != r.data {
			t.Fatalf("failover at %+v = %q, error = %v, want %q", r.addr, got, err, r.data)
		}
	}
}

func TestVolumePool_ReplicaOffsetMismatchSealsGroup(t *testing.T) {
	ts, replica := newTestVolumeServer(t)
	pool := newTestPool(t, 2, volumeserver.NewClient(ts.URL))
	first, err := pool.Write([]byte("first"))
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a replica that accepted an extra append to the active group.
	if _, err := replica.WriteToVolume(first.VolumeID, []byte("extra")); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Write([]byte("rejected")); err == nil {
		t.Fatal("write accepted a replica offset mismatch")
	}
	next, err := pool.Write([]byte("next"))
	if err != nil {
		t.Fatal(err)
	}
	if next.VolumeID == first.VolumeID {
		t.Fatalf("write reused the divergent volume group %d", next.VolumeID)
	}
	if err := pool.local.Close(); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		addr NeedleAddr
		want string
	}{{first, "first"}, {next, "next"}} {
		if got, err := pool.Read(item.addr); err != nil || string(got) != item.want {
			t.Fatalf("failover at %+v = %q, error = %v, want %q", item.addr, got, err, item.want)
		}
	}
}

func TestVolumePool_RegistryPersistence(t *testing.T) {
	dir := t.TempDir()
	vm := newTestVM(t, 0)

	pool, err := newVolumePool(vm, nil, dir, 1, 0)
	if err != nil {
		t.Fatalf("newVolumePool: %v", err)
	}

	data := []byte("persist-me")
	addr, err := pool.Write(data)
	if err != nil {
		t.Fatalf("Write: %v", err)
	}

	pool2, err := newVolumePool(vm, nil, dir, 1, 0)
	if err != nil {
		t.Fatalf("reload newVolumePool: %v", err)
	}

	got, err := pool2.Read(addr)
	if err != nil {
		t.Fatalf("Read after reload: %v", err)
	}
	if string(got) != string(data) {
		t.Errorf("want %q, got %q", data, got)
	}
}
