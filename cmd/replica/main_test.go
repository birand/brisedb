package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/birand/brisedb/pkg/client"
)

type replicaListenerLog struct {
	slog.Handler
	addresses chan string
}

func (l replicaListenerLog) Handle(ctx context.Context, record slog.Record) error {
	if record.Message == "replica listening" {
		record.Attrs(func(attr slog.Attr) bool {
			if attr.Key == "addr" {
				l.addresses <- attr.Value.String()
			}
			return true
		})
	}
	return l.Handler.Handle(ctx, record)
}

func TestReplicaResyncsAfterPrimaryDisconnects(t *testing.T) {
	primary, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()
	if err := primary.(*net.TCPListener).SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	addresses := make(chan string, 2)
	logger := slog.New(replicaListenerLog{slog.NewTextHandler(io.Discard, nil), addresses})
	dir := t.TempDir()
	done := make(chan error, 1)
	go func() {
		opts := replicaOptions{primary: client.ReplicaOptions{Token: "replica-test-token"}}
		done <- runReplica(ctx, primary.Addr().String(), "127.0.0.1:0", dir, opts, logger)
	}()
	defer func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Error("replica did not stop")
		}
	}()

	acceptReplica := func() net.Conn {
		t.Helper()
		conn, err := primary.Accept()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		line, err := bufio.NewReader(conn).ReadString('\n')
		if err != nil || line != "REPLICATE replica-test-token\n" {
			t.Fatalf("handshake = %q, error = %v", line, err)
		}
		return conn
	}
	connectClient := func() *client.Client {
		t.Helper()
		select {
		case addr := <-addresses:
			conn, err := client.Dial(addr)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { conn.Close() })
			return conn
		case <-time.After(5 * time.Second):
			t.Fatal("replica did not start serving after its snapshot")
			return nil
		}
	}

	first := acceptReplica()
	if _, err := fmt.Fprintln(first, `+{"Type":"SET","Key":"removed","Value":"old"}`+"\n+READY"); err != nil {
		t.Fatal(err)
	}
	oldClient := connectClient()
	if got, ok, err := oldClient.Get("removed"); err != nil || !ok || got != "old" {
		t.Fatalf("first snapshot = %q, present = %t, error = %v", got, ok, err)
	}
	first.Close()

	second := acceptReplica()
	if _, _, err := oldClient.Get("removed"); err == nil {
		t.Fatal("old client could still query during resynchronization")
	}
	select {
	case <-addresses:
		t.Fatal("replica started serving before the replacement snapshot finished")
	default:
	}
	if _, err := fmt.Fprintln(second, `+{"Type":"SET","Key":"current","Value":"new"}`+"\n+READY"); err != nil {
		t.Fatal(err)
	}
	current := connectClient()
	if got, ok, err := current.Get("current"); err != nil || !ok || got != "new" {
		t.Fatalf("new snapshot = %q, present = %t, error = %v", got, ok, err)
	}
	if _, ok, err := current.Get("removed"); err != nil || ok {
		t.Fatalf("deleted key after resync: present = %t, error = %v", ok, err)
	}
}
