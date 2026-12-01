package client_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/birand/brisedb/pkg/access"
	"github.com/birand/brisedb/pkg/blobserver"
	"github.com/birand/brisedb/pkg/brisedb"
	"github.com/birand/brisedb/pkg/client"
	"github.com/birand/brisedb/pkg/server"
)

func TestTCPClientRolesAndReplicationIsolation(t *testing.T) {
	db, err := brisedb.NewBriseDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	srv, err := server.NewWithOptions(db, "127.0.0.1:0", server.Options{
		ClientTokens: access.Tokens{Read: "read-test", Write: "write-test", Admin: "admin-test"},
	})
	if err != nil {
		t.Fatal(err)
	}
	go srv.Start()
	defer srv.Shutdown()

	open := func(token string) *client.Client {
		t.Helper()
		conn, err := client.Dial(srv.Addr())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		if token != "" {
			if err := conn.Auth(token); err != nil {
				t.Fatal(err)
			}
		}
		return conn
	}
	anonymous := open("")
	if _, _, err := anonymous.Get("key"); err == nil {
		t.Fatal("anonymous read accepted")
	}
	writer := open("write-test")
	if err := writer.Set("key", "value"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Compact(); err == nil {
		t.Fatal("writer was allowed to compact")
	}
	reader := open("read-test")
	if got, ok, err := reader.Get("key"); err != nil || !ok || got != "value" {
		t.Fatalf("authorized read = %q, present = %t, error = %v", got, ok, err)
	}
	if err := reader.Delete("key"); err == nil {
		t.Fatal("reader was allowed to delete")
	}
	if err := open("admin-test").Compact(); err != nil {
		t.Fatal(err)
	}
	replica, err := client.DialReplicaWithToken(context.Background(), srv.Addr(), "admin-test", func([]byte) error {
		t.Error("client token received a replication snapshot entry")
		return nil
	})
	if err == nil {
		replica.Close()
		t.Fatal("replication was enabled without a replication token")
	}
}

func TestTLSClientAndReplicaVerifyServerIdentity(t *testing.T) {
	certServer := httptest.NewTLSServer(http.NotFoundHandler())
	defer certServer.Close()
	roots := x509.NewCertPool()
	roots.AddCert(certServer.Certificate())
	db, err := brisedb.NewBriseDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	srv, err := server.NewWithOptions(db, "127.0.0.1:0", server.Options{
		TLSConfig:        &tls.Config{Certificates: certServer.TLS.Certificates, MinVersion: tls.VersionTLS12},
		ReplicationToken: "test-replica-token",
	})
	if err != nil {
		t.Fatal(err)
	}
	go srv.Start()
	defer srv.Shutdown()
	trusted := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	conn, err := client.DialTLS(srv.Addr(), trusted)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.Set("key", "value"); err != nil {
		t.Fatal(err)
	}
	entries := 0
	replica, err := client.DialReplicaWithOptions(context.Background(), srv.Addr(),
		client.ReplicaOptions{TLSConfig: trusted, Token: "test-replica-token"}, func([]byte) error {
			entries++
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	defer replica.Close()
	if entries != 1 {
		t.Fatalf("TLS replica received %d entries, want 1", entries)
	}
	for _, cfg := range []*tls.Config{
		{RootCAs: x509.NewCertPool()},
		{RootCAs: roots, ServerName: "wrong.example"},
	} {
		if conn, err := client.DialTLS(srv.Addr(), cfg); err == nil {
			conn.Close()
			t.Fatal("TLS accepted an untrusted server identity")
		}
	}
}

func TestReplicationRequiresConfiguredToken(t *testing.T) {
	db, err := brisedb.NewBriseDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.NewSession().Set("key", "value"); err != nil {
		t.Fatal(err)
	}
	srv, err := server.NewWithReplicationToken(db, "127.0.0.1:0", "replica-test-token")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Start()
	defer srv.Shutdown()
	for _, token := range []string{"", "wrong", "replica-test-token"} {
		entries := 0
		conn, err := client.DialReplicaWithToken(context.Background(), srv.Addr(), token, func([]byte) error {
			entries++
			return nil
		})
		if token == "replica-test-token" {
			if err != nil || entries != 1 {
				t.Fatalf("authorized replication received %d entries, error = %v", entries, err)
			}
			conn.Close()
		} else if err == nil || entries != 0 {
			if conn != nil {
				conn.Close()
			}
			t.Fatalf("unauthorized replication received %d entries, error = %v", entries, err)
		}
	}
}

func TestReplication_BinaryBlobSnapshotAndLiveHTTPUpload(t *testing.T) {
	primaryAddr, primary := startPrimary(t)
	httpServer := httptest.NewServer(blobserver.New(primary, nil).Handler())
	defer httpServer.Close()
	put := func(key string, data []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPut, httpServer.URL+"/v1/blobs/"+key+"?ttl=1h", bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := httpServer.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			body, _ := io.ReadAll(resp.Body)
			t.Fatalf("upload %s: HTTP %d: %s", key, resp.StatusCode, body)
		}
	}

	snapshot := []byte{0xff, 0, 0x80, '\n'}
	put("snapshot", snapshot)
	replica, err := brisedb.NewBriseDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer replica.Close()
	conn, err := client.DialReplica(primaryAddr, replica.ApplyReplicationEntry)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	assertBlob := func(key string, want []byte) {
		t.Helper()
		primaryMeta, primaryOK := primary.NewSession().GetBlobMeta(key)
		session := replica.NewSession()
		meta, ok := session.GetBlobMeta(key)
		if !primaryOK || !ok || meta.ExpiresAt != primaryMeta.ExpiresAt {
			t.Fatalf("%s expiry = %d, present = %t; primary expiry = %d, present = %t",
				key, meta.ExpiresAt, ok, primaryMeta.ExpiresAt, primaryOK)
		}
		got, err := session.ReadBlobAt(meta.Addr, 0, -1)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s = %x, error = %v; want %x", key, got, err, want)
		}
	}
	assertBlob("snapshot", snapshot)

	live := []byte{0xc0, 0xaf, 0, '\r', '\n', 0xfe}
	put("live", live)
	applied := errors.New("live entry applied")
	done := make(chan error, 1)
	go func() {
		done <- conn.Stream(func(entry []byte) error {
			if err := replica.ApplyReplicationEntry(entry); err != nil {
				return err
			}
			return applied
		})
	}()
	select {
	case err := <-done:
		if !errors.Is(err, applied) {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		conn.Close()
		<-done
		t.Fatal("streamed HTTP upload did not reach the replica")
	}
	assertBlob("live", live)
}

func startPrimary(t *testing.T) (string, *brisedb.BriseDB) {
	t.Helper()
	db, err := brisedb.NewBriseDB(t.TempDir())
	if err != nil {
		t.Fatalf("primary NewBriseDB: %v", err)
	}
	srv, err := server.New(db, "127.0.0.1:0")
	if err != nil {
		t.Fatalf("primary server.New: %v", err)
	}
	go srv.Start()
	t.Cleanup(func() { srv.Shutdown(); db.Close() })
	return srv.Addr(), db
}

func startReplica(t *testing.T, primaryAddr string) string {
	t.Helper()
	db, err := brisedb.NewBriseDB(t.TempDir())
	if err != nil {
		t.Fatalf("replica NewBriseDB: %v", err)
	}

	rc, err := client.DialReplica(primaryAddr, func(entry []byte) error {
		return db.ApplyReplicationEntry(entry)
	})
	if err != nil {
		t.Fatalf("DialReplica: %v", err)
	}

	go rc.Stream(func(entry []byte) error {
		return db.ApplyReplicationEntry(entry)
	})

	srv, err := server.New(db, "127.0.0.1:0")
	if err != nil {
		t.Fatalf("replica server.New: %v", err)
	}
	srv.ReadOnly = true
	go srv.Start()
	t.Cleanup(func() { rc.Close(); srv.Shutdown(); db.Close() })
	return srv.Addr()
}

func TestReplication_SnapshotAndLive(t *testing.T) {
	primaryAddr, _ := startPrimary(t)

	// Write some keys before the replica connects (snapshot test)
	pc := dial(t, primaryAddr)
	defer pc.Close()
	if err := pc.Set("snap1", "a"); err != nil {
		t.Fatalf("Set snap1: %v", err)
	}
	if err := pc.Set("snap2", "b"); err != nil {
		t.Fatalf("Set snap2: %v", err)
	}

	replicaAddr := startReplica(t, primaryAddr)
	time.Sleep(50 * time.Millisecond) // let snapshot apply

	rc := dial(t, replicaAddr)
	defer rc.Close()

	for _, tt := range []struct{ key, want string }{
		{"snap1", "a"},
		{"snap2", "b"},
	} {
		val, ok, err := rc.Get(tt.key)
		if err != nil {
			t.Fatalf("Get %s: %v", tt.key, err)
		}
		if !ok || val != tt.want {
			t.Errorf("replica Get %s: want %q, got %q (found=%v)", tt.key, tt.want, val, ok)
		}
	}

	// Write a live entry; replica should pick it up
	if err := pc.Set("live", "yes"); err != nil {
		t.Fatalf("Set live: %v", err)
	}
	time.Sleep(50 * time.Millisecond)

	val, ok, err := rc.Get("live")
	if err != nil {
		t.Fatalf("Get live: %v", err)
	}
	if !ok || val != "yes" {
		t.Errorf("replica live key: want yes, got %q (found=%v)", val, ok)
	}
}

func TestReplication_ReadOnly(t *testing.T) {
	primaryAddr, _ := startPrimary(t)
	replicaAddr := startReplica(t, primaryAddr)

	rc := dial(t, replicaAddr)
	defer rc.Close()

	if err := rc.Set("x", "1"); err == nil {
		t.Error("expected error writing to read-only replica, got nil")
	}
}

func TestReplication_MultipleReplicas(t *testing.T) {
	primaryAddr, _ := startPrimary(t)

	replicas := make([]string, 3)
	for i := range replicas {
		replicas[i] = startReplica(t, primaryAddr)
	}
	time.Sleep(50 * time.Millisecond)

	pc := dial(t, primaryAddr)
	defer pc.Close()

	for i := 0; i < 5; i++ {
		key := fmt.Sprintf("k%d", i)
		val := fmt.Sprintf("v%d", i)
		if err := pc.Set(key, val); err != nil {
			t.Fatalf("Set %s: %v", key, err)
		}
	}
	time.Sleep(50 * time.Millisecond)

	for ri, addr := range replicas {
		rc := dial(t, addr)
		for i := 0; i < 5; i++ {
			key := fmt.Sprintf("k%d", i)
			want := fmt.Sprintf("v%d", i)
			val, ok, err := rc.Get(key)
			if err != nil {
				t.Fatalf("replica %d Get %s: %v", ri, key, err)
			}
			if !ok || val != want {
				t.Errorf("replica %d Get %s: want %q, got %q", ri, key, want, val)
			}
		}
		rc.Close()
	}
}
