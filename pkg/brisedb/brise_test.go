package brisedb

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func setupTestDB(t *testing.T) (*BriseDB, *Session, func()) {
	db, err := NewBriseDB(t.TempDir())
	if err != nil {
		t.Fatalf("Failed to create BriseDB: %v", err)
	}

	session := db.NewSession()

	return db, session, func() {
		db.Close()
	}
}

func TestBriseDB(t *testing.T) {
	_, session, cleanup := setupTestDB(t)
	defer cleanup()

	t.Run("SET and GET", func(t *testing.T) {
		testCases := []struct {
			key   string
			value string
		}{
			{"name", "John Doe"},
			{"age", "30"},
			{"city", "New York"},
		}

		for _, tc := range testCases {
			session.Set(tc.key, tc.value)
			value, ok := session.Get(tc.key)
			if !ok || value != tc.value {
				t.Errorf("SET/GET operation failed: key=%s, expected=%s, got=%s", tc.key, tc.value, value)
			}
		}
	})

	t.Run("DELETE", func(t *testing.T) {
		session.Set("todelete", "somevalue")
		session.Delete("todelete")
		_, ok := session.Get("todelete")
		if ok {
			t.Error("DELETE operation failed: key 'todelete' should have been deleted")
		}
	})

	t.Run("COUNT", func(t *testing.T) {
		session.Set("key1", "value1")
		session.Set("key2", "value1")
		session.Set("key3", "value2")

		count := session.Count("value1")
		if count != 2 {
			t.Errorf("COUNT operation failed: expected 2, got %d", count)
		}

		count = session.Count("value2")
		if count != 1 {
			t.Errorf("COUNT operation failed: expected 1, got %d", count)
		}

		count = session.Count("value3")
		if count != 0 {
			t.Errorf("COUNT operation failed: expected 0, got %d", count)
		}
	})
}

func TestTransaction(t *testing.T) {
	_, session, cleanup := setupTestDB(t)
	defer cleanup()

	t.Run("Commit", func(t *testing.T) {
		session.BeginTransaction()
		session.Set("a", "10")
		if err := session.CommitTransaction(); err != nil {
			t.Errorf("CommitTransaction failed: %v", err)
		}
		val, ok := session.Get("a")
		if !ok || val != "10" {
			t.Error("CommitTransaction failed: value not committed")
		}
	})

	t.Run("Rollback", func(t *testing.T) {
		session.BeginTransaction()
		session.Set("b", "20")
		if err := session.RollbackTransaction(); err != nil {
			t.Errorf("RollbackTransaction failed: %v", err)
		}
		_, ok := session.Get("b")
		if ok {
			t.Error("RollbackTransaction failed: value not rolled back")
		}
	})

	t.Run("Nested Transactions", func(t *testing.T) {
		session.BeginTransaction()
		session.Set("c", "30")
		session.BeginTransaction()
		session.Set("d", "40")
		session.CommitTransaction()
		val, ok := session.Get("d")
		if !ok || val != "40" {
			t.Error("Nested transaction commit failed")
		}
		session.RollbackTransaction()
		_, ok = session.Get("c")
		if ok {
			t.Error("Nested transaction rollback failed")
		}
	})
}

func TestPersistence(t *testing.T) {
	dir := t.TempDir()

	db, err := NewBriseDB(dir)
	if err != nil {
		t.Fatalf("Failed to create BriseDB: %v", err)
	}
	db.NewSession().Set("persisted", "true")
	db.Close()

	db2, err := NewBriseDB(dir)
	if err != nil {
		t.Fatalf("Failed to create BriseDB: %v", err)
	}
	defer db2.Close()

	val, ok := db2.NewSession().Get("persisted")
	if !ok || val != "true" {
		t.Error("Persistence failed: value not replayed from WAL")
	}
}

