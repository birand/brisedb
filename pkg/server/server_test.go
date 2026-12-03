package server

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/birand/brisedb/pkg/brisedb"
)

func TestTCPCommandSizeLimit(t *testing.T) {
	const limit = 16
	db, err := brisedb.NewBriseDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	srv := &Server{db: db, readTimeout: 5 * time.Second, maxCommandBytes: limit}
	primary, conn := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.handleConn(primary)
	}()
	defer func() {
		conn.Close()
		<-done
	}()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	for _, tc := range []struct{ command, reply string }{
		{"SET key 12345678\r\n", "+OK\n"},
		{"GET key\n", "+12345678\n"},
		{"SET key 123456789\n", "-ERROR: command exceeds 16 bytes\n"},
	} {
		if _, err := io.WriteString(conn, tc.command); err != nil {
			t.Fatal(err)
		}
		if got, err := reader.ReadString('\n'); err != nil || got != tc.reply {
			t.Fatalf("command %q: reply = %q, error = %v, want %q", tc.command, got, err, tc.reply)
		}
	}
	if _, err := reader.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("connection after oversize command: %v, want EOF", err)
	}
	if got, ok := db.NewSession().Get("key"); !ok || got != "12345678" {
		t.Fatalf("stored value = %q, present = %t", got, ok)
	}
}

func TestDefaultCommandScannerAcceptsLargeValue(t *testing.T) {
	line := "SET key " + strings.Repeat("v", bufio.MaxScanTokenSize)
	scanner := newCommandScanner(strings.NewReader(line+"\n"), defaultMaxCommandBytes)
	if !scanner.Scan() || scanner.Text() != line || scanner.Err() != nil {
		t.Fatalf("scanner rejected a command within the default limit: %v", scanner.Err())
	}
}

func TestCommandScannerRequiresLineEnding(t *testing.T) {
	scanner := newCommandScanner(strings.NewReader("SET key value"), 32)
	if scanner.Scan() || scanner.Err() != nil {
		t.Fatalf("unterminated command was not discarded: %v", scanner.Err())
	}
}

type firstWriteGate struct {
	net.Conn
	once sync.Once
	gate <-chan struct{}
}

func (c *firstWriteGate) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.once.Do(func() { <-c.gate })
	return n, err
}

func TestReplicationStreamsSnapshotBeforeLiveUpdates(t *testing.T) {
	t.Run("live update follows snapshot", func(t *testing.T) {
		testReplicationSnapshotStream(t, false)
	})
	t.Run("unreadable record aborts snapshot", func(t *testing.T) {
		testReplicationSnapshotStream(t, true)
	})
}

