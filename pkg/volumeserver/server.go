// Package volumeserver implements a standalone HTTP blob storage server.
// It wraps a local VolumeManager and exposes three endpoints:
//
//	POST /write           — append a blob; returns JSON {vol_id, offset, size}
//	GET  /read            — retrieve a blob; query params: vol, off, sz
//	GET  /status          — list all volumes with their sizes
package volumeserver

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/birand/brisedb/internal/httpbody"
	"github.com/birand/brisedb/internal/storagequota"
)

// Backend is the minimal interface a VolumeServer needs from its storage layer.
type Backend interface {
	Write(data []byte) (WriteResult, error)
	// WriteToVolume appends data to the specified volume (creating it if needed).
	// Used for replicated writes where all members must use the same volume ID.
	WriteToVolume(id uint32, data []byte) (WriteResult, error)
	Read(volID uint32, offset, size uint64) ([]byte, error)
	Stats() []VolumeStat
}

type rangeBackend interface {
	ReadRange(volID uint32, offset, size, start, length uint64) ([]byte, error)
}

type streamBackend interface {
	OpenBlob(volID uint32, offset, size uint64) (io.ReadCloser, error)
}

var errBlobStreamUnsupported = errors.New("volume streaming unsupported")

type syncBackend interface {
	SyncVolume(id uint32) error
}

const volumeSyncedHeader = "X-Brise-Volume-Synced"

// WriteResult is returned by Backend.Write.
type WriteResult struct {
	VolumeID uint32 `json:"vol_id"`
	Offset   uint64 `json:"offset"`
	Size     uint64 `json:"size"`
}

// VolumeStat describes one local volume file.
type VolumeStat struct {
	VolumeID uint32 `json:"vol_id"`
	Drive    string `json:"drive"`
	Path     string `json:"path"`
	Size     uint64 `json:"size_bytes"`
}

// Server is an HTTP volume server.
type Server struct {
	backend        Backend
	mux            *http.ServeMux
	log            *slog.Logger
	maxUploadBytes int64
	maxConnections int
}

// Options configures the HTTP volume server.
type Options struct {
	MaxUploadBytes int64  // zero disables the limit
	Token          string // optional bearer token required for all volume endpoints
	MaxConnections int    // zero uses the 1024-connection default in ListenAndServe
}

// New creates a Server backed by the given Backend.
func New(backend Backend, log *slog.Logger) *Server {
	return NewWithOptions(backend, log, Options{})
}

// NewWithOptions creates an HTTP volume server with the given options.
func NewWithOptions(backend Backend, log *slog.Logger, opts Options) *Server {
	if log == nil {
		log = slog.Default()
	}
	s := &Server{backend: backend, log: log, maxUploadBytes: opts.MaxUploadBytes, maxConnections: opts.MaxConnections}
	s.mux = http.NewServeMux()
	requireToken := func(next http.HandlerFunc) http.HandlerFunc {
		if opts.Token == "" {
			return next
		}
		return func(w http.ResponseWriter, r *http.Request) {
			headers := r.Header.Values("Authorization")
			if len(headers) != 1 || subtle.ConstantTimeCompare([]byte(headers[0]), []byte("Bearer "+opts.Token)) != 1 {
				w.Header().Set("WWW-Authenticate", "Bearer")
				http.Error(w, "volume authentication required", http.StatusUnauthorized)
				return
			}
			next(w, r)
		}
	}
	s.mux.HandleFunc("/write", requireToken(s.handleWrite))
	s.mux.HandleFunc("/read", requireToken(s.handleRead))
	s.mux.HandleFunc("/status", requireToken(s.handleStatus))
	return s
}

// Handler returns the HTTP handler for this server (useful for testing).
func (s *Server) Handler() http.Handler { return s.mux }

// ListenAndServe starts the HTTP server on addr (blocks).
func (s *Server) ListenAndServe(addr string) error {
	s.log.Info("volume server listening", "addr", addr)
	return httpbody.ListenAndServe(httpbody.NewServer(addr, s.mux), s.maxConnections)
}