func TestTransactionWALBatchReplay(t *testing.T) {
	dir := t.TempDir()
	db, err := NewBriseDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if db != nil {
			db.Close()
		}
	})
	session := db.NewSession()
	if err := session.Set("deleted", "old"); err != nil {
		t.Fatal(err)
	}
	session.BeginTransaction()
	// The batch is larger than the previous replay scanner's 64 KiB limit.
	keys := []string{strings.Repeat("a", 34<<10), strings.Repeat("b", 34<<10)}
	for _, key := range keys {
		if err := session.Set(key, "new"); err != nil {
			t.Fatal(err)
		}
	}
	if err := session.Delete("deleted"); err != nil {
		t.Fatal(err)
	}
	if err := session.CommitTransaction(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = nil

	wal, err := os.ReadFile(filepath.Join(dir, "wal.log"))
	if err != nil {
		t.Fatal(err)
	}
	if lines := bytes.Split(bytes.TrimSpace(wal), []byte("\n")); len(lines) != 2 {
		t.Fatalf("WAL has %d records, want one standalone write and one transaction batch", len(lines))
	}
	if err := os.Remove(filepath.Join(dir, "index.hash")); err != nil {
		t.Fatal(err)
	}
	db, err = NewBriseDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	session = db.NewSession()
	for i, key := range keys {
		if got, ok := session.Get(key); !ok || got != "new" {
			t.Fatalf("replayed key %d = %q, present = %t", i, got, ok)
		}
	}
	if _, ok := session.Get("deleted"); ok {
		t.Fatal("replay restored a key deleted by the transaction")
	}
}

