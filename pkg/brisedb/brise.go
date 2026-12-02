package brisedb

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/birand/brisedb/internal/dblock"
	"github.com/birand/brisedb/pkg/volumeserver"
)

// FsyncMode controls when the WAL flusher calls fsync after writing.
type FsyncMode int

const (
	// FsyncEverySec syncs the WAL to disk at most once per second (default).
	// Recent writes can be lost on a crash before the next sync.
	FsyncEverySec FsyncMode = iota

	// FsyncAlways syncs new payloads on all volume copies before their
	// addresses are committed to the WAL, then syncs each WAL batch.
	FsyncAlways

	// FsyncNo never calls fsync. The OS flushes at its own discretion.
	// Fastest; a crash can lose any unflushed writes.
	FsyncNo
)

/* Map string:string */
type Map = map[string]string

// walEntry is the on-disk format for WAL records.
// Value and Data are never written to the WAL file; they are only populated when entries
// are sent over the replication stream (snapshot + live fanout).
type walEntry struct {
	Type      string
	Key       string
	Value     string     `json:",omitempty"` // replication only
	Data      []byte     `json:",omitempty"` // replication only, base64-encoded by JSON
	VolumeID  uint32     `json:",omitempty"`
	Offset    uint64     `json:",omitempty"`
	Size      uint64     `json:",omitempty"`
	Checksum  uint64     `json:",omitempty"`
	ExpiresAt int64      `json:",omitempty"` // Unix nanoseconds; 0 = no expiry
	Entries   []walEntry `json:",omitempty"` // transaction WAL record
}

func walSet(key string, addr NeedleAddr, expiresAt int64) walEntry {
	return walEntry{
		Type: "SET", Key: key, VolumeID: addr.VolumeID, Offset: addr.Offset,
		Size: addr.Size, Checksum: addr.Checksum, ExpiresAt: expiresAt,
	}
}

func (op walEntry) needleAddr() NeedleAddr {
	return NeedleAddr{VolumeID: op.VolumeID, Offset: op.Offset, Size: op.Size, Checksum: op.Checksum}
}

// walMsg is a request sent to the WAL flusher goroutine.
// Normal writes set data; Compact swaps set newFile (data is nil).
type walMsg struct {
	data    []byte   // serialised WAL line (including trailing newline)
	newFile *os.File // non-nil: install this temporary WAL after flushing pending data
	done    chan error
}

// BriseDB encapsulates shared database state. Thread-safe.
// Transaction state lives in Session — one per connection.
type BriseDB struct {
	dataLock     *dblock.Lock
	mu           keyedMutex                      // sharded per-key RWMutex (64 shards)
	hindex       *hashIndex                      // persistent on-disk hash index (key → NeedleAddr)
	expiry       [numShards]map[string]time.Time // TTL cache; shard i protected by mu.shards[i]
	pubsub       *PubSub
	replication  *replicationManager
	volumes      *VolumePool
	walFile      *os.File
	walPath      string
	walLifecycle sync.Mutex    // serializes compaction with Close
	walCh        chan walMsg   // WAL write requests; consumed by walFlusher goroutine
	walDone      chan struct{} // closed by walFlusher after it drains and exits
	walErr       atomic.Pointer[walError]
	stopCh       chan struct{}
	evictionDone chan struct{}
	fsyncMode    FsyncMode
}

type walError struct{ err error }

// ErrDatabaseLocked indicates another open database owns the data directory.
var ErrDatabaseLocked = dblock.ErrLocked

// DBOptions configures optional behaviour of NewBriseDB.
type DBOptions struct {
	// ExtraDrives lists additional local directories for volume files.
	// The primary drive is always dataDir/volumes.
	ExtraDrives []string

	// MaxVolumeSize is the maximum size in bytes of a single volume file
	// before a new one is created. 0 means DefaultMaxVolumeSize (2 GiB).
	MaxVolumeSize uint64
	// MaxStorageBytes caps physical volume bytes across the local drives.
	// Zero leaves volume storage unlimited.
	MaxStorageBytes uint64

	// VolumeServers is an optional list of remote HTTP volume server base URLs
	// (e.g. "http://10.0.0.2:8081"). When set, blob writes are distributed
	// across local drives and remote servers in round-robin order.
	VolumeServers []string
	// VolumeToken authenticates requests to the configured volume servers.
	VolumeToken string
	// VolumeTLSConfig configures trust for HTTPS volume servers.
	VolumeTLSConfig *tls.Config

	// ReplicationFactor controls how many copies of each blob are stored
	// across the available backends. 1 = no replication (default).
	// Must be ≤ len(VolumeServers) + 1 (local counts as one backend).
	ReplicationFactor int

	// CacheSize is the maximum number of bytes to hold in the in-memory
	// LRU read cache. 0 disables caching (default).
	// Example: 256 * 1024 * 1024 for a 256 MiB cache.
	CacheSize uint64

	// Fsync controls when the WAL flusher calls fsync after writing.
	// Default (zero value) is FsyncEverySec.
	Fsync FsyncMode
}

