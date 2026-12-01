package brisedb

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
)

// Session holds per-connection transaction state while sharing the underlying BriseDB.
type Session struct {
	db           *BriseDB
	transactions *TransactionStack
}

// MaxTransactionDepth is the nesting limit for checked transaction starts.
const MaxTransactionDepth = 64

// BeginTransaction starts a new transaction. Use TryBeginTransaction when
// limiting nesting for commands supplied by external clients.
func (s *Session) BeginTransaction() {
	s.transactions.PushTransaction()
}

// TryBeginTransaction starts a new transaction or returns an error when the
// session is at the nesting limit.
func (s *Session) TryBeginTransaction() error {
	if s.transactions.size >= MaxTransactionDepth {
		return fmt.Errorf("transaction nesting limit of %d reached", MaxTransactionDepth)
	}
	s.BeginTransaction()
	return nil
}

// CommitTransaction writes SET/DELETE changes to the parent transaction or main store.
func (s *Session) CommitTransaction() error {
	active := s.transactions.Peek()
	if active == nil {
		return fmt.Errorf("INFO: Nothing to commit")
	}

	if active.next != nil {
		// Merge into parent transaction — no shared state touched, no lock needed.
		for key, value := range active.store {
			delete(active.next.deleted, key)
			active.next.store[key] = value
		}
		for key := range active.deleted {
			delete(active.next.store, key)
			active.next.deleted[key] = true
		}
		for key, exp := range active.expiry {
			active.next.expiry[key] = exp
		}
		return s.transactions.PopTransaction()
	}

	// Merge into main store.
	// Collect all affected keys so we can lock only the relevant shards.
	allKeys := make([]string, 0, len(active.store)+len(active.deleted))
	for k := range active.store {
		allKeys = append(allKeys, k)
	}
	for k := range active.deleted {
		allKeys = append(allKeys, k)
	}

	// Write blobs outside the lock — volumes has its own synchronisation.
	type pendingSet struct {
		key       string
		value     string
		addr      NeedleAddr
		expiresAt int64
	}
	sets := make([]pendingSet, 0, len(active.store))
	for key, value := range active.store {
		addr, err := s.db.volumes.Write([]byte(value))
		if err != nil {
			return fmt.Errorf("commit: write volume: %w", err)
		}
		var expiresAt int64
		if exp, ok := active.expiry[key]; ok && !exp.IsZero() {
			expiresAt = exp.UnixNano()
		}
		sets = append(sets, pendingSet{key, value, addr, expiresAt})
	}

	// Keep affected shards locked through WAL submission and replication fanout
	// so a later write to any of these keys cannot overtake this commit.
	idxs := s.db.mu.lockShards(allKeys)
	defer s.db.mu.unlockShards(idxs)

	ops := make([]walEntry, 0, len(allKeys))
	for _, ps := range sets {
		ops = append(ops, walSet(ps.key, ps.addr, ps.expiresAt))
	}

	for key := range active.deleted {
		ops = append(ops, walEntry{Type: "DELETE", Key: key})
	}

	if len(ops) > 0 {
		if err := s.db.hindex.applyBatch(ops, func() error {
			return s.db.writeWAL(walEntry{Type: "BATCH", Entries: ops})
		}); err != nil {
			return fmt.Errorf("commit: %w", err)
		}
	}
	for _, op := range ops {
		si := shardIndex(op.Key)
		if op.ExpiresAt > 0 {
			s.db.expiry[si][op.Key] = time.Unix(0, op.ExpiresAt)
		} else {
			delete(s.db.expiry[si], op.Key)
		}
	}
	for _, ps := range sets {
		s.fanoutSet(ps.key, ps.value, ps.expiresAt)
	}
	for key := range active.deleted {
		s.fanoutDelete(key)
	}

	return s.transactions.PopTransaction()
}

// RollbackTransaction discards all changes within the current transaction.
// No lock needed — the transaction stack is per-session.
func (s *Session) RollbackTransaction() error {
	return s.transactions.PopTransaction()
}