func testReplicationSnapshotStream(t *testing.T, corruptNext bool) {
	db, err := brisedb.NewBriseDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	session := db.NewSession()
	keys := []string{"first", "second"}
	for _, key := range keys {
		if err := session.Set(key, "old"); err != nil {
			t.Fatal(err)
		}
	}
	primary, replica := net.Pipe()
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	done := make(chan struct{})
	srv := &Server{db: db, readTimeout: 5 * time.Second}
	go func() {
		defer close(done)
		srv.handleConn(&firstWriteGate{Conn: primary, gate: gate})
	}()
	defer func() {
		release()
		replica.Close()
		<-done
	}()
	if err := replica.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintln(replica, "REPLICATE"); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(replica)
	readEntry := func() (key, value string) {
		t.Helper()
		line, err := reader.ReadString('\n')
		if err != nil || !strings.HasPrefix(line, "+") {
			t.Fatalf("snapshot entry = %q, error = %v", line, err)
		}
		var entry struct {
			Key, Value string
		}
		if err := json.Unmarshal([]byte(line[1:]), &entry); err != nil {
			t.Fatal(err)
		}
		return entry.Key, entry.Value
	}
	first, value := readEntry()
	if (first != keys[0] && first != keys[1]) || value != "old" {
		t.Fatalf("first snapshot entry = (%q, %q)", first, value)
	}
	other := keys[0]
	if first == other {
		other = keys[1]
	}
	if corruptNext {
		meta, ok := session.GetBlobMeta(other)
		if !ok {
			t.Fatalf("no address for snapshot key %q", other)
		}
		var volumePath string
		for _, info := range db.VolumeStats() {
			if info.VolumeID == meta.Addr.VolumeID {
				volumePath = info.Path
				break
			}
		}
		file, err := os.OpenFile(volumePath, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.WriteAt([]byte("bad"), int64(meta.Addr.Offset)+8); err != nil {
			file.Close()
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
		release()
		if line, err := reader.ReadString('\n'); line != "" || !errors.Is(err, io.EOF) {
			t.Fatalf("incomplete snapshot continued with %q, error = %v", line, err)
		}
		return
	}
	if err := session.Set(first, "new"); err != nil {
		t.Fatal(err)
	}
	release()
	if key, value := readEntry(); key != other || value != "old" {
		t.Fatalf("remaining snapshot entry = (%q, %q), want (%q, old)", key, value, other)
	}
	if line, err := reader.ReadString('\n'); err != nil || line != "+READY\n" {
		t.Fatalf("snapshot terminator = %q, error = %v", line, err)
	}
	if key, value := readEntry(); key != first || value != "new" {
		t.Fatalf("queued update = (%q, %q), want (%q, new)", key, value, first)
	}
}

func TestReplicationDisconnectsBlockedWriterOnOverflow(t *testing.T) {
	db, err := brisedb.NewBriseDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	primary, replica := net.Pipe()
	defer primary.Close()
	defer replica.Close()
	if err := replica.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}

	srv := &Server{db: db}
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.handleReplicate(primary, bufio.NewWriter(primary), &sync.Mutex{}, replicationHeartbeatInterval)
	}()
	line, err := bufio.NewReader(replica).ReadString('\n')
	if err != nil || line != "+READY\n" {
		t.Fatalf("replication ready = %q, error = %v", line, err)
	}
	session := db.NewSession()
	// Leave the first live network write blocked and overrun the queue.
	for i := 0; i < 4098; i++ {
		if err := session.Set("key", "value"); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("overflow did not interrupt the blocked replication write")
	}
}

func TestReplicationSendsHeartbeatAfterSnapshot(t *testing.T) {
	db, err := brisedb.NewBriseDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	primary, replica := net.Pipe()
	srv := &Server{db: db}
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.handleReplicate(primary, bufio.NewWriter(primary), &sync.Mutex{}, time.Millisecond)
	}()
	defer func() {
		replica.Close()
		<-done
	}()
	if err := replica.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(replica)
	for _, want := range []string{"+READY\n", "!HEARTBEAT\n", "!HEARTBEAT\n"} {
		if line, err := reader.ReadString('\n'); err != nil || line != want {
			t.Fatalf("replication line = %q, error = %v, want %q", line, err, want)
		}
	}
}

