package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/birand/brisedb/internal/httpbody"
	"github.com/birand/brisedb/internal/tlsconfig"
	"github.com/birand/brisedb/pkg/access"
	"github.com/birand/brisedb/pkg/blobserver"
	"github.com/birand/brisedb/pkg/brisedb"
	"github.com/birand/brisedb/pkg/config"
	"github.com/birand/brisedb/pkg/server"
)

func main() {
	configPath := flag.String("config", "", "path to JSON config file (optional)")
	addr := flag.String("addr", "", "TCP address to listen on (overrides config)")
	dataDir := flag.String("data", "", "database directory (overrides config)")
	httpAddr := flag.String("http", "", "HTTP blob API address (e.g. :6381); empty = disabled")
	maxUpload := flag.Int64("max-upload-bytes", 0, "HTTP blob upload limit in bytes (0 = unlimited; overrides config)")
	maxStorageBytes := flag.Uint64("max-storage-bytes", 0, "maximum total volume file storage in bytes (0 = unlimited)")
	httpReadTimeout := flag.Duration("http-read-timeout", httpbody.DefaultReadTimeout, "maximum time to receive an HTTP request")
	httpWriteTimeout := flag.Duration("http-write-timeout", httpbody.DefaultWriteTimeout, "maximum time to send an HTTP response")
	httpMaxConnections := flag.Int("http-max-connections", 0, "maximum concurrent HTTP connections (0 uses the default)")
	tcpMaxConnections := flag.Int("tcp-max-connections", 0, "maximum concurrent TCP connections (0 uses the default)")
	tcpMaxCommandBytes := flag.Int("tcp-max-command-bytes", 0, "maximum TCP command bytes (0 uses the default)")
	tcpMaxReplicas := flag.Int("tcp-max-replicas", 0, "maximum concurrent replica connections (0 uses the default)")
	tcpMaxReplicaQueueBytes := flag.Uint64("tcp-max-replica-queue-bytes", 0, "maximum pending live replication bytes per connection (0 uses the 64 MiB default)")
	fsync := flag.String("fsync", "everysec", "durability mode: everysec, always, or no")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if *httpReadTimeout <= 0 || *httpWriteTimeout <= 0 || *tcpMaxConnections < 0 || *httpMaxConnections < 0 || *tcpMaxReplicas < 0 || *tcpMaxCommandBytes < 0 {
		logger.Error("HTTP timeouts must be positive and connection limits must be non-negative")
		os.Exit(1)
	}
	clientTokens, err := access.FromEnv()
	if err != nil {
		logger.Error("invalid client token configuration", "error", err)
		os.Exit(1)
	}
	tlsConfig, err := tlsconfig.ServerFromEnv()
	if err != nil {
		logger.Error("invalid TLS configuration", "error", err)
		os.Exit(1)
	}
	volumeTLS, err := tlsconfig.Client(false, os.Getenv("BRISEDB_VOLUME_CA_FILE"))
	if err != nil {
		logger.Error("invalid volume TLS configuration", "error", err)
		os.Exit(1)
	}
	var fsyncMode brisedb.FsyncMode
	switch *fsync {
	case "everysec":
		fsyncMode = brisedb.FsyncEverySec
	case "always":
		fsyncMode = brisedb.FsyncAlways
	case "no":
		fsyncMode = brisedb.FsyncNo
	default:
		logger.Error("invalid fsync mode", "fsync", *fsync)
		os.Exit(1)
	}

	explicit := isFlagSet("config")
	cfg, err := config.Load(*configPath, explicit)
	if err != nil {
		logger.Error("failed to load config", "error", err)
		os.Exit(1)
	}

	cfg.Apply(*addr, *dataDir)
	if *httpAddr != "" {
		cfg.HTTPAddr = *httpAddr
	}
	if isFlagSet("max-upload-bytes") {
		cfg.MaxUploadBytes = *maxUpload
	}
	if cfg.MaxUploadBytes < 0 {
		logger.Error("max upload bytes must be non-negative")
		os.Exit(1)
	}

	logger.Info("starting brisedb", "addr", cfg.Addr, "http", cfg.HTTPAddr,
		"data", cfg.DataDir, "drives", cfg.Drives)

	db, err := brisedb.NewBriseDB(cfg.DataDir, brisedb.DBOptions{
		ExtraDrives:       cfg.Drives,
		VolumeServers:     cfg.VolumeServers,
		VolumeToken:       os.Getenv("BRISEDB_VOLUME_TOKEN"),
		VolumeTLSConfig:   volumeTLS,
		MaxVolumeSize:     cfg.MaxVolumeSize,
		MaxStorageBytes:   *maxStorageBytes,
		ReplicationFactor: cfg.ReplicationFactor,
		CacheSize:         cfg.CacheSize,
		Fsync:             fsyncMode,
	})
	if err != nil {
		logger.Error("failed to open database", "error", err)
		os.Exit(1)
	}

	// Start HTTP blob server if configured.
	var blobHTTP *http.Server
	if cfg.HTTPAddr != "" {
		blob := blobserver.NewWithOptions(db, logger, blobserver.Options{
			MaxUploadBytes: cfg.MaxUploadBytes, ClientTokens: clientTokens,
		})
		blobHTTP = httpbody.NewServer(cfg.HTTPAddr, blob.Handler())
		blobHTTP.ReadTimeout = *httpReadTimeout
		blobHTTP.WriteTimeout = *httpWriteTimeout
		blobHTTP.TLSConfig = tlsConfig.Clone()
		go func() {
			err := httpbody.ListenAndServe(blobHTTP, *httpMaxConnections)
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Error("blob server error", "error", err)
			}
		}()
		logger.Info("blob server listening", "addr", cfg.HTTPAddr)
	}

	srv, err := server.NewWithOptions(db, cfg.Addr, server.Options{
		TLSConfig: tlsConfig, ReplicationToken: os.Getenv("BRISEDB_REPLICATION_TOKEN"),
		ClientTokens:          clientTokens,
		MaxConnections:        *tcpMaxConnections,
		MaxCommandBytes:       *tcpMaxCommandBytes,
		MaxReplicaConnections: *tcpMaxReplicas,
		MaxReplicaQueueBytes:  *tcpMaxReplicaQueueBytes,
	})
	if err != nil {
		logger.Error("failed to start TCP server", "error", err)
		os.Exit(1)
	}

	logger.Info("brisedb TCP server listening", "addr", srv.Addr())

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		logger.Info("shutting down")
		srv.Shutdown()
	}()

	if err := srv.Start(); err != nil {
		logger.Error("server error", "error", err)
		srv.Shutdown()
	}
	if blobHTTP != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := blobHTTP.Shutdown(ctx)
		cancel()
		if err != nil {
			// An active handler can still be writing. Keep the checkpoint
			// dirty so the next process recovers from the WAL.
			logger.Error("blob server shutdown failed", "error", err)
			os.Exit(1)
		}
	}

	if err := db.Compact(); err != nil {
		logger.Error("compact failed", "error", err)
	}
	if err := db.Close(); err != nil {
		logger.Error("database close failed", "error", err)
		os.Exit(1)
	}
}

func isFlagSet(name string) bool {
	found := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == name {
			found = true
		}
	})
	return found
}