// NewBriseDB opens (or creates) the database at dataDir.
// The WAL is stored at dataDir/wal.log; volume files at dataDir/volumes/
// and any ExtraDrives specified in opts.
func NewBriseDB(dataDir string, opts ...DBOptions) (*BriseDB, error) {
	if err := makeDurableDir(dataDir); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	lock, err := dblock.Acquire(dataDir)
	if err != nil {
		return nil, err
	}
	db, err := openLockedDatabase(dataDir, lock, opts...)
	if err != nil {
		lock.Close()
	}
	return db, err
}

// openLockedDatabase takes ownership of lock only on success.
func openLockedDatabase(dataDir string, lock *dblock.Lock, opts ...DBOptions) (*BriseDB, error) {
	var opt DBOptions
	if len(opts) > 0 {
		opt = opts[0]
	}

	walPath := filepath.Join(dataDir, "wal.log")
	walFile, err := os.OpenFile(walPath, os.O_APPEND|os.O_RDWR, 0)
	if os.IsNotExist(err) {
		// A checkpointed database must never rebuild from a newly created,
		// empty WAL after its original log has gone missing.
		if _, stateErr := os.Stat(filepath.Join(dataDir, checkpointStateFile)); os.IsNotExist(stateErr) {
			walFile, err = os.OpenFile(walPath, os.O_APPEND|os.O_CREATE|os.O_RDWR, privateFileMode)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("open WAL: %w", err)
	}
	if err := repairWALTail(walFile); err != nil {
		walFile.Close()
		return nil, fmt.Errorf("repair WAL tail: %w", err)
	}

	drives := append([]string{filepath.Join(dataDir, "volumes")}, opt.ExtraDrives...)
	localVM, err := NewVolumeManagerWithQuota(drives, opt.MaxVolumeSize, opt.MaxStorageBytes)
	if err != nil {
		walFile.Close()
		return nil, fmt.Errorf("open volumes: %w", err)
	}

	// Build remote volume server clients.
	remotes := make([]*volumeserver.Client, 0, len(opt.VolumeServers))
	for _, url := range opt.VolumeServers {
		remotes = append(remotes, volumeserver.NewClientWithTLS(url, opt.VolumeToken, opt.VolumeTLSConfig))
	}

	volumes, err := newVolumePool(localVM, remotes, dataDir, opt.ReplicationFactor, opt.CacheSize)
	if err != nil {
		walFile.Close()
		localVM.Close()
		return nil, fmt.Errorf("open volume pool: %w", err)
	}
	volumes.syncWrites = opt.Fsync == FsyncAlways

	db := &BriseDB{
		dataLock:     lock,
		pubsub:       newPubSub(),
		replication:  newReplicationManager(),
		volumes:      volumes,
		walFile:      walFile,
		walPath:      walPath,
		walCh:        make(chan walMsg, 1024),
		walDone:      make(chan struct{}),
		stopCh:       make(chan struct{}),
		evictionDone: make(chan struct{}),
		fsyncMode:    opt.Fsync,
	}
	for i := range db.expiry {
		db.expiry[i] = make(map[string]time.Time)
	}

	if err := db.openCheckpoint(dataDir); err != nil {
		db.walFile.Close()
		volumes.local.Close()
		if db.hindex != nil {
			db.hindex.f.Close()
		}
		return nil, err
	}

	go db.evictionLoop()
	go db.walFlusher()

	return db, nil
}

// PubSub returns the shared pub/sub manager.
func (db *BriseDB) PubSub() *PubSub { return db.pubsub }

// NewSession creates a new Session backed by this database.
func (db *BriseDB) NewSession() *Session {
	return &Session{
		db:           db,
		transactions: &TransactionStack{},
	}
}

// Close stops background goroutines and closes all files.
// Callers must stop using sessions before closing the database.
func (db *BriseDB) Close() error {
	db.walLifecycle.Lock()
	defer db.walLifecycle.Unlock()
	select {
	case <-db.stopCh:
		return nil
	default:
	}
	close(db.stopCh)
	<-db.walDone // wait for walFlusher to drain remaining entries and exit
	<-db.evictionDone
	err := errors.Join(db.walFile.Sync(), db.hindex.sync(), db.volumes.local.sync())
	err = errors.Join(err, db.volumes.Close(), db.hindex.f.Close(), db.walFile.Close())
	if walErr := db.walErr.Load(); walErr != nil {
		err = errors.Join(err, walErr.err)
	}
	if err == nil {
		err = writeCheckpointState(filepath.Dir(db.walPath), "clean")
	}
	return errors.Join(err, db.dataLock.Close())
}

// rebuildExpiry scans the hash index and repopulates db.expiry for all
// keys that have a TTL.  Called on startup when the hash index already exists.
func (db *BriseDB) rebuildExpiry() error {
	return db.hindex.ForEach(time.Now(), func(key string, _ NeedleAddr, expiresAt int64) bool {
		if expiresAt > 0 {
			db.expiry[shardIndex(key)][key] = time.Unix(0, expiresAt)
		}
		return true
	})
}

// evictionLoop runs in the background and removes expired keys every second.
func (db *BriseDB) evictionLoop() {
	defer close(db.evictionDone)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			db.evictExpired()
		case <-db.stopCh:
			return
		}
	}
}

