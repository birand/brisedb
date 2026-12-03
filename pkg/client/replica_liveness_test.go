package client

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func replicaPipe(t *testing.T, idle time.Duration) (*ReplicaConn, net.Conn) {
	t.Helper()
	client, primary := net.Pipe()
	t.Cleanup(func() {
		client.Close()
		primary.Close()
	})
	if err := primary.SetWriteDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	reader := &replicaReader{Conn: client}
	return &ReplicaConn{conn: client, r: bufio.NewReader(reader), reader: reader, liveIdleTimeout: idle}, primary
}

func TestReplicaHeartbeatArmsIdleTimeout(t *testing.T) {
	rc, primary := replicaPipe(t, 100*time.Millisecond)
	done := make(chan error, 1)
	go func() {
		done <- rc.Stream(func([]byte) error {
			t.Error("heartbeat was applied as an entry")
			return nil
		})
	}()
	if _, err := io.WriteString(primary, "!HEARTBEAT\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		var netErr net.Error
		if !errors.As(err, &netErr) || !netErr.Timeout() {
			t.Fatalf("Stream error = %v, want read timeout", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stream did not time out after heartbeat")
	}
}

func TestReplicaLegacyPrimaryMayRemainIdle(t *testing.T) {
	rc, primary := replicaPipe(t, 100*time.Millisecond)
	applied := errors.New("applied")
	done := make(chan error, 1)
	go func() {
		done <- rc.Stream(func(entry []byte) error {
			if string(entry) != "entry" {
				t.Errorf("entry = %q, want entry", entry)
			}
			return applied
		})
	}()
	select {
	case err := <-done:
		t.Fatalf("legacy stream stopped while idle: %v", err)
	case <-time.After(250 * time.Millisecond):
	}
	if _, err := io.WriteString(primary, "+entry\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, applied) {
			t.Fatalf("Stream error = %v, want applied", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("legacy stream did not apply entry")
	}
}

func TestReplicaHeartbeatTimeoutRefreshesDuringFrame(t *testing.T) {
	rc, primary := replicaPipe(t, 200*time.Millisecond)
	applied := errors.New("applied")
	entry := strings.Repeat("x", 5*1024)
	done := make(chan error, 1)
	go func() {
		done <- rc.Stream(func(got []byte) error {
			if string(got) != entry {
				t.Errorf("received entry length %d, want %d", len(got), len(entry))
			}
			return applied
		})
	}()
	if _, err := io.WriteString(primary, "!HEARTBEAT\n+"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if _, err := io.WriteString(primary, entry[i*1024:(i+1)*1024]); err != nil {
			t.Fatal(err)
		}
		time.Sleep(60 * time.Millisecond)
	}
	if _, err := io.WriteString(primary, "\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, applied) {
			t.Fatalf("Stream error = %v, want applied", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stream did not apply progressing frame")
	}
}

// snapshotPrimary accepts a single replica handshake and leaves the connection
// under the test's control, so tests exercise actual socket read deadlines.
func snapshotPrimary(t *testing.T) (string, <-chan net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
			conn.Close()
			return
		}
		line, err := bufio.NewReader(conn).ReadString('\n')
		if err != nil || line != "REPLICATE\n" {
			conn.Close()
			return
		}
		if err := conn.SetReadDeadline(time.Time{}); err != nil {
			conn.Close()
			return
		}
		accepted <- conn
	}()
	return ln.Addr().String(), accepted
}

func acceptSnapshotPrimary(t *testing.T, accepted <-chan net.Conn) net.Conn {
	t.Helper()
	select {
	case conn := <-accepted:
		t.Cleanup(func() { conn.Close() })
		return conn
	case <-time.After(2 * time.Second):
		t.Fatal("replica did not complete handshake")
		return nil
	}
}

func TestReplicaSnapshotIdleTimeout(t *testing.T) {
	addr, accepted := snapshotPrimary(t)
	done := make(chan error, 1)
	go func() {
		_, err := DialReplicaWithOptions(context.Background(), addr, ReplicaOptions{SnapshotIdleTimeout: 100 * time.Millisecond}, func([]byte) error { return nil })
		done <- err
	}()
	primary := acceptSnapshotPrimary(t, accepted)
	// An incomplete frame must also time out, not only an empty snapshot.
	if _, err := io.WriteString(primary, "+partial"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		var netErr net.Error
		if !errors.As(err, &netErr) || !netErr.Timeout() {
			t.Fatalf("dial error = %v, want read timeout", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("snapshot did not time out")
	}
}

func TestReplicaSnapshotProgressAndLiveDeadlineClearance(t *testing.T) {
	addr, accepted := snapshotPrimary(t)
	type result struct {
		rc  *ReplicaConn
		err error
	}
	done := make(chan result, 1)
	go func() {
		rc, err := DialReplicaWithOptions(context.Background(), addr, ReplicaOptions{SnapshotIdleTimeout: 200 * time.Millisecond}, func(entry []byte) error {
			if string(entry) != "entry" {
				t.Errorf("snapshot entry = %q, want entry", entry)
			}
			return nil
		})
		done <- result{rc, err}
	}()
	primary := acceptSnapshotPrimary(t, accepted)
	// The snapshot and even the READY marker take longer than the timeout in
	// total, but each socket read arrives within the inactivity interval.
	for _, part := range []string{"+en", "try\n", "+RE", "AD", "Y\n"} {
		if _, err := io.WriteString(primary, part); err != nil {
			t.Fatal(err)
		}
		time.Sleep(70 * time.Millisecond)
	}
	var rc *ReplicaConn
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("dial: %v", got.err)
		}
		rc = got.rc
	case <-time.After(2 * time.Second):
		t.Fatal("snapshot did not finish")
	}
	defer rc.Close()
	applied := errors.New("live entry applied")
	streamDone := make(chan error, 1)
	go func() { streamDone <- rc.Stream(func([]byte) error { return applied }) }()
	select {
	case err := <-streamDone:
		t.Fatalf("legacy live stream stopped while idle: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if _, err := io.WriteString(primary, "+live\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-streamDone:
		if !errors.Is(err, applied) {
			t.Fatalf("stream error = %v, want applied", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("live entry was not applied")
	}
}

func TestReplicaSnapshotIdleTimeoutDisabled(t *testing.T) {
	addr, accepted := snapshotPrimary(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		rc, err := DialReplicaWithOptions(ctx, addr, ReplicaOptions{}, func([]byte) error { return nil })
		if rc != nil {
			rc.Close()
		}
		done <- err
	}()
	primary := acceptSnapshotPrimary(t, accepted)
	select {
	case err := <-done:
		t.Fatalf("snapshot stopped while idle with timeout disabled: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if _, err := io.WriteString(primary, "+READY\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("snapshot did not finish")
	}
}

func TestReplicaSnapshotIdleTimeoutRejectsNegativeBeforeDial(t *testing.T) {
	// An invalid address distinguishes option validation from a dial failure.
	_, err := DialReplicaWithOptions(context.Background(), "not a valid address", ReplicaOptions{SnapshotIdleTimeout: -time.Nanosecond}, func([]byte) error { return nil })
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "snapshot") || strings.Contains(strings.ToLower(err.Error()), "dial") {
		t.Fatalf("error = %v, want snapshot timeout validation before dial", err)
	}
}

func TestReplicaConnectTimeoutStalledTLS(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration
	}{
		{name: "bounded", timeout: 100 * time.Millisecond},
		{name: "disabled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			accepted := make(chan net.Conn, 1)
			go func() {
				conn, err := ln.Accept()
				if err == nil {
					accepted <- conn
				}
			}()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				rc, err := DialReplicaWithOptions(ctx, ln.Addr().String(), ReplicaOptions{ConnectTimeout: tc.timeout, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12}}, func([]byte) error { return nil })
				if rc != nil {
					rc.Close()
				}
				done <- err
			}()
			var conn net.Conn
			select {
			case conn = <-accepted:
				defer conn.Close()
			case <-time.After(2 * time.Second):
				t.Fatal("connection was not accepted")
			}
			if tc.timeout == 0 {
				select {
				case err := <-done:
					t.Fatalf("TLS handshake ended with timeout disabled: %v", err)
				case <-time.After(300 * time.Millisecond):
				}
				cancel()
			}
			select {
			case err := <-done:
				if tc.timeout == 0 {
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("error = %v, want cancellation", err)
					}
				} else if !errors.Is(err, context.DeadlineExceeded) {
					var netErr net.Error
					if !errors.As(err, &netErr) || !netErr.Timeout() {
						t.Fatalf("error = %v, want connect timeout", err)
					}
				}
			case <-time.After(2 * time.Second):
				t.Fatal("TLS handshake did not stop")
			}
		})
	}
}

func TestReplicaConnectTimeoutDoesNotLimitSnapshot(t *testing.T) {
	addr, accepted := snapshotPrimary(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		rc, err := DialReplicaWithOptions(ctx, addr, ReplicaOptions{ConnectTimeout: 100 * time.Millisecond}, func([]byte) error { return nil })
		if rc != nil {
			rc.Close()
		}
		done <- err
	}()
	primary := acceptSnapshotPrimary(t, accepted)
	select {
	case err := <-done:
		t.Fatalf("snapshot ended after connect timeout: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if _, err := io.WriteString(primary, "+READY\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("snapshot did not finish")
	}
}

func TestReplicaConnectTimeoutRejectsNegativeBeforeDial(t *testing.T) {
	_, err := DialReplicaWithOptions(context.Background(), "not a valid address", ReplicaOptions{ConnectTimeout: -time.Nanosecond}, func([]byte) error { return nil })
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "connect") || strings.Contains(strings.ToLower(err.Error()), "dial") {
		t.Fatalf("error = %v, want connect timeout validation before dial", err)
	}
}