// Get returns the value of key, checking the transaction stack before the main store.
// Expired keys are treated as absent.
func (s *Session) Get(key string) (string, bool) {
	s.db.mu.RLock(key)

	// Check transaction stack first (in-memory, no disk I/O)
	tx := s.transactions.Peek()
	for tx != nil {
		if tx.deleted[key] {
			s.db.mu.RUnlock(key)
			return "", false
		}
		if val, ok := tx.store[key]; ok {
			s.db.mu.RUnlock(key)
			return val, true
		}
		tx = tx.next
	}

	addr, expiresAt, ok := s.db.hindex.Get(key)
	// Release shard lock before disk I/O — NeedleAddr is stable (volumes are append-only,
	// addresses are never invalidated) so it is safe to read the volume without holding
	// the lock. This prevents long-held RLocks from blocking concurrent writers.
	s.db.mu.RUnlock(key)

	if !ok {
		return "", false
	}
	if expiresAt > 0 && time.Now().After(time.Unix(0, expiresAt)) {
		return "", false
	}

	data, err := s.db.volumes.Read(addr)
	if err != nil {
		return "", false
	}
	return string(data), true
}

// Set assigns value to key, clearing any existing TTL.
func (s *Session) Set(key, value string) error {
	if err := ValidateKey(key); err != nil {
		return err
	}
	active := s.transactions.Peek()
	if active != nil {
		delete(active.deleted, key)
		active.store[key] = value
		active.expiry[key] = time.Time{} // clear expiry on commit
		return nil
	}

	addr, err := s.db.volumes.Write([]byte(value))
	if err != nil {
		return fmt.Errorf("set: write volume: %w", err)
	}

	s.db.mu.Lock(key)
	defer s.db.mu.Unlock(key)
	if err := s.db.hindex.Set(key, addr, 0); err != nil {
		return fmt.Errorf("set: update index: %w", err)
	}
	delete(s.db.expiry[shardIndex(key)], key)

	if err := s.db.writeWAL(walSet(key, addr, 0)); err != nil {
		return err
	}
	s.fanoutSet(key, value, 0)
	return nil
}

// SetEX assigns value to key with a TTL.
func (s *Session) SetEX(key, value string, ttl time.Duration) error {
	if err := ValidateKey(key); err != nil {
		return err
	}
	if ttl <= 0 {
		return fmt.Errorf("TTL must be positive")
	}
	exp := time.Now().Add(ttl)

	active := s.transactions.Peek()
	if active != nil {
		delete(active.deleted, key)
		active.store[key] = value
		active.expiry[key] = exp
		return nil
	}

	addr, err := s.db.volumes.Write([]byte(value))
	if err != nil {
		return fmt.Errorf("setex: write volume: %w", err)
	}

	s.db.mu.Lock(key)
	defer s.db.mu.Unlock(key)
	if err := s.db.hindex.Set(key, addr, exp.UnixNano()); err != nil {
		return fmt.Errorf("setex: update index: %w", err)
	}
	s.db.expiry[shardIndex(key)][key] = exp

	if err := s.db.writeWAL(walSet(key, addr, exp.UnixNano())); err != nil {
		return err
	}
	s.fanoutSet(key, value, exp.UnixNano())
	return nil
}

// ------------------------------------------------------------------ //
// Blob API — direct byte-slice I/O, bypasses transaction buffer.
// Use these for large values (>1 MB) where buffering in tx.store
// would cause excessive memory pressure.
// ------------------------------------------------------------------ //

// BlobMeta holds metadata returned by GetBlobAddr.
type BlobMeta struct {
	Addr      NeedleAddr
	ExpiresAt int64 // Unix nanoseconds; 0 = no expiry
}

// SetBlob writes data directly to the volume and updates the index.
// Any active transaction is ignored — this is always an immediate commit.
// ttl <= 0 means no expiry.
func (s *Session) SetBlob(key string, data []byte, ttl time.Duration) error {
	if err := ValidateKey(key); err != nil {
		return err
	}
	var exp time.Time
	if ttl > 0 {
		exp = time.Now().Add(ttl)
	}

	addr, err := s.db.volumes.Write(data)
	if err != nil {
		return fmt.Errorf("setblob: write volume: %w", err)
	}

	var expiresAt int64
	si := shardIndex(key)

	s.db.mu.Lock(key)
	defer s.db.mu.Unlock(key)
	if !exp.IsZero() {
		expiresAt = exp.UnixNano()
		s.db.expiry[si][key] = exp
	} else {
		delete(s.db.expiry[si], key)
	}
	if err := s.db.hindex.Set(key, addr, expiresAt); err != nil {
		return fmt.Errorf("setblob: update index: %w", err)
	}

	if err := s.db.writeWAL(walSet(key, addr, expiresAt)); err != nil {
		return err
	}
	s.fanoutSet(key, string(data), expiresAt)
	return nil
}