func (db *BriseDB) evictExpired() {
	now := time.Now()
	db.mu.LockAll()
	defer db.mu.UnlockAll()
	for i := range db.expiry {
		for key, exp := range db.expiry[i] {
			if now.After(exp) {
				db.hindex.Delete(key) //nolint:errcheck
				delete(db.expiry[i], key)
			}
		}
	}
}

// repairWALTail removes an incomplete final line before replay or append.
// Both the flusher and compaction terminate every complete WAL record with LF.
func repairWALTail(f *os.File) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	if size == 0 {
		return nil
	}
	var last [1]byte
	if _, err := f.ReadAt(last[:], size-1); err != nil {
		return err
	}
	if last[0] == '\n' {
		return nil
	}

	var block [4096]byte
	end := size - 1
	for end > 0 {
		start := max(int64(0), end-int64(len(block)))
		chunk := block[:end-start]
		if _, err := f.ReadAt(chunk, start); err != nil {
			return err
		}
		if i := bytes.LastIndexByte(chunk, '\n'); i >= 0 {
			end = start + int64(i) + 1
			break
		}
		end = start
	}
	if err := f.Truncate(end); err != nil {
		return err
	}
	return f.Sync()
}

// replayWAL rebuilds the in-memory index from the WAL file.
// Replay retains the expiration timestamp so an expired SET still supersedes
// any older version of the key.
func (db *BriseDB) replayWAL() error {
	if _, err := db.walFile.Seek(0, 0); err != nil {
		return fmt.Errorf("seek WAL: %w", err)
	}
	decoder := json.NewDecoder(db.walFile)
	for {
		var op walEntry
		if err := decoder.Decode(&op); err != nil {
			if err == io.EOF {
				return nil
			}
			return fmt.Errorf("unmarshal WAL entry: %w", err)
		}
		if op.Type == "BATCH" {
			for _, entry := range op.Entries {
				if err := db.applyEntry(entry); err != nil {
					return err
				}
			}
		} else {
			if err := db.applyEntry(op); err != nil {
				return err
			}
		}
	}
}

// Compact rewrites both the WAL and the hash index, discarding deleted and
// expired entries. Volume files are not compacted (Phase 2 concern).
func (db *BriseDB) Compact() error {
	db.walLifecycle.Lock()
	defer db.walLifecycle.Unlock()
	select {
	case <-db.stopCh:
		return os.ErrClosed
	default:
	}

	db.mu.LockAll()
	defer db.mu.UnlockAll()

	now := time.Now()

	// Compact the hash index first — this is the authoritative index.
	if err := db.hindex.Compact(now); err != nil {
		return fmt.Errorf("compact hash index: %w", err)
	}

	f, err := db.writeCheckpointWAL(now)
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())

	// The flusher owns f after the handoff.
	done := make(chan error, 1)
	db.walCh <- walMsg{newFile: f, done: done}
	if err := <-done; err != nil {
		return fmt.Errorf("swap WAL file: %w", err)
	}
	return nil
}