func TestOpenRepairsTornWALTail(t *testing.T) {
	for _, rebuild := range []bool{false, true} {
		t.Run(fmt.Sprintf("rebuild_index_%t", rebuild), func(t *testing.T) {
			dir := t.TempDir()
			db, err := NewBriseDB(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			session := db.NewSession()
			session.BeginTransaction()
			if err := session.Set("committed", "kept"); err != nil {
				t.Fatal(err)
			}
			if err := session.CommitTransaction(); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}

			walPath := filepath.Join(dir, "wal.log")
			complete, err := os.ReadFile(walPath)
			if err != nil {
				t.Fatal(err)
			}
			// Span multiple scan blocks so recovery must find the previous line.
			torn := `{"Type":"BATCH","Entries":[{"Type":"DELETE","Key":"committed"},{"Type":"SET","Key":"` +
				strings.Repeat("x", 9000)
			if err := os.WriteFile(walPath, append(bytes.Clone(complete), torn...), 0644); err != nil {
				t.Fatal(err)
			}
			indexPath := filepath.Join(dir, "index.hash")
			if rebuild {
				if err := os.Remove(indexPath); err != nil {
					t.Fatal(err)
				}
			}

			repaired, err := NewBriseDB(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer repaired.Close()
			if actual, err := os.ReadFile(walPath); err != nil || !bytes.Equal(actual, complete) {
				t.Fatalf("WAL after repair differs from the complete prefix, read error = %v", err)
			}
			if err := repaired.NewSession().Set("next", "appended"); err != nil {
				t.Fatal(err)
			}
			if err := repaired.Close(); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(indexPath); err != nil {
				t.Fatal(err)
			}

			recovered, err := NewBriseDB(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer recovered.Close()
			reader := recovered.NewSession()
			for key, want := range map[string]string{"committed": "kept", "next": "appended"} {
				if got, ok := reader.Get(key); !ok || got != want {
					t.Fatalf("replayed %q = %q, present = %t; want %q", key, got, ok, want)
				}
			}
		})
	}
}

func TestUncleanOpenRecoversCommittedWAL(t *testing.T) {
	const childDirEnv = "BRISEDB_TEST_CRASH_RECOVERY_DIR"
	if dir := os.Getenv(childDirEnv); dir != "" {
		db, err := NewBriseDB(dir, DBOptions{Fsync: FsyncAlways})
		if err != nil {
			t.Fatal(err)
		}
		session := db.NewSession()
		session.BeginTransaction()
		for _, key := range []string{"stable", "committed"} {
			if err := session.Set(key, "kept"); err != nil {
				t.Fatal(err)
			}
		}
		if err := session.CommitTransaction(); err != nil {
			t.Fatal(err)
		}
		// Simulate a crash after one bucket of the next transaction reached
		// disk, before its WAL batch was recorded.
		addr, err := db.volumes.Write([]byte("uncommitted"))
		if err != nil {
			t.Fatal(err)
		}
		if err := db.hindex.Set("stable", addr, 0); err != nil {
			t.Fatal(err)
		}
		if err := db.hindex.sync(); err != nil {
			t.Fatal(err)
		}
		os.Exit(0)
	}

	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestUncleanOpenRecoversCommittedWAL$")
	cmd.Env = append(os.Environ(), childDirEnv+"="+dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("crash helper: %v\n%s", err, out)
	}
	statePath := filepath.Join(dir, checkpointStateFile)
	if state, err := os.ReadFile(statePath); err != nil || string(state) != "dirty" {
		t.Fatalf("interrupted checkpoint state = %q, error = %v", state, err)
	}
	db, err := NewBriseDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	session := db.NewSession()
	for _, key := range []string{"stable", "committed"} {
		if got, ok := session.Get(key); !ok || got != "kept" {
			t.Fatalf("recovered %s = %q, present = %t", key, got, ok)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if state, err := os.ReadFile(statePath); err != nil || string(state) != "clean" {
		t.Fatalf("completed checkpoint state = %q, error = %v", state, err)
	}
}

func TestLegacyCheckpointPreservesIndexOnlyChanges(t *testing.T) {
	dir := t.TempDir()
	db, err := NewBriseDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	session := db.NewSession()
	if err := session.SetEX("legacy", "kept", time.Hour); err != nil {
		t.Fatal(err)
	}
	meta, ok := session.GetBlobMeta("legacy")
	if !ok {
		t.Fatal("missing legacy key")
	}
	// Emulate an older PERSIST operation that only updated index.hash.
	if err := db.hindex.Set("legacy", meta.Addr, 0); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, checkpointStateFile)); err != nil {
		t.Fatal(err)
	}
	upgraded, err := NewBriseDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := upgraded.Close(); err != nil {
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
	if got := recovered.NewSession().TTL("legacy"); got != -1 {
		t.Fatalf("legacy TTL after checkpoint recovery = %d, want -1", got)
	}
}

func TestTransactionWALWriteFailureRestoresIndex(t *testing.T) {
	dir := t.TempDir()
	db, err := NewBriseDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	writer := db.NewSession()
	if err := writer.SetEX("updated", "old", time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := writer.Set("deleted", "old"); err != nil {
		t.Fatal(err)
	}
	reader := db.NewSession()
	meta, ok := reader.GetBlobMeta("updated")
	if !ok {
		t.Fatal("missing original value")
	}
	done := make(chan error, 1)
	db.walCh <- walMsg{done: done}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := db.walFile.Close(); err != nil {
		t.Fatal(err)
	}

	writer.BeginTransaction()
	if err := writer.Set("updated", "new"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Set("added", "new"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Delete("deleted"); err != nil {
		t.Fatal(err)
	}
	if err := writer.CommitTransaction(); err == nil || !strings.Contains(err.Error(), "write WAL") {
		t.Fatalf("commit error = %v, want WAL write error", err)
	}
	if err := writer.RollbackTransaction(); err != nil {
		t.Fatalf("failed commit removed the transaction: %v", err)
	}

	assertOriginal := func(reader *Session) {
		t.Helper()
		for _, key := range []string{"updated", "deleted"} {
			if got, ok := reader.Get(key); !ok || got != "old" {
				t.Fatalf("%s = %q, present = %t; want original value", key, got, ok)
			}
		}
		if _, ok := reader.Get("added"); ok {
			t.Fatal("failed transaction published its new key")
		}
		if got, ok := reader.GetBlobMeta("updated"); !ok || got.ExpiresAt != meta.ExpiresAt {
			t.Fatalf("expiry = %d, present = %t; want %d", got.ExpiresAt, ok, meta.ExpiresAt)
		}
		if keys, err := reader.Keys("*"); err != nil || len(keys) != 2 {
			t.Fatalf("keys after failed transaction = %v, error = %v", keys, err)
		}
	}
	assertOriginal(reader)
	if err := db.Close(); err == nil {
		t.Fatal("expected close error from the closed WAL")
	}
	reopened, err := NewBriseDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	assertOriginal(reopened.NewSession())
}

func TestIndexBatchWriteFailureSkipsWAL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.hash")
	index, err := openHashIndex(path, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	original := NeedleAddr{VolumeID: 1, Size: 3}
	if err := index.Set("key", original, 0); err != nil {
		t.Fatal(err)
	}
	readOnly, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer readOnly.Close()
	writable := index.f
	index.f = readOnly
	defer func() { index.f = writable }()

	called := false
	err = index.applyBatch([]walEntry{{Type: "SET", Key: "key", VolumeID: 2}}, func() error {
		called = true
		return nil
	})
	if err == nil || called {
		t.Fatalf("index write failure = %v, WAL called = %t", err, called)
	}
	if got, _, ok := index.Get("key"); !ok || got != original {
		t.Fatalf("index address = %+v, present = %t; want %+v", got, ok, original)
	}
}

func TestCompactReplacesWALAndPreservesWrites(t *testing.T) {
	dir := t.TempDir()
	db, err := NewBriseDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	session := db.NewSession()
	if err := session.Set("removed", "old"); err != nil {
		t.Fatal(err)
	}
	if err := session.Delete("removed"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	db.walCh <- walMsg{done: done}
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	oldWAL, err := os.Open(db.walPath)
	if err != nil {
		t.Fatal(err)
	}
	defer oldWAL.Close()
	before, err := os.ReadFile(db.walPath)
	if err != nil {
		t.Fatal(err)
	}
	oldInfo, err := oldWAL.Stat()
	if err != nil {
		t.Fatal(err)
	}

	const writes = 32
	go func() {
		writer := db.NewSession()
		for i := 0; i < writes; i++ {
			if err := writer.Set(fmt.Sprintf("key-%d", i), "kept"); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	compactErr := db.Compact()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if compactErr != nil {
		t.Fatal(compactErr)
	}
	newInfo, err := os.Stat(db.walPath)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(oldInfo, newInfo) {
		t.Fatal("compaction reused the old WAL file")
	}
	previous := make([]byte, len(before))
	if _, err := oldWAL.ReadAt(previous, 0); err != nil || !bytes.Equal(previous, before) {
		t.Fatalf("compaction changed existing data in the old WAL: %v", err)
	}
	if err := session.Set("after", "kept"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "index.hash")); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewBriseDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	reader := reopened.NewSession()
	for i := 0; i < writes; i++ {
		key := fmt.Sprintf("key-%d", i)
		if got, ok := reader.Get(key); !ok || got != "kept" {
			t.Fatalf("replayed %s = %q, present = %t", key, got, ok)
		}
	}
	if got, ok := reader.Get("after"); !ok || got != "kept" {
		t.Fatalf("write after compaction = %q, present = %t", got, ok)
	}
	if _, ok := reader.Get("removed"); ok {
		t.Fatal("compaction restored a deleted key")
	}
}

func TestCompactRenameFailureKeepsActiveWAL(t *testing.T) {
	db, session, cleanup := setupTestDB(t)
	defer cleanup()
	walPath := db.walPath
	db.walPath = t.TempDir() // a WAL file cannot replace an existing directory
	err := db.Compact()
	if err == nil || !strings.Contains(err.Error(), "replace WAL") {
		t.Fatalf("compact rename error = %v", err)
	}
	if files, err := filepath.Glob(filepath.Join(filepath.Dir(db.walPath), ".wal-compact-*")); err != nil || len(files) != 0 {
		t.Fatalf("temporary WAL files after failure = %v, error = %v", files, err)
	}
	db.walPath = walPath
	if err := session.Set("after-failure", "kept"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(walPath)
	if err != nil || !bytes.Contains(data, []byte("after-failure")) {
		t.Fatalf("original WAL after failed compaction = %q, error = %v", data, err)
	}
}

func TestDeleteInTransaction(t *testing.T) {
	_, session, cleanup := setupTestDB(t)
	defer cleanup()

	session.Set("key", "value")

	session.BeginTransaction()
	session.Delete("key")
	val, ok := session.Get("key")
	if ok {
		t.Errorf("DELETE in transaction should hide key, got %q", val)
	}
	session.CommitTransaction()

	_, ok = session.Get("key")
	if ok {
		t.Error("DELETE committed but key still visible")
	}
}

func TestCountInTransaction(t *testing.T) {
	_, session, cleanup := setupTestDB(t)
	defer cleanup()

	session.Set("a", "foo")
	session.Set("b", "foo")

	session.BeginTransaction()
	session.Set("c", "foo")
	session.Delete("a")

	count := session.Count("foo")
	if count != 2 {
		t.Errorf("COUNT in transaction: expected 2, got %d", count)
	}

	session.RollbackTransaction()
}

func TestKeys(t *testing.T) {
	_, session, cleanup := setupTestDB(t)
	defer cleanup()

	session.Set("foo", "1")
	session.Set("bar", "2")
	session.Set("baz", "3")
	session.Set("qux", "4")

	t.Run("star matches all", func(t *testing.T) {
		keys, err := session.Keys("*")
		if err != nil {
			t.Fatalf("Keys: %v", err)
		}
		if len(keys) != 4 {
			t.Errorf("want 4 keys, got %d: %v", len(keys), keys)
		}
	})

	t.Run("prefix match", func(t *testing.T) {
		keys, _ := session.Keys("ba*")
		if len(keys) != 2 {
			t.Errorf("ba*: want 2, got %d: %v", len(keys), keys)
		}
	})

	t.Run("exact match", func(t *testing.T) {
		keys, _ := session.Keys("foo")
		if len(keys) != 1 || keys[0] != "foo" {
			t.Errorf("exact: want [foo], got %v", keys)
		}
	})

	t.Run("question mark", func(t *testing.T) {
		keys, _ := session.Keys("ba?")
		if len(keys) != 2 {
			t.Errorf("ba?: want 2, got %d: %v", len(keys), keys)
		}
	})

	t.Run("no match", func(t *testing.T) {
		keys, _ := session.Keys("xyz*")
		if len(keys) != 0 {
			t.Errorf("no match: want 0, got %d", len(keys))
		}
	})

	t.Run("sorted result", func(t *testing.T) {
		keys, _ := session.Keys("*")
		for i := 1; i < len(keys); i++ {
			if keys[i] < keys[i-1] {
				t.Errorf("not sorted: %v", keys)
			}
		}
	})
}

func TestGlobMatchingAndWorkLimit(t *testing.T) {
	for _, tc := range []struct {
		pattern, key string
		want         bool
	}{
		{"*ab?*z", "xxab1yyz", true},
		{"*ab?*z", "xxabyy", false},
		{"**", "", true},
		{"a?", "a", false},
		{"a*b", "ab", true},
	} {
		budget := 100
		got, err := matchGlob(tc.pattern, tc.key, &budget)
		if err != nil || got != tc.want {
			t.Fatalf("matchGlob(%q, %q) = %t, %v; want %t", tc.pattern, tc.key, got, err, tc.want)
		}
	}
	budget := 2
	if _, err := matchGlob("abc", "abc", &budget); err == nil {
		t.Fatal("matching continued after its work budget")
	}
}

func TestKeys_ExcludesExpired(t *testing.T) {
	_, session, cleanup := setupTestDB(t)
	defer cleanup()

	session.Set("live", "1")
	session.SetEX("dead", "2", 50*time.Millisecond)

	time.Sleep(60 * time.Millisecond)

	keys, _ := session.Keys("*")
	for _, k := range keys {
		if k == "dead" {
			t.Error("Keys should exclude expired keys")
		}
	}
}

func TestScan(t *testing.T) {
	_, session, cleanup := setupTestDB(t)
	defer cleanup()

	for i := 0; i < 10; i++ {
		session.Set(fmt.Sprintf("key%02d", i), "v")
	}

	t.Run("full scan", func(t *testing.T) {
		collected := map[string]bool{}
		cursor := 0
		for {
			next, keys := session.Scan(cursor, 3)
			for _, k := range keys {
				collected[k] = true
			}
			if next == 0 {
				break
			}
			cursor = next
		}
		if len(collected) != 10 {
			t.Errorf("scan collected %d keys, want 10", len(collected))
		}
	})

	t.Run("count larger than total", func(t *testing.T) {
		next, keys := session.Scan(0, 100)
		if next != 0 {
			t.Errorf("want cursor 0 (done), got %d", next)
		}
		if len(keys) != 10 {
			t.Errorf("want 10 keys, got %d", len(keys))
		}
	})

	t.Run("cursor past end", func(t *testing.T) {
		next, keys := session.Scan(999, 10)
		if next != 0 || len(keys) != 0 {
			t.Errorf("past end: want (0, []), got (%d, %v)", next, keys)
		}
	})
}

func TestTTL_BasicExpiry(t *testing.T) {
	_, session, cleanup := setupTestDB(t)
	defer cleanup()

	session.SetEX("k", "v", 50*time.Millisecond)

	// Key is visible before expiry
	val, ok := session.Get("k")
	if !ok || val != "v" {
		t.Fatalf("expected key before expiry, got (%q, %v)", val, ok)
	}

	time.Sleep(60 * time.Millisecond)

	// Lazy expiry: Get should report the key as absent
	_, ok = session.Get("k")
	if ok {
		t.Error("expected key to be expired, but Get returned true")
	}
}

func TestTTL_TTLMethod(t *testing.T) {
	_, session, cleanup := setupTestDB(t)
	defer cleanup()

	// Key not found → -2
	if got := session.TTL("missing"); got != -2 {
		t.Errorf("TTL missing key: want -2, got %d", got)
	}

	// Key with no expiry → -1
	session.Set("persist", "yes")
	if got := session.TTL("persist"); got != -1 {
		t.Errorf("TTL no-expiry key: want -1, got %d", got)
	}

	// Key with TTL → positive seconds
	session.SetEX("temp", "x", 10*time.Second)
	ttl := session.TTL("temp")
	if ttl <= 0 || ttl > 10 {
		t.Errorf("TTL with expiry: want 1-10, got %d", ttl)
	}
}

func TestTTL_Persist(t *testing.T) {
	_, session, cleanup := setupTestDB(t)
	defer cleanup()

	session.SetEX("k", "v", 10*time.Second)
	if got := session.TTL("k"); got <= 0 {
		t.Fatalf("expected positive TTL, got %d", got)
	}

	session.Persist("k")

	if got := session.TTL("k"); got != -1 {
		t.Errorf("after Persist: want -1, got %d", got)
	}
}

func TestPersistSurvivesWALReplay(t *testing.T) {
	dir := t.TempDir()
	db, err := NewBriseDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	session := db.NewSession()
	if err := session.SetEX("key", "value", time.Hour); err != nil {
		t.Fatal(err)
	}
	before, ok := session.GetBlobMeta("key")
	if !ok {
		t.Fatal("missing key before PERSIST")
	}
	if removed, err := session.PersistWithError("key"); err != nil || !removed {
		t.Fatalf("PERSIST = %t, %v", removed, err)
	}
	after, ok := session.GetBlobMeta("key")
	if !ok || before.Addr != after.Addr {
		t.Fatal("PERSIST moved the existing payload")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "index.hash")); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewBriseDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	reader := reopened.NewSession()
	if got, ok := reader.Get("key"); !ok || got != "value" || reader.TTL("key") != -1 {
		t.Fatalf("after WAL replay: value = %q, present = %t, TTL = %d", got, ok, reader.TTL("key"))
	}
}

func TestPersistRespectsTransactionBoundaries(t *testing.T) {
	db, writer, cleanup := setupTestDB(t)
	defer cleanup()
	reader := db.NewSession()
	if err := writer.SetEX("existing", "value", time.Hour); err != nil {
		t.Fatal(err)
	}
	writer.BeginTransaction()
	if removed, err := writer.PersistWithError("existing"); err != nil || !removed {
		t.Fatalf("PERSIST in transaction = %t, %v", removed, err)
	}
	if writer.TTL("existing") != -1 || reader.TTL("existing") <= 0 {
		t.Fatal("PERSIST was not isolated to its transaction")
	}
	if err := writer.RollbackTransaction(); err != nil {
		t.Fatal(err)
	}
	if writer.TTL("existing") <= 0 {
		t.Fatal("rollback lost the original TTL")
	}

	writer.BeginTransaction()
	if err := writer.SetEX("nested", "value", time.Hour); err != nil {
		t.Fatal(err)
	}
	writer.BeginTransaction()
	if removed, err := writer.PersistWithError("nested"); err != nil || !removed {
		t.Fatalf("PERSIST in savepoint = %t, %v", removed, err)
	}
	if err := writer.CommitTransaction(); err != nil {
		t.Fatal(err)
	}
	if err := writer.CommitTransaction(); err != nil {
		t.Fatal(err)
	}
	if reader.TTL("nested") != -1 {
		t.Fatal("nested PERSIST did not commit")
	}
}

func TestTTL_SetClearsTTL(t *testing.T) {
	_, session, cleanup := setupTestDB(t)
	defer cleanup()

	session.SetEX("k", "v1", 10*time.Second)
	session.Set("k", "v2") // plain Set should clear the TTL

	if got := session.TTL("k"); got != -1 {
		t.Errorf("Set should clear TTL: want -1, got %d", got)
	}
}

func TestTTL_WALPersistence(t *testing.T) {
	dir := t.TempDir()

	db, err := NewBriseDB(dir)
	if err != nil {
		t.Fatalf("NewBriseDB: %v", err)
	}
	s := db.NewSession()
	s.SetEX("alive", "yes", 10*time.Second)
	s.SetEX("dead", "no", 1*time.Millisecond)
	time.Sleep(10 * time.Millisecond)
	db.Close()

	db2, err := NewBriseDB(dir)
	if err != nil {
		t.Fatalf("NewBriseDB reload: %v", err)
	}
	defer db2.Close()
	s2 := db2.NewSession()

	if val, ok := s2.Get("alive"); !ok || val != "yes" {
		t.Errorf("non-expired key after reload: want yes, got (%q, %v)", val, ok)
	}
	if _, ok := s2.Get("dead"); ok {
		t.Error("expired key should not be present after reload")
	}
}

func TestTTL_CountExcludesExpired(t *testing.T) {
	_, session, cleanup := setupTestDB(t)
	defer cleanup()

	session.Set("a", "foo")
	session.SetEX("b", "foo", 50*time.Millisecond)

	if got := session.Count("foo"); got != 2 {
		t.Fatalf("before expiry: want 2, got %d", got)
	}

	time.Sleep(60 * time.Millisecond)

	if got := session.Count("foo"); got != 1 {
		t.Errorf("after expiry: want 1, got %d", got)
	}
}