// SetBlobStream streams size bytes from r directly into the volume, writing
// the 8-byte length header first so no RAM buffer is needed.
// The caller must supply the exact size (i.e. Content-Length must be known).
// Any active transaction is ignored — this is always an immediate commit.
// ttl <= 0 means no expiry.
func (s *Session) SetBlobStream(key string, r io.Reader, size int64, ttl time.Duration) error {
	if err := ValidateKey(key); err != nil {
		return err
	}
	var exp time.Time
	if ttl > 0 {
		exp = time.Now().Add(ttl)
	}

	addr, err := s.db.volumes.WriteStream(r, size)
	if err != nil {
		return fmt.Errorf("setblobstream: write volume: %w", err)
	}

	var expiresAt int64
	si := shardIndex(key)

	s.db.mu.Lock(key)
	defer s.db.mu.Unlock(key)
	// Snapshot registration takes the same shard locks, so a replica that
	// registers after this check will see the committed blob in its snapshot.
	var replicaData []byte
	replicate := s.db.replication.count() > 0
	if replicate {
		replicaData, err = s.db.volumes.Read(addr)
		if err != nil {
			return fmt.Errorf("setblobstream: read blob for replication: %w", err)
		}
	}
	if !exp.IsZero() {
		expiresAt = exp.UnixNano()
		s.db.expiry[si][key] = exp
	} else {
		delete(s.db.expiry[si], key)
	}
	if err := s.db.hindex.Set(key, addr, expiresAt); err != nil {
		return fmt.Errorf("setblobstream: update index: %w", err)
	}

	if err := s.db.writeWAL(walSet(key, addr, expiresAt)); err != nil {
		return err
	}
	if replicate {
		s.fanoutSet(key, string(replicaData), expiresAt)
	}
	return nil
}

// GetBlobMeta returns the volume address and expiry for key without reading
// the blob data.  Returns (BlobMeta{}, false) if the key is absent or expired.
func (s *Session) GetBlobMeta(key string) (BlobMeta, bool) {
	s.db.mu.RLock(key)
	defer s.db.mu.RUnlock(key)

	addr, expiresAt, ok := s.db.hindex.Get(key)
	if !ok {
		return BlobMeta{}, false
	}
	if expiresAt > 0 && time.Now().After(time.Unix(0, expiresAt)) {
		return BlobMeta{}, false
	}
	return BlobMeta{Addr: addr, ExpiresAt: expiresAt}, true
}

// ReadBlobAt reads a range from addr. Negative length means read to the end.
// A range extending past the end is clamped to the blob size.
func (s *Session) ReadBlobAt(addr NeedleAddr, start, length int64) ([]byte, error) {
	if start < 0 {
		return nil, fmt.Errorf("negative blob range start")
	}
	if start == 0 && length < 0 {
		return s.db.volumes.Read(addr)
	}
	if uint64(start) >= addr.Size {
		return []byte{}, nil
	}
	size := addr.Size - uint64(start)
	if length >= 0 {
		size = min(size, uint64(length))
	}
	return s.db.volumes.readRange(addr, uint64(start), size)
}

// Delete removes key from the store.
func (s *Session) Delete(key string) error {
	if err := ValidateKey(key); err != nil {
		return err
	}
	active := s.transactions.Peek()
	if active != nil {
		delete(active.store, key)
		delete(active.expiry, key)
		active.deleted[key] = true
		return nil
	}

	s.db.mu.Lock(key)
	defer s.db.mu.Unlock(key)
	_, _, exists := s.db.hindex.Get(key)
	if exists {
		if err := s.db.hindex.Delete(key); err != nil {
			return fmt.Errorf("delete: update index: %w", err)
		}
		delete(s.db.expiry[shardIndex(key)], key)
	}

	if !exists {
		return nil
	}
	if err := s.db.writeWAL(walEntry{Type: "DELETE", Key: key}); err != nil {
		return err
	}
	s.fanoutDelete(key)
	return nil
}