// handleWrite receives raw bytes and appends them to a volume.
// POST /write          — auto-selects volume (normal write)
// POST /write?vol=N    — appends to volume N (replica/group write)
// Body: raw blob bytes
// Response: JSON WriteResult
func (s *Server) handleWrite(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !httpbody.LimitUpload(w, r, s.maxUploadBytes) {
		return
	}
	var syncer syncBackend
	if r.URL.Query().Get("sync") == "1" {
		var ok bool
		syncer, ok = s.backend.(syncBackend)
		if !ok {
			http.Error(w, "volume sync not supported", http.StatusNotImplemented)
			return
		}
	}
	data, err := io.ReadAll(r.Body)
	if err != nil {
		if httpbody.RejectOversize(w, err) {
			return
		}
		http.Error(w, fmt.Sprintf("read body: %v", err), http.StatusBadRequest)
		return
	}

	var result WriteResult
	if volStr := r.URL.Query().Get("vol"); volStr != "" {
		volID, err := parseUint32(volStr)
		if err != nil {
			http.Error(w, "bad vol: "+err.Error(), http.StatusBadRequest)
			return
		}
		result, err = s.backend.WriteToVolume(volID, data)
		if err != nil {
			s.reportWriteError(w, err)
			return
		}
	} else {
		result, err = s.backend.Write(data)
		if err != nil {
			s.reportWriteError(w, err)
			return
		}
	}
	if syncer != nil {
		if err := syncer.SyncVolume(result.VolumeID); err != nil {
			s.log.Error("volume sync failed", "vol", result.VolumeID, "error", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set(volumeSyncedHeader, "1")
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(result)
}

func (s *Server) reportWriteError(w http.ResponseWriter, err error) {
	if errors.Is(err, storagequota.ErrExceeded) {
		http.Error(w, storagequota.ErrExceeded.Error(), http.StatusInsufficientStorage)
		return
	}
	s.log.Error("volume write failed", "error", err)
	http.Error(w, err.Error(), http.StatusInternalServerError)
}

// handleRead retrieves a blob by its address.
// GET /read?vol=<id>&off=<offset>&sz=<size>
// Response: raw bytes
func (s *Server) handleRead(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	volID, err := parseUint32(q.Get("vol"))
	if err != nil {
		http.Error(w, "bad vol: "+err.Error(), http.StatusBadRequest)
		return
	}
	offset, err := parseUint64(q.Get("off"))
	if err != nil {
		http.Error(w, "bad off: "+err.Error(), http.StatusBadRequest)
		return
	}
	size, err := parseUint64(q.Get("sz"))
	if err != nil {
		http.Error(w, "bad sz: "+err.Error(), http.StatusBadRequest)
		return
	}
	var data []byte
	var contentRange string
	startParam, lengthParam := q.Get("start"), q.Get("length")
	if startParam == "" && lengthParam == "" {
		if backend, ok := s.backend.(streamBackend); ok {
			reader, openErr := backend.OpenBlob(volID, offset, size)
			if openErr == nil {
				defer reader.Close()
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("Content-Length", strconv.FormatUint(size, 10))
				if _, err := io.Copy(w, reader); err != nil {
					s.log.Error("stream blob failed", "vol", volID, "offset", offset, "error", err)
				}
				return
			}
			if !errors.Is(openErr, errBlobStreamUnsupported) {
				http.Error(w, openErr.Error(), http.StatusInternalServerError)
				return
			}
		}
	}
	if startParam != "" || lengthParam != "" {
		start, startErr := parseUint64(startParam)
		length, lengthErr := parseUint64(lengthParam)
		if startErr != nil || lengthErr != nil || start >= size || length == 0 || length > size-start {
			http.Error(w, "invalid blob range", http.StatusBadRequest)
			return
		}
		if backend, ok := s.backend.(rangeBackend); ok {
			data, err = backend.ReadRange(volID, offset, size, start, length)
			contentRange = fmt.Sprintf("bytes %d-%d/%d", start, start+length-1, size)
		}
	}
	if contentRange == "" {
		data, err = s.backend.Read(volID, offset, size)
	}
	if err != nil {
		s.log.Error("read failed", "vol", volID, "offset", offset, "error", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	if contentRange != "" {
		w.Header().Set("Content-Range", contentRange)
		w.WriteHeader(http.StatusPartialContent)
	}
	w.Write(data)
}

// handleStatus returns stats about all open volume files.
// GET /status
// Response: JSON array containing each volume's ID and size.
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	stats := s.backend.Stats()
	// Drive and Path are useful to local callers of Backend.Stats, but exposing
	// them over HTTP can disclose host filesystem layout.
	type statusStat struct {
		VolumeID uint32 `json:"vol_id"`
		Size     uint64 `json:"size_bytes"`
	}
	var response []statusStat
	if stats != nil {
		response = make([]statusStat, len(stats))
		for i, stat := range stats {
			response[i] = statusStat{VolumeID: stat.VolumeID, Size: stat.Size}
		}
	}
	json.NewEncoder(w).Encode(response)
}

func parseUint32(s string) (uint32, error) {
	v, err := strconv.ParseUint(s, 10, 32)
	return uint32(v), err
}

func parseUint64(s string) (uint64, error) {
	return strconv.ParseUint(s, 10, 64)
}