func (db *BriseDB) writeCheckpointWAL(now time.Time) (_ *os.File, err error) {
	f, err := os.CreateTemp(filepath.Dir(db.walPath), ".wal-compact-*")
	if err != nil {
		return nil, fmt.Errorf("create compacted WAL: %w", err)
	}
	defer func() {
		if err != nil {
			f.Close()
			os.Remove(f.Name())
		}
	}()

	w := bufio.NewWriter(f)
	encoder := json.NewEncoder(w)
	var writeErr error
	iterErr := db.hindex.ForEach(now, func(key string, addr NeedleAddr, expiresAt int64) bool {
		op := walSet(key, addr, expiresAt)
		writeErr = encoder.Encode(op)
		return writeErr == nil
	})
	if iterErr != nil {
		return nil, fmt.Errorf("read index for WAL compaction: %w", iterErr)
	}
	if writeErr != nil {
		return nil, fmt.Errorf("compact WAL write: %w", writeErr)
	}
	if err := w.Flush(); err != nil {
		return nil, fmt.Errorf("flush WAL: %w", err)
	}
	info, err := db.walFile.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat active WAL: %w", err)
	}
	if err := f.Chmod(info.Mode().Perm()); err != nil {
		return nil, fmt.Errorf("set compacted WAL permissions: %w", err)
	}
	if err := f.Sync(); err != nil {
		return nil, fmt.Errorf("sync compacted WAL: %w", err)
	}

	return f, nil
}

// writeWAL enqueues a WAL entry for the flusher goroutine.
//
// FsyncAlways: blocks until the batch containing this entry has been fsynced.
// FsyncEverySec / FsyncNo: individual writes return after enqueueing. Transaction
// batches wait for the flush result before publishing their index changes.
// Flush errors are stored in db.walErr and returned to the next caller.
//
// Value is stripped before writing (only the key and needle address are
// persisted; values live in volume files).
func (db *BriseDB) writeWAL(op walEntry) error {
	return db.enqueueWAL(op, op.Type == "BATCH")
}

func (db *BriseDB) enqueueWAL(op walEntry, waitForFlush bool) error {
	op.Value = "" // never persist value in WAL
	op.Data = nil
	data, err := json.Marshal(op)
	if err != nil {
		return fmt.Errorf("marshal WAL entry: %w", err)
	}

	if db.fsyncMode == FsyncAlways || waitForFlush {
		done := make(chan error, 1)
		db.walCh <- walMsg{data: data, done: done}
		if err := <-done; err != nil {
			return fmt.Errorf("write WAL: %w", err)
		}
		return nil
	}

	// Return a pending asynchronous flush error before enqueueing.
	if v := db.walErr.Swap(nil); v != nil {
		return fmt.Errorf("write WAL: %w", v.err)
	}
	db.walCh <- walMsg{data: data} // done is nil — flusher will not signal
	return nil
}