// TTL returns the remaining lifetime of key in seconds.
// Returns -1 if the key exists but has no expiry.
// Returns -2 if the key does not exist or has already expired.
func (s *Session) TTL(key string) int64 {
	s.db.mu.RLock(key)
	defer s.db.mu.RUnlock(key)

	tx := s.transactions.Peek()
	for tx != nil {
		if tx.deleted[key] {
			return -2
		}
		if _, ok := tx.store[key]; ok {
			if exp, hasExp := tx.expiry[key]; hasExp && !exp.IsZero() {
				rem := time.Until(exp)
				if rem <= 0 {
					return -2
				}
				return int64(rem.Seconds())
			}
			return -1
		}
		tx = tx.next
	}

	_, expiresAt, ok := s.db.hindex.Get(key)
	if !ok {
		return -2
	}
	if expiresAt > 0 {
		rem := time.Until(time.Unix(0, expiresAt))
		if rem <= 0 {
			return -2
		}
		return int64(rem.Seconds())
	}
	return -1
}

// Persist removes the TTL from key.
// Returns true if the key existed and had a TTL.
func (s *Session) Persist(key string) bool {
	removed, _ := s.PersistWithError(key)
	return removed
}

// PersistWithError removes the TTL and reports any storage error.
func (s *Session) PersistWithError(key string) (bool, error) {
	active := s.transactions.Peek()
	for tx := active; tx != nil; tx = tx.next {
		if tx.deleted[key] {
			return false, nil
		}
		if value, ok := tx.store[key]; ok {
			exp := tx.expiry[key]
			if exp.IsZero() || !time.Now().Before(exp) {
				return false, nil
			}
			active.store[key] = value
			active.expiry[key] = time.Time{}
			return true, nil
		}
	}

	s.db.mu.Lock(key)
	defer s.db.mu.Unlock(key)

	addr, expiresAt, ok := s.db.hindex.Get(key)
	if !ok || expiresAt == 0 || !time.Now().Before(time.Unix(0, expiresAt)) {
		return false, nil
	}

	// A live SET carries the value so a delayed replica can restore a key
	// whose original TTL it has already expired.
	replicate := active == nil && s.db.replication.count() > 0
	var data []byte
	if active != nil || replicate {
		var err error
		data, err = s.db.volumes.Read(addr)
		if err != nil {
			return false, fmt.Errorf("persist: read value: %w", err)
		}
	}
	if active != nil {
		active.store[key] = string(data)
		active.expiry[key] = time.Time{}
		return true, nil
	}

	op := walSet(key, addr, 0)
	if err := s.db.hindex.applyBatch([]walEntry{op}, func() error {
		return s.db.enqueueWAL(op, true)
	}); err != nil {
		return false, fmt.Errorf("persist: %w", err)
	}
	delete(s.db.expiry[shardIndex(key)], key)
	if replicate {
		s.fanoutSet(key, string(data), 0)
	}
	return true, nil
}

// Count returns the number of keys whose value equals value.
// Performs a full index scan with one disk read per key — O(n).
func (s *Session) Count(value string) int {
	now := time.Now()

	// Snapshot tx overrides — tx stack is per-session, no shared lock needed.
	txOverride := make(map[string]string)
	txDeleted := make(map[string]bool)
	for tx := s.transactions.Peek(); tx != nil; tx = tx.next {
		for k, v := range tx.store {
			if _, seen := txOverride[k]; !seen && !txDeleted[k] {
				txOverride[k] = v
			}
		}
		for k := range tx.deleted {
			if _, seen := txDeleted[k]; !seen {
				txDeleted[k] = true
			}
		}
	}

	count := 0

	// Count from committed index (ForEach holds hindex.mu internally)
	s.db.hindex.ForEach(now, func(key string, addr NeedleAddr, _ int64) bool { //nolint:errcheck
		if txDeleted[key] {
			return true
		}
		if _, overridden := txOverride[key]; overridden {
			return true
		}
		data, err := s.db.volumes.Read(addr)
		if err != nil {
			return true
		}
		if string(data) == value {
			count++
		}
		return true
	})

	// Count from in-flight transaction writes
	for _, v := range txOverride {
		if v == value {
			count++
		}
	}

	return count
}

