// volume-server is a standalone HTTP blob storage server.
// It accepts writes (POST /write) and reads (GET /read) over HTTP and
// stores blobs in local volume files on one or more drives.
//
// Usage:
//
//	./volume-server --addr :8081 --data /mnt/ssd1/volumes [--data /mnt/ssd2/volumes]
package main

import (
	"flag"
	"io"
	"log/slog"
	"os"
	"strings"

	"github.com/birand/brisedb/internal/httpbody"
	"github.com/birand/brisedb/internal/tlsconfig"
	"github.com/birand/brisedb/pkg/brisedb"
	"github.com/birand/brisedb/pkg/volumeserver"
)

func main() {
	addr := flag.String("addr", ":8081", "HTTP listen address")
	dataFlag := flag.String("data", "vol-data", "comma-separated list of drive directories")
	maxSize := flag.Uint64("max-size", 0, "max volume file size in bytes (0 = 2 GiB)")
	maxStorageBytes := flag.Uint64("max-storage-bytes", 0, "maximum total volume file storage in bytes (0 = unlimited)")
	maxUpload := flag.Int64("max-upload-bytes", 0, "HTTP upload limit in bytes (0 = unlimited)")
	httpReadTimeout := flag.Duration("http-read-timeout", httpbody.DefaultReadTimeout, "maximum time to receive an HTTP request")
	httpWriteTimeout := flag.Duration("http-write-timeout", httpbody.DefaultWriteTimeout, "maximum time to send an HTTP response")
	httpMaxConnections := flag.Int("http-max-connections", 0, "maximum concurrent HTTP connections (0 uses the default)")
	flag.Parse()

	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if *httpReadTimeout <= 0 || *httpWriteTimeout <= 0 {
		log.Error("HTTP timeouts must be positive")
		os.Exit(1)
	}
	if *httpMaxConnections < 0 {
		log.Error("HTTP connection limit must be non-negative")
		os.Exit(1)
	}
	tlsConfig, err := tlsconfig.ServerFromEnv()
	if err != nil {
		log.Error("invalid TLS configuration", "error", err)
		os.Exit(1)
	}
	if *maxUpload < 0 {
		log.Error("max upload bytes must be non-negative")
		os.Exit(1)
	}

	drives := strings.Split(*dataFlag, ",")
	for i, d := range drives {
		drives[i] = strings.TrimSpace(d)
	}

	vm, err := brisedb.NewVolumeManagerWithQuota(drives, *maxSize, *maxStorageBytes)
	if err != nil {
		log.Error("failed to open volume manager", "error", err)
		os.Exit(1)
	}
	defer vm.Close()

	backend := &volumeserver.FuncBackend{
		WriteFn: func(data []byte) (volumeserver.WriteResult, error) {
			addr, err := vm.Write(data)
			if err != nil {
				return volumeserver.WriteResult{}, err
			}
			return volumeserver.WriteResult{VolumeID: addr.VolumeID, Offset: addr.Offset, Size: addr.Size}, nil
		},
		WriteToVolumeFn: func(id uint32, data []byte) (volumeserver.WriteResult, error) {
			addr, err := vm.WriteToVolume(id, data)
			if err != nil {
				return volumeserver.WriteResult{}, err
			}
			return volumeserver.WriteResult{VolumeID: addr.VolumeID, Offset: addr.Offset, Size: addr.Size}, nil
		},
		ReadFn: func(volID uint32, offset, size uint64) ([]byte, error) {
			return vm.Read(brisedb.NeedleAddr{VolumeID: volID, Offset: offset, Size: size})
		},
		ReadRangeFn: func(volID uint32, offset, size, start, length uint64) ([]byte, error) {
			return vm.ReadRange(brisedb.NeedleAddr{VolumeID: volID, Offset: offset, Size: size}, start, length)
		},
		OpenBlobFn: func(volID uint32, offset, size uint64) (io.ReadCloser, error) {
			reader, err := vm.OpenBlob(brisedb.NeedleAddr{VolumeID: volID, Offset: offset, Size: size})
			if err != nil {
				return nil, err
			}
			return io.NopCloser(reader), nil
		},
		SyncVolumeFn: vm.SyncVolume,
		StatsFn: func() []volumeserver.VolumeStat {
			infos := vm.Stats()
			stats := make([]volumeserver.VolumeStat, len(infos))
			for i, info := range infos {
				stats[i] = volumeserver.VolumeStat{
					VolumeID: info.VolumeID,
					Drive:    info.Drive,
					Path:     info.Path,
					Size:     info.Size,
				}
			}
			return stats
		},
	}

	srv := volumeserver.NewWithOptions(backend, log, volumeserver.Options{
		MaxUploadBytes: *maxUpload,
		Token:          os.Getenv("BRISEDB_VOLUME_TOKEN"),
	})
	httpServer := httpbody.NewServer(*addr, srv.Handler())
	httpServer.ReadTimeout = *httpReadTimeout
	httpServer.WriteTimeout = *httpWriteTimeout
	httpServer.TLSConfig = tlsConfig
	log.Info("volume server listening", "addr", *addr, "tls", tlsConfig != nil)
	err = httpbody.ListenAndServe(httpServer, *httpMaxConnections)
	if err != nil {
		log.Error("volume server error", "error", err)
		os.Exit(1)
	}
}