// walFlusher is the sole goroutine that writes to the WAL file.
// It batches concurrent requests and flushes them in a single syscall,
// then optionally calls fsync according to db.fsyncMode:
//
//   - FsyncAlways:   fsync after every batch (safest, slowest)
//   - FsyncEverySec: fsync at most once per second (default)
//   - FsyncNo:       never fsync (fastest, OS decides when to flush)
func (db *BriseDB) walFlusher() {
	defer close(db.walDone)

	// currentFile tracks which *os.File backs bw so we can call Sync on it.
	currentFile := db.walFile
	bw := bufio.NewWriterSize(currentFile, 64<<10)

	// pendingSync is set to true whenever data has been flushed to the OS
	// buffer but not yet fsync'd. Only used for FsyncEverySec.
	pendingSync := false

	// syncTicker fires once per second for FsyncEverySec mode.
	// For other modes we still create the ticker but never act on it, so
	// the select cases are compiled-away-equivalent (no goroutine overhead
	// beyond the ticker itself, which is negligible).
	syncTicker := time.NewTicker(time.Second)
	defer syncTicker.Stop()

	// doSync calls fsync on currentFile and clears pendingSync.
	doSync := func() error {
		err := currentFile.Sync()
		pendingSync = false
		return err
	}

	// signalBatch notifies waiting callers and, for fire-and-forget entries
	// (done == nil), stores any error in db.walErr so the next writeWAL call
	// can surface it.
	signalBatch := func(batch []walMsg, err error) {
		for _, m := range batch {
			if m.done != nil {
				m.done <- err
			}
		}
		if err != nil {
			db.walErr.Store(&walError{err})
		}
	}

	flushBatch := func(batch []walMsg) error {
		var writeErr error
		for _, m := range batch {
			if len(m.data) > 0 {
				if _, err := bw.Write(m.data); err != nil && writeErr == nil {
					writeErr = err
				} else if err == nil {
					bw.WriteByte('\n') //nolint:errcheck
				}
			}
		}
		if err := bw.Flush(); err != nil && writeErr == nil {
			writeErr = err
		}
		if writeErr != nil {
			return writeErr
		}

		switch db.fsyncMode {
		case FsyncAlways:
			writeErr = doSync()
		case FsyncEverySec:
			pendingSync = true
			// FsyncNo: do nothing
		}
		return writeErr
	}

	syncWAL := func() error {
		if err := bw.Flush(); err != nil {
			return err
		}
		if db.fsyncMode != FsyncNo {
			return doSync()
		}
		return nil
	}

	installWAL := func(next *os.File) error {
		defer func() {
			if currentFile != next {
				next.Close()
			}
		}()
		if err := syncWAL(); err != nil {
			return fmt.Errorf("sync active WAL: %w", err)
		}
		dir, err := os.Open(filepath.Dir(db.walPath))
		if err != nil {
			return fmt.Errorf("open WAL directory: %w", err)
		}
		defer dir.Close()
		if err := os.Rename(next.Name(), db.walPath); err != nil {
			return fmt.Errorf("replace WAL: %w", err)
		}

		// Once renamed, all writes must go to next even if directory sync fails.
		currentFile.Close()
		currentFile = next
		db.walFile = next
		bw.Reset(next)
		pendingSync = false
		if err := dir.Sync(); err != nil {
			return fmt.Errorf("sync WAL directory after replacement: %w", err)
		}
		return nil
	}

	handleSpecial := func(msg walMsg) {
		if msg.newFile != nil {
			msg.done <- installWAL(msg.newFile)
			return
		}
		msg.done <- syncWAL()
	}

	for {
		var batch []walMsg

		// Block until at least one message, a sync tick, or shutdown.
		select {
		case msg := <-db.walCh:
			if msg.newFile != nil || len(msg.data) == 0 {
				handleSpecial(msg)
				continue
			}
			batch = append(batch, msg)
		case <-syncTicker.C:
			if pendingSync {
				doSync() //nolint:errcheck — best-effort periodic sync
			}
			continue
		case <-db.stopCh:
			// Drain remaining messages so callers are not left blocking.
			for {
				select {
				case msg := <-db.walCh:
					if msg.newFile != nil || len(msg.data) == 0 {
						if len(batch) > 0 {
							signalBatch(batch, flushBatch(batch))
							batch = nil
						}
						handleSpecial(msg)
					} else {
						batch = append(batch, msg)
					}
				default:
					err := flushBatch(batch)
					signalBatch(batch, err)
					// Final fsync on shutdown regardless of mode.
					if err == nil {
						currentFile.Sync() //nolint:errcheck
					}
					return
				}
			}
		}

		// Drain any additional messages already queued (non-blocking).
	drain:
		for len(batch) < 512 {
			select {
			case msg := <-db.walCh:
				if msg.newFile != nil || len(msg.data) == 0 {
					// Flush current batch first, then handle the special msg.
					err := flushBatch(batch)
					signalBatch(batch, err)
					batch = nil
					handleSpecial(msg)
					break drain
				}
				batch = append(batch, msg)
			default:
				break drain
			}
		}

		if len(batch) == 0 {
			continue
		}
		err := flushBatch(batch)
		signalBatch(batch, err)
	}
}