func TestReplicationUsesConfiguredQueueByteLimit(t *testing.T) {
	db, err := brisedb.NewBriseDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	srv, err := NewWithOptions(db, "127.0.0.1:0", Options{MaxReplicaQueueBytes: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown()
	primary, replica := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.handleConn(primary)
	}()
	defer func() {
		replica.Close()
		<-done
	}()
	if err := replica.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintln(replica, "REPLICATE"); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(replica)
	if line, err := reader.ReadString('\n'); err != nil || line != "+READY\n" {
		t.Fatalf("replication ready = %q, error = %v", line, err)
	}
	session := db.NewSession()
	// Keep the first write blocked so it remains charged against the limit.
	for _, value := range []string{"first", "second"} {
		if err := session.Set("key", value); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("replication did not stop after exceeding the configured byte limit")
	}
}

func TestReplicationConnectionLimitReleasesSlot(t *testing.T) {
	db, err := brisedb.NewBriseDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	srv := &Server{
		db: db, readTimeout: 5 * time.Second, replicationToken: "replication-test",
		maxReplicaConnections: 1,
	}

	connect := func() (net.Conn, *bufio.Reader, <-chan struct{}) {
		t.Helper()
		primary, client := net.Pipe()
		done := make(chan struct{})
		if err := client.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		go func() {
			defer close(done)
			srv.handleConn(primary)
		}()
		t.Cleanup(func() {
			client.Close()
			<-done
		})
		return client, bufio.NewReader(client), done
	}
	check := func(conn net.Conn, reader *bufio.Reader, command, want string) {
		t.Helper()
		if _, err := fmt.Fprintln(conn, command); err != nil {
			t.Fatal(err)
		}
		if line, err := reader.ReadString('\n'); err != nil || line != want+"\n" {
			t.Fatalf("reply to %q = %q, error = %v, want %q", command, line, err, want)
		}
	}

	first, reader, firstDone := connect()
	check(first, reader, "REPLICATE replication-test", "+READY")
	invalid, reader, _ := connect()
	check(invalid, reader, "REPLICATE invalid", "-ERROR: replication authentication required")
	extra, reader, _ := connect()
	check(extra, reader, "REPLICATE replication-test", "-ERROR: replication connection limit reached")
	normal, reader, _ := connect()
	check(normal, reader, "GET missing", "+nil")

	first.Close()
	select {
	case <-firstDone:
	case <-time.After(5 * time.Second):
		t.Fatal("replication handler did not stop after disconnect")
	}
	next, reader, _ := connect()
	check(next, reader, "REPLICATE replication-test", "+READY")
}

func TestTCPConnectionLimit(t *testing.T) {
	db, err := brisedb.NewBriseDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	srv, err := NewWithOptions(db, "127.0.0.1:0", Options{MaxConnections: 1})
	if err != nil {
		t.Fatal(err)
	}
	go srv.Start()
	defer srv.Shutdown()

	first, err := net.Dial("tcp", srv.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	first.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := fmt.Fprintln(first, "GET missing"); err != nil {
		t.Fatal(err)
	}
	if reply, err := bufio.NewReader(first).ReadString('\n'); err != nil || reply != "+nil\n" {
		t.Fatalf("active connection reply = %q, error = %v", reply, err)
	}
	second, err := net.Dial("tcp", srv.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	second.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := bufio.NewReader(second).ReadByte(); err == nil {
		t.Fatal("connection above the limit stayed open")
	} else if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
		t.Fatal("connection above the limit was not closed")
	}
}

func TestTCPIdleReadDeadline(t *testing.T) {
	db, err := brisedb.NewBriseDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	srv, err := NewWithOptions(db, "127.0.0.1:0", Options{ReadTimeout: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	go srv.Start()
	defer srv.Shutdown()
	conn, err := net.Dial("tcp", srv.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := bufio.NewReader(conn).ReadByte(); err == nil {
		t.Fatal("idle connection stayed open")
	} else if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
		t.Fatal("server did not close the idle connection")
	}
}

// startTestServer spins up a server on a random port and returns a cleanup func.
func startTestServer(t *testing.T) (addr string, cleanup func()) {
	t.Helper()
	walPath := t.TempDir() + "/wal.log"
	db, err := brisedb.NewBriseDB(walPath)
	if err != nil {
		t.Fatalf("NewBriseDB: %v", err)
	}
	srv, err := New(db, "127.0.0.1:0")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	go srv.Start()
	return srv.Addr(), func() {
		srv.Shutdown()
		db.Close()
	}
}

// client dials the server and returns a send/recv helper plus a close func.
func client(t *testing.T, addr string) (send func(string) string, close func()) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	r := bufio.NewReader(conn)
	sendFn := func(cmd string) string {
		fmt.Fprintf(conn, "%s\n", cmd)
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("read response to %q: %v", cmd, err)
		}
		return strings.TrimRight(line, "\n")
	}
	return sendFn, func() { conn.Close() }
}

func TestTextKeyListsRejectUnrepresentableKeysBeforeHeader(t *testing.T) {
	db, err := brisedb.NewBriseDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	session := db.NewSession()
	if err := session.Set("normal", "value"); err != nil {
		t.Fatal(err)
	}
	if err := session.Set("two\nlines", "value"); err != nil {
		t.Fatal(err)
	}
	srv, err := New(db, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Start()
	defer srv.Shutdown()
	send, closeConn := client(t, srv.Addr())
	defer closeConn()
	for _, command := range []string{"KEYS *", "SCAN 0"} {
		if got := send(command); got != "-ERROR: keys cannot be represented as text lines" {
			t.Fatalf("%s response = %q", command, got)
		}
	}
	if got := send("GET normal"); got != "+value" {
		t.Fatalf("connection out of sync, got %q", got)
	}
}

func TestVolumeInfoOmitsStoragePaths(t *testing.T) {
	addr, cleanup := startTestServer(t)
	defer cleanup()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := fmt.Fprintln(conn, "VOLINFO"); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	if count, err := reader.ReadString('\n'); err != nil || count != "+1\n" {
		t.Fatalf("VOLINFO count = %q, error = %v", count, err)
	}
	if row, err := reader.ReadString('\n'); err != nil || row != "+0 - 0\n" {
		t.Fatalf("VOLINFO row = %q, error = %v", row, err)
	}
}

func TestServerSetGet(t *testing.T) {
	addr, cleanup := startTestServer(t)
	defer cleanup()

	send, close := client(t, addr)
	defer close()

	if got := send("SET name Alice"); got != "+OK" {
		t.Errorf("SET: want +OK, got %q", got)
	}
	if got := send("GET name"); got != "+Alice" {
		t.Errorf("GET: want +Alice, got %q", got)
	}
}

func TestServerGetMissing(t *testing.T) {
	addr, cleanup := startTestServer(t)
	defer cleanup()

	send, close := client(t, addr)
	defer close()

	if got := send("GET missing"); got != "+nil" {
		t.Errorf("GET missing: want +nil, got %q", got)
	}
}

func TestServerDelete(t *testing.T) {
	addr, cleanup := startTestServer(t)
	defer cleanup()

	send, close := client(t, addr)
	defer close()

	send("SET x 1")
	if got := send("DELETE x"); got != "+OK" {
		t.Errorf("DELETE: want +OK, got %q", got)
	}
	if got := send("GET x"); got != "+nil" {
		t.Errorf("GET after DELETE: want +nil, got %q", got)
	}
}

func TestServerCount(t *testing.T) {
	addr, cleanup := startTestServer(t)
	defer cleanup()

	send, close := client(t, addr)
	defer close()

	send("SET a foo")
	send("SET b foo")
	send("SET c bar")

	if got := send("COUNT foo"); got != "+2" {
		t.Errorf("COUNT foo: want +2, got %q", got)
	}
	if got := send("COUNT bar"); got != "+1" {
		t.Errorf("COUNT bar: want +1, got %q", got)
	}
	if got := send("COUNT baz"); got != "+0" {
		t.Errorf("COUNT baz: want +0, got %q", got)
	}
}

func TestServerTransaction_NestingLimit(t *testing.T) {
	addr, cleanup := startTestServer(t)
	defer cleanup()
	send, closeConn := client(t, addr)
	defer closeConn()
	for i := 0; i < brisedb.MaxTransactionDepth; i++ {
		if reply := send("BEGIN"); reply != "+OK" {
			t.Fatalf("BEGIN at depth %d = %q", i, reply)
		}
	}
	if reply := send("BEGIN"); !strings.HasPrefix(reply, "-transaction nesting limit") {
		t.Fatalf("BEGIN beyond the limit = %q", reply)
	}
	if reply := send("ROLLBACK"); reply != "+OK" {
		t.Fatalf("ROLLBACK = %q", reply)
	}
	if reply := send("BEGIN"); reply != "+OK" {
		t.Fatalf("BEGIN after ROLLBACK = %q", reply)
	}
}

func TestServerTransaction_Commit(t *testing.T) {
	addr, cleanup := startTestServer(t)
	defer cleanup()

	send, close := client(t, addr)
	defer close()

	send("BEGIN")
	send("SET k v")
	if got := send("COMMIT"); got != "+OK" {
		t.Errorf("COMMIT: want +OK, got %q", got)
	}
	if got := send("GET k"); got != "+v" {
		t.Errorf("GET after COMMIT: want +v, got %q", got)
	}
}

func TestServerTransaction_Rollback(t *testing.T) {
	addr, cleanup := startTestServer(t)
	defer cleanup()

	send, close := client(t, addr)
	defer close()

	send("BEGIN")
	send("SET k v")
	if got := send("ROLLBACK"); got != "+OK" {
		t.Errorf("ROLLBACK: want +OK, got %q", got)
	}
	if got := send("GET k"); got != "+nil" {
		t.Errorf("GET after ROLLBACK: want +nil, got %q", got)
	}
}

func TestServerTransaction_IsolatedSessions(t *testing.T) {
	addr, cleanup := startTestServer(t)
	defer cleanup()

	// Two independent clients — each has its own transaction context.
	send1, close1 := client(t, addr)
	defer close1()
	send2, close2 := client(t, addr)
	defer close2()

	send1("BEGIN")
	send1("SET shared 1")

	// Client 2 should not see the uncommitted write from client 1.
	if got := send2("GET shared"); got != "+nil" {
		t.Errorf("isolation: client2 saw uncommitted write, got %q", got)
	}

	send1("COMMIT")

	// After commit, client 2 sees the value.
	if got := send2("GET shared"); got != "+1" {
		t.Errorf("after commit: client2 want +1, got %q", got)
	}
}

func TestServerCommitWithNoTransaction(t *testing.T) {
	addr, cleanup := startTestServer(t)
	defer cleanup()

	send, close := client(t, addr)
	defer close()

	if got := send("COMMIT"); !strings.HasPrefix(got, "-") {
		t.Errorf("COMMIT with no tx: want error, got %q", got)
	}
}

func TestServerRollbackWithNoTransaction(t *testing.T) {
	addr, cleanup := startTestServer(t)
	defer cleanup()

	send, close := client(t, addr)
	defer close()

	if got := send("ROLLBACK"); !strings.HasPrefix(got, "-") {
		t.Errorf("ROLLBACK with no tx: want error, got %q", got)
	}
}

func TestServerUnknownCommand(t *testing.T) {
	addr, cleanup := startTestServer(t)
	defer cleanup()

	send, close := client(t, addr)
	defer close()

	if got := send("FOOBAR"); !strings.HasPrefix(got, "-") {
		t.Errorf("unknown command: want error, got %q", got)
	}
}

func TestServerMissingArgs(t *testing.T) {
	addr, cleanup := startTestServer(t)
	defer cleanup()

	send, close := client(t, addr)
	defer close()

	cases := []string{"SET key", "GET", "DELETE", "COUNT"}
	for _, cmd := range cases {
		if got := send(cmd); !strings.HasPrefix(got, "-") {
			t.Errorf("%q: want error response, got %q", cmd, got)
		}
	}
}

func TestServerStop(t *testing.T) {
	addr, cleanup := startTestServer(t)
	defer cleanup()

	send, close := client(t, addr)
	defer close()

	if got := send("STOP"); got != "+OK" {
		t.Errorf("STOP: want +OK, got %q", got)
	}
}

func TestServerConcurrentClients(t *testing.T) {
	addr, cleanup := startTestServer(t)
	defer cleanup()

	const n = 20
	errs := make(chan string, n)

	for i := 0; i < n; i++ {
		go func(i int) {
			send, close := client(t, addr)
			defer close()
			key := fmt.Sprintf("key%d", i)
			val := fmt.Sprintf("val%d", i)
			send(fmt.Sprintf("SET %s %s", key, val))
			got := send(fmt.Sprintf("GET %s", key))
			if got != "+"+val {
				errs <- fmt.Sprintf("client %d: want +%s, got %q", i, val, got)
			} else {
				errs <- ""
			}
		}(i)
	}

	for i := 0; i < n; i++ {
		if msg := <-errs; msg != "" {
			t.Error(msg)
		}
	}
}