// Keys returns all committed keys matching pattern, excluding expired keys.
// Pattern supports * (any sequence) and ? (any single char).
// Results are sorted alphabetically.
func (s *Session) Keys(pattern string) ([]string, error) {
	now := time.Now()
	if !strings.ContainsAny(pattern, "*?") {
		s.db.mu.RLock(pattern)
		_, expiresAt, ok := s.db.hindex.Get(pattern)
		s.db.mu.RUnlock(pattern)
		if ok && (expiresAt == 0 || !now.After(time.Unix(0, expiresAt))) {
			return []string{pattern}, nil
		}
		return nil, nil
	}

	var result []string
	budget := 4 << 20
	var matchErr error
	err := s.db.hindex.ForEach(now, func(key string, _ NeedleAddr, _ int64) bool {
		matched := pattern == "*"
		if !matched {
			matched, matchErr = matchGlob(pattern, key, &budget)
			if matchErr != nil {
				return false
			}
		}
		if matched {
			result = append(result, key)
		}
		return true
	})
	if err != nil {
		return nil, err
	}
	if matchErr != nil {
		return nil, matchErr
	}
	sort.Strings(result)
	return result, nil
}

// Scan returns a paginated batch of committed keys starting at cursor.
// When the returned nextCursor is 0, iteration is complete.
func (s *Session) Scan(cursor, count int) (nextCursor int, keys []string) {
	if cursor < 0 {
		return 0, nil
	}
	if count <= 0 {
		count = 10
	}
	count = min(count, MaxScanCount)

	var all []string
	s.db.hindex.ForEach(time.Now(), func(key string, _ NeedleAddr, _ int64) bool { //nolint:errcheck
		all = append(all, key)
		return true
	})
	sort.Strings(all)

	if cursor >= len(all) {
		return 0, nil
	}
	if count >= len(all)-cursor {
		return 0, all[cursor:]
	}
	end := cursor + count
	return end, all[cursor:end]
}

// MaxScanCount bounds the number of keys returned in a SCAN page.
const MaxScanCount = 10_000

// ------------------------------------------------------------------ //
// Replication helpers (called with mu held)
// ------------------------------------------------------------------ //

// fanoutSet sends a SET entry (with value) to connected replicas.
func (s *Session) fanoutSet(key, value string, expiresAt int64) {
	op := replicationSet(key, value, expiresAt)
	data, _ := json.Marshal(op)
	s.db.replication.fanout(data)
}

// fanoutDelete sends a DELETE entry to connected replicas.
func (s *Session) fanoutDelete(key string) {
	op := walEntry{Type: "DELETE", Key: key}
	data, _ := json.Marshal(op)
	s.db.replication.fanout(data)
}

// effectiveTransactionValue returns the effective value for key from the tx stack.
func (s *Session) effectiveTransactionValue(key string) (string, bool) {
	for tx := s.transactions.Peek(); tx != nil; tx = tx.next {
		if tx.deleted[key] {
			return "", false
		}
		if val, ok := tx.store[key]; ok {
			return val, true
		}
	}
	return "", false
}

// ------------------------------------------------------------------ //
// Glob matching
// ------------------------------------------------------------------ //

// matchGlob retries from the most recent star and shares a work limit across
// all keys in the request.
func matchGlob(pattern, key string, budget *int) (bool, error) {
	p, k := 0, 0
	star, start := -1, 0
	for k < len(key) || p < len(pattern) {
		if *budget == 0 {
			return false, fmt.Errorf("key pattern exceeded the matching work limit")
		}
		*budget = *budget - 1
		switch {
		case p < len(pattern) && pattern[p] == '*':
			if p == len(pattern)-1 {
				return true, nil
			}
			star, start = p, k
			p++
		case k < len(key) && p < len(pattern) && (pattern[p] == '?' || pattern[p] == key[k]):
			p++
			k++
		case star >= 0 && start < len(key):
			start++
			k, p = start, star+1
		default:
			return false, nil
		}
	}
	return true, nil
}