// applyEntry applies a single WAL entry to the hash index and expiry cache.
// Must be called with mu held (or during single-threaded replay).
func (db *BriseDB) applyEntry(op walEntry) error {
	si := shardIndex(op.Key)
	switch op.Type {
	case "SET":
		addr := op.needleAddr()
		if err := db.hindex.Set(op.Key, addr, op.ExpiresAt); err != nil {
			return err
		}
		if op.ExpiresAt > 0 {
			db.expiry[si][op.Key] = time.Unix(0, op.ExpiresAt)
		} else {
			delete(db.expiry[si], op.Key)
		}
		db.volumes.EnsureVolume(op.VolumeID) //nolint:errcheck
	case "DELETE":
		if err := db.hindex.Delete(op.Key); err != nil {
			return err
		}
		delete(db.expiry[si], op.Key)
	}
	return nil
}

// Snapshot returns all live keys as JSON walEntry lines (with Value populated)
// for sending to a new replica. Reads value bytes from volume files.
func (db *BriseDB) Snapshot() [][]byte {
	snapshot, err := db.captureSnapshot(nil)
	result, _ := snapshot.collect(err)
	return result
}

// BeginReplication registers the live stream at the same boundary as the
// snapshot. The caller must unregister updates, including on snapshot failure.
func (db *BriseDB) BeginReplication(updates chan []byte) ([][]byte, <-chan struct{}, error) {
	snapshot, stale, err := db.BeginReplicationStream(updates)
	entries, err := snapshot.collect(err)
	return entries, stale, err
}

// BeginReplicationStream captures a snapshot and registers updates at the same
// write boundary. The caller owns the registration, even on capture failure.
func (db *BriseDB) BeginReplicationStream(updates chan []byte) (*ReplicationSnapshot, <-chan struct{}, error) {
	return db.BeginReplicationStreamWithByteLimit(updates, 0)
}

// BeginReplicationStreamWithByteLimit additionally bounds queued live bytes.
// Call Replication().Release after delivering each update.
func (db *BriseDB) BeginReplicationStreamWithByteLimit(updates chan []byte, maxBytes uint64) (*ReplicationSnapshot, <-chan struct{}, error) {
	var stale <-chan struct{}
	snapshot, err := db.captureSnapshot(func() {
		stale = db.replication.RegisterWithByteLimit(updates, maxBytes)
	})
	return snapshot, stale, err
}

type snapshotRecord struct {
	key       string
	addr      NeedleAddr
	expiresAt int64
}

// ReplicationSnapshot iterates through immutable value addresses one at a time.
type ReplicationSnapshot struct {
	volumes *VolumePool
	records []snapshotRecord
}

func (db *BriseDB) captureSnapshot(register func()) (*ReplicationSnapshot, error) {
	snapshot := &ReplicationSnapshot{volumes: db.volumes}
	db.mu.LockAll()
	defer db.mu.UnlockAll()
	if register != nil {
		register()
	}
	snapshotErr := db.hindex.ForEach(time.Now(), func(key string, addr NeedleAddr, expiresAt int64) bool {
		snapshot.records = append(snapshot.records, snapshotRecord{key, addr, expiresAt})
		return true
	})
	return snapshot, snapshotErr
}

// Next loads and encodes one record. It returns io.EOF after the last record.
func (s *ReplicationSnapshot) Next() ([]byte, error) {
	if len(s.records) == 0 {
		return nil, io.EOF
	}
	record := s.records[0]
	s.records[0] = snapshotRecord{}
	s.records = s.records[1:]
	data, err := s.volumes.readData(record.addr, 0, record.addr.Size, nil)
	if err != nil {
		return nil, fmt.Errorf("snapshot key %q: %w", record.key, err)
	}
	return json.Marshal(replicationSet(record.key, string(data), record.expiresAt))
}

func (s *ReplicationSnapshot) collect(snapshotErr error) ([][]byte, error) {
	result := make([][]byte, 0, len(s.records))
	for {
		entry, err := s.Next()
		if err == io.EOF {
			return result, snapshotErr
		}
		if err != nil {
			if snapshotErr == nil {
				snapshotErr = err
			}
			continue
		}
		result = append(result, entry)
	}
}

func replicationSet(key, value string, expiresAt int64) walEntry {
	op := walEntry{Type: "SET", Key: key, ExpiresAt: expiresAt}
	if utf8.ValidString(value) {
		op.Value = value
	} else {
		op.Data = []byte(value)
	}
	return op
}

// ApplyReplicationEntry decodes a replication entry (which carries Value or Data),
// writes the value to the local volume, updates the index, and writes the WAL.
func (db *BriseDB) ApplyReplicationEntry(data []byte) error {
	return db.applyReplication(data, false)
}

