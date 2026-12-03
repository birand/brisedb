package client

import (
	"bufio"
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
