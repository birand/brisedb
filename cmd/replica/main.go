// cmd/replica starts a read-only brisedb server that streams WAL entries from
// a primary server.
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"math/rand"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/birand/brisedb/internal/tlsconfig"
	"github.com/birand/brisedb/pkg/access"
	"github.com/birand/brisedb/pkg/brisedb"
	"github.com/birand/brisedb/pkg/client"
	"github.com/birand/brisedb/pkg/server"
)

const (
	initialRetryDelay   = time.Second
	maxRetryDelay       = 30 * time.Second
	stableReplicaUptime = 30 * time.Second
)

func main() {
	primary := flag.String("primary", "localhost:6380", "address of the primary brisedb server")
	addr := flag.String("addr", ":6381", "TCP address for this replica to listen on")
	dataDir := flag.String("data", "replica-data", "replica database directory")
	primaryTLS := flag.Bool("primary-tls", false, "connect to the primary over TLS")
	primaryCA := flag.String("primary-ca", "", "PEM trust roots for primary TLS (implies --primary-tls)")
	primaryConnectTimeout := flag.Duration("primary-connect-timeout", 15*time.Second, "maximum time to resolve and connect to the primary, including TLS (0 disables it)")
	snapshotIdleTimeout := flag.Duration("snapshot-idle-timeout", 5*time.Minute, "maximum wait for a snapshot socket read (0 disables it)")
	maxConnections := flag.Int("tcp-max-connections", 0, "maximum concurrent TCP connections (0 uses the default)")
	maxCommandBytes := flag.Int("tcp-max-command-bytes", 0, "maximum TCP command bytes (0 uses the default)")
	maxStorageBytes := flag.Uint64("max-storage-bytes", 0, "maximum total volume file storage in bytes (0 = unlimited)")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if *maxConnections < 0 || *maxCommandBytes < 0 {
		logger.Error("TCP limits must be non-negative")
		os.Exit(1)
	}
	if *primaryConnectTimeout < 0 {
		logger.Error("primary connect timeout must be non-negative")
		os.Exit(1)
	}
	if *snapshotIdleTimeout < 0 {
		logger.Error("snapshot idle timeout must be non-negative")
		os.Exit(1)
	}
	clientTokens, err := access.FromEnv()
	if err != nil {
		logger.Error("invalid client token configuration", "error", err)
		os.Exit(1)
	}
	listenerTLS, err := tlsconfig.ServerFromEnv()
	if err != nil {
		logger.Error("invalid listener TLS configuration", "error", err)
		os.Exit(1)
	}
	upstreamTLS, err := tlsconfig.Client(*primaryTLS, *primaryCA)
	if err != nil {
		logger.Error("invalid primary TLS configuration", "error", err)
		os.Exit(1)
	}
	opts := replicaOptions{
		maxStorageBytes: *maxStorageBytes,
		maxCommandBytes: *maxCommandBytes,
		maxConnections:  *maxConnections,
		listenerTLS:     listenerTLS,
		clientTokens:    clientTokens,
		primary: client.ReplicaOptions{
			Token:               os.Getenv("BRISEDB_REPLICATION_TOKEN"),
			TLSConfig:           upstreamTLS,
			ConnectTimeout:      *primaryConnectTimeout,
			SnapshotIdleTimeout: *snapshotIdleTimeout,
		},
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	if err := runReplica(ctx, *primary, *addr, *dataDir, opts, logger); err != nil {
		logger.Error("replica stopped", "error", err)
		os.Exit(1)
	}
}

type replicaOptions struct {
	maxStorageBytes uint64
	maxCommandBytes int
	maxConnections  int
	listenerTLS     *tls.Config
	clientTokens    access.Tokens
	primary         client.ReplicaOptions
}

func runReplica(ctx context.Context, primary, addr, dataDir string, opts replicaOptions, logger *slog.Logger) error {
	db, err := brisedb.NewBriseDB(dataDir, brisedb.DBOptions{MaxStorageBytes: opts.maxStorageBytes})
	if err != nil {
		return fmt.Errorf("open replica database: %w", err)
	}
	defer db.Close()

	retryDelay := initialRetryDelay
	for ctx.Err() == nil {
		logger.Info("connecting to primary", "primary", primary)
		rc, err := syncReplica(ctx, primary, opts.primary, db)
		if err == nil {
			srv, listenErr := server.NewWithOptions(db, addr, server.Options{
				TLSConfig: opts.listenerTLS, ClientTokens: opts.clientTokens,
				MaxConnections:  opts.maxConnections,
				MaxCommandBytes: opts.maxCommandBytes,
			})
			if listenErr != nil {
				rc.Close()
				return fmt.Errorf("listen for replica clients: %w", listenErr)
			}
			srv.ReadOnly = true
			logger.Info("replica listening", "addr", srv.Addr())
			var uptime time.Duration
			uptime, err = serveReplica(ctx, srv, rc, db.ApplyReplicationEntry)
			if uptime >= stableReplicaUptime {
				retryDelay = initialRetryDelay
			}
		}
		if ctx.Err() != nil {
			break
		}
		wait := replicaRetryDelay(retryDelay)
		logger.Warn("replica disconnected; retrying", "error", err, "retry_in", wait)
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return nil
		}
		retryDelay = min(retryDelay*2, maxRetryDelay)
	}
	return nil
}

func replicaRetryDelay(base time.Duration) time.Duration {
	// Stagger replicas that lose the same primary at the same time.
	return base/2 + time.Duration(rand.Int63n(int64(base-base/2)))
}

func syncReplica(ctx context.Context, primary string, opts client.ReplicaOptions, db *brisedb.BriseDB) (*client.ReplicaConn, error) {
	session := db.NewSession()
	keys, err := session.Keys("*")
	if err != nil {
		return nil, fmt.Errorf("list current replica keys: %w", err)
	}
	missing := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		missing[key] = struct{}{}
	}

	rc, err := client.DialReplicaWithOptions(ctx, primary, opts, func(entry []byte) error {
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
		if err := db.ApplyReplicationSnapshotEntry(entry); err != nil {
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

func serveReplica(ctx context.Context, srv *server.Server, rc *client.ReplicaConn, apply func([]byte) error) (time.Duration, error) {
	defer rc.Close()
	start := time.Now()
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
		uptime := time.Since(start)
		srv.Shutdown()
		<-serverDone
		return uptime, fmt.Errorf("replication stream ended: %w", err)
	case err := <-serverDone:
		uptime := time.Since(start)
		srv.Shutdown()
		rc.Close()
		<-streamDone
		return uptime, err
	case <-ctx.Done():
		shutdownErr := srv.Shutdown()
		rc.Close()
		<-streamDone
		<-serverDone
		return 0, shutdownErr
	}
}