// ApplyReplicationSnapshotEntry applies a snapshot SET, reusing the current
// local payload when its bytes already match the primary.
func (db *BriseDB) ApplyReplicationSnapshotEntry(data []byte) error {
	return db.applyReplication(data, true)
}

func (db *BriseDB) applyReplication(data []byte, snapshot bool) error {
	var op walEntry
	if err := json.Unmarshal(data, &op); err != nil {
		return fmt.Errorf("replication: bad entry: %w", err)
	}
	if (op.Type != "SET" && (snapshot || op.Type != "DELETE")) || len(op.Entries) != 0 {
		return fmt.Errorf("replication: invalid %q entry", op.Type)
	}
	if err := ValidateKey(op.Key); err != nil {
		return err
	}

	db.mu.Lock(op.Key)
	defer db.mu.Unlock(op.Key)
	if op.Type == "SET" {
		value := op.Data
		if value == nil {
			value = []byte(op.Value)
		}
		var addr NeedleAddr
		var expiry int64
		var reusable bool
		if snapshot {
			addr, expiry, reusable = db.matchSnapshotPayload(op.Key, value)
		}
		if reusable {
			if expiry == op.ExpiresAt {
				return nil
			}
		} else {
			var err error
			addr, err = db.volumes.Write(value)
			if err != nil {
				return fmt.Errorf("replication: write volume: %w", err)
			}
		}
		op.VolumeID = addr.VolumeID
		op.Offset = addr.Offset
		op.Size = addr.Size
		op.Checksum = addr.Checksum
	}

	if err := db.hindex.applyBatch([]walEntry{op}, func() error {
		return db.enqueueWAL(op, true)
	}); err != nil {
		return fmt.Errorf("replication: commit entry: %w", err)
	}
	expiry := db.expiry[shardIndex(op.Key)]
	if op.Type == "SET" && op.ExpiresAt > 0 {
		expiry[op.Key] = time.Unix(0, op.ExpiresAt)
	} else {
		delete(expiry, op.Key)
	}
	return nil
}

// matchSnapshotPayload runs with the key shard locked. Read from the volume
// rather than the cache so an unreadable local copy is rewritten.
func (db *BriseDB) matchSnapshotPayload(key string, value []byte) (NeedleAddr, int64, bool) {
	addr, expiresAt, ok := db.hindex.Get(key)
	if !ok || addr.Size != uint64(len(value)) {
		return NeedleAddr{}, 0, false
	}
	current, err := db.volumes.readData(addr, 0, addr.Size, nil)
	return addr, expiresAt, err == nil && bytes.Equal(current, value)
}

// Replication returns the replication manager (used by the server handler).
func (db *BriseDB) Replication() *replicationManager { return db.replication }

// VolumeStats returns info about all open volume files across all drives.
func (db *BriseDB) VolumeStats() []VolumeInfo { return db.volumes.Stats() }

// CacheStats returns LRU read-cache metrics.
// All fields are zero if the cache is disabled (CacheSize == 0).
func (db *BriseDB) CacheStats() LRUStats { return db.volumes.CacheStats() }

// ------------------------------------------------------------------ //
// Transaction types
// ------------------------------------------------------------------ //

// Transaction holds in-flight key-value changes for one savepoint.
type Transaction struct {
	store   map[string]string
	deleted map[string]bool
	// expiry tracks TTL changes within this transaction:
	//   zero time  → clear expiry on commit (Set / Persist)
	//   non-zero   → set expiry on commit (SetEX)
	//   key absent → no change on commit
	expiry map[string]time.Time
	next   *Transaction
}

// TransactionStack is a linked-list stack of active transactions.
type TransactionStack struct {
	top  *Transaction
	size int
}

func (ts *TransactionStack) PushTransaction() {
	temp := Transaction{
		store:   make(Map),
		deleted: make(map[string]bool),
		expiry:  make(map[string]time.Time),
	}
	temp.next = ts.top
	ts.top = &temp
	ts.size++
}

func (ts *TransactionStack) PopTransaction() error {
	if ts.top == nil {
		return fmt.Errorf("ERROR: No Active Transactions")
	}
	ts.top = ts.top.next
	ts.size--
	return nil
}

func (ts *TransactionStack) Peek() *Transaction {
	return ts.top
}
