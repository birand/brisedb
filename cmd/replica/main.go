// cmd/replica starts a read-only brisedb server that streams WAL entries from
// a primary server.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/birand/brisedb/pkg/brisedb"
	"github.com/birand/brisedb/pkg/client"
	"github.com/birand/brisedb/pkg/server"
)

func main() {
	primary := flag.String("primary", "localhost:6380", "address of the primary brisedb server")
	addr := flag.String("addr", ":6381", "TCP address for this replica to listen on")
	dataDir := flag.String("data", "replica-data", "replica database directory")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	if err := runReplica(ctx, *primary, *addr, *dataDir, os.Getenv("BRISEDB_REPLICATION_TOKEN"), logger); err != nil {
		logger.Error("replica stopped", "error", err)
		os.Exit(1)
	}
}

func runReplica(ctx context.Context, primary, addr, dataDir, token string, logger *slog.Logger) error {
	db, err := brisedb.NewBriseDB(dataDir)
	if err != nil {
		return fmt.Errorf("open replica database: %w", err)
	}
	defer db.Close()

	for ctx.Err() == nil {
		logger.Info("connecting to primary", "primary", primary)
		rc, err := syncReplica(ctx, primary, token, db)
		if err == nil {
			srv, listenErr := server.New(db, addr)
			if listenErr != nil {
				rc.Close()
				return fmt.Errorf("listen for replica clients: %w", listenErr)
			}
			srv.ReadOnly = true
			logger.Info("replica listening", "addr", srv.Addr())
			err = serveReplica(ctx, srv, rc, db.ApplyReplicationEntry)
		}
		if ctx.Err() != nil {
			break
		}
		logger.Warn("replica disconnected; retrying", "error", err)
		timer := time.NewTimer(time.Second)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
		}
	}
	return nil
}

func syncReplica(ctx context.Context, primary, token string, db *brisedb.BriseDB) (*client.ReplicaConn, error) {
	session := db.NewSession()
	keys, err := session.Keys("*")
	if err != nil {
		return nil, fmt.Errorf("list current replica keys: %w", err)
	}
	missing := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		missing[key] = struct{}{}
	}

	rc, err := client.DialReplicaWithToken(ctx, primary, token, func(entry []byte) error {
		var metadata struct {
			Type string
			Key  string
		}
		if err := json.Unmarshal(entry, &metadata); err != nil {
			return err
		}
		if metadata.Type != "SET" {
			return fmt.Errorf("unexpected %q in replica snapshot", metadata.Type)
		}
		if err := db.ApplyReplicationEntry(entry); err != nil {
			return err
		}
		delete(missing, metadata.Key)
		return nil
	})
	if err != nil {
		return nil, err
	}
	// Only a completed snapshot proves that an existing key was removed.
	for key := range missing {
		if err := session.Delete(key); err != nil {
			rc.Close()
			return nil, fmt.Errorf("remove key %q absent from snapshot: %w", key, err)
		}
	}
	return rc, nil
}

func serveReplica(ctx context.Context, srv *server.Server, rc *client.ReplicaConn, apply func([]byte) error) error {
	defer rc.Close()
	streamDone := make(chan error, 1)
	go func() {
		streamDone <- rc.Stream(apply)
	}()
	serverDone := make(chan error, 1)
	go func() {
		serverDone <- srv.Start()
	}()

	select {
	case err := <-streamDone:
		srv.Shutdown()
		<-serverDone
		return fmt.Errorf("replication stream ended: %w", err)
	case err := <-serverDone:
		srv.Shutdown()
		rc.Close()
		<-streamDone
		return err
	case <-ctx.Done():
		shutdownErr := srv.Shutdown()
		rc.Close()
		<-streamDone
		<-serverDone
		return shutdownErr
	}
}
