// Package blobserver exposes brisedb as an HTTP blob store.
//
// Endpoints:
//
//	PUT    /v1/blobs/{key}             — store blob (body = raw bytes); ?ttl=30s optional
//	GET    /v1/blobs/{key}             — retrieve blob (supports Range header)
//	HEAD   /v1/blobs/{key}             — metadata only (no body)
//	DELETE /v1/blobs/{key}             — delete blob
//	GET    /v1/keys?pattern=*          — list keys matching glob pattern
//	GET    /v1/scan?cursor=0&count=100 — paginated key scan
//	GET    /v1/status                  — server health + volume stats
package blobserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/birand/brisedb/internal/httpbody"
	"github.com/birand/brisedb/pkg/access"
	"github.com/birand/brisedb/pkg/brisedb"
)

// Server is an HTTP blob gateway backed by a BriseDB instance.
type Server struct {
	db             *brisedb.BriseDB
	mux            *http.ServeMux
	log            *slog.Logger
	maxUploadBytes int64
	maxConnections int
}

// Options configures the HTTP blob server.
type Options struct {
	MaxUploadBytes int64 // zero disables the limit
	ClientTokens   access.Tokens
	MaxConnections int // zero uses the 1024-connection default in ListenAndServe
}

// New creates a Server wrapping db.
func New(db *brisedb.BriseDB, log *slog.Logger) *Server {
	return NewWithOptions(db, log, Options{})
}

// NewWithOptions creates an HTTP blob server with the given options.
func NewWithOptions(db *brisedb.BriseDB, log *slog.Logger, opts Options) *Server {
	if log == nil {
		log = slog.Default()
	}
	s := &Server{db: db, log: log, maxUploadBytes: opts.MaxUploadBytes, maxConnections: opts.MaxConnections}
	s.mux = http.NewServeMux()
	s.mux.HandleFunc("/v1/blobs/", func(w http.ResponseWriter, r *http.Request) {
		required := access.Read
		if r.Method == http.MethodPut || r.Method == http.MethodDelete {
			required = access.Write
		}
		if authorize(w, r, opts.ClientTokens, required) {
			s.handleBlob(w, r)
		}
	})
	s.mux.HandleFunc("/v1/keys", requireRole(opts.ClientTokens, access.Read, s.handleKeys))
	s.mux.HandleFunc("/v1/scan", requireRole(opts.ClientTokens, access.Read, s.handleScan))
	s.mux.HandleFunc("/v1/status", requireRole(opts.ClientTokens, access.Admin, s.handleStatus))
	return s
}

func requireRole(tokens access.Tokens, role access.Role, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if authorize(w, r, tokens, role) {
			next(w, r)
		}
	}
}

func authorize(w http.ResponseWriter, r *http.Request, tokens access.Tokens, required access.Role) bool {
	if !tokens.Enabled() {
		return true
	}
	role := access.None
	if headers := r.Header.Values("Authorization"); len(headers) == 1 {
		if scheme, token, ok := strings.Cut(headers[0], " "); ok && strings.EqualFold(scheme, "Bearer") {
			role = tokens.Authenticate(token)
		}
	}
	if role == access.None {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "client authentication required", http.StatusUnauthorized)
		return false
	}
	if role < required {
		http.Error(w, "permission denied", http.StatusForbidden)
		return false
	}
	return true
}

// Handler returns the HTTP handler (useful for httptest).
func (s *Server) Handler() http.Handler { return s.mux }

// ListenAndServe starts the HTTP server on addr.
func (s *Server) ListenAndServe(addr string) error {
	s.log.Info("blob server listening", "addr", addr)
	return httpbody.ListenAndServe(httpbody.NewServer(addr, s.mux), s.maxConnections)
}

// ------------------------------------------------------------------ //
// PUT/GET/HEAD/DELETE /v1/blobs/{key}
// ------------------------------------------------------------------ //

func (s *Server) handleBlob(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(r.URL.Path, "/v1/blobs/")
	if key == "" {
		http.Error(w, "missing key", http.StatusBadRequest)
		return
	}
	if err := brisedb.ValidateKey(key); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	switch r.Method {
	case http.MethodPut:
		s.putBlob(w, r, key)
	case http.MethodGet:
		s.getBlob(w, r, key, true)
	case http.MethodHead:
		s.getBlob(w, r, key, false)
	case http.MethodDelete:
		s.deleteBlob(w, r, key)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// putBlob handles PUT /v1/blobs/{key}
// Query params: ttl=<duration>  (e.g. "30s", "5m", "2h")
// Body: raw blob bytes (streamed directly to volume storage)
// Response: JSON {"key":"...","size":N,"expires_at":T}
func (s *Server) putBlob(w http.ResponseWriter, r *http.Request, key string) {
	if !httpbody.LimitUpload(w, r, s.maxUploadBytes) {
		return
	}
	var ttl time.Duration
	if raw := r.URL.Query().Get("ttl"); raw != "" {
		var err error
		ttl, err = time.ParseDuration(raw)
		if err != nil {
			http.Error(w, "bad ttl: "+err.Error(), http.StatusBadRequest)
			return
		}
	}

	sess := s.db.NewSession()
	var blobSize int64

	if r.ContentLength >= 0 {
		// Content-Length known: stream directly to the volume without buffering.
		if err := sess.SetBlobStream(key, r.Body, r.ContentLength, ttl); err != nil {
			s.reportWriteError(w, key, err)
			return
		}
		blobSize = r.ContentLength
	} else {
		// Content-Length unknown (chunked encoding): buffer in RAM.
		data, err := io.ReadAll(r.Body)
		if err != nil {
			if httpbody.RejectOversize(w, err) {
				return
			}
			http.Error(w, fmt.Sprintf("read body: %v", err), http.StatusBadRequest)
			return
		}
		if err := sess.SetBlob(key, data, ttl); err != nil {
			s.reportWriteError(w, key, err)
			return
		}
		blobSize = int64(len(data))
	}

	var expiresAt int64
	if ttl > 0 {
		expiresAt = time.Now().Add(ttl).UnixNano()
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]any{
		"key":        key,
		"size":       blobSize,
		"expires_at": expiresAt,
	})
}

func (s *Server) reportWriteError(w http.ResponseWriter, key string, err error) {
	if httpbody.RejectOversize(w, err) {
		return
	}
	if errors.Is(err, brisedb.ErrStorageQuota) {
		http.Error(w, brisedb.ErrStorageQuota.Error(), http.StatusInsufficientStorage)
		return
	}
	s.log.Error("putBlob failed", "key", key, "error", err)
	http.Error(w, err.Error(), http.StatusInternalServerError)
}

// getBlob handles GET and HEAD /v1/blobs/{key}
// Supports HTTP Range header for partial reads (e.g. for resumable downloads).
// Response headers:
//
//	Content-Type: application/octet-stream
//	Content-Length: <size>
//	X-Brise-TTL: <remaining seconds> (or -1 if no expiry)
//	X-Brise-Size: <full blob size>
//	Accept-Ranges: bytes
func (s *Server) getBlob(w http.ResponseWriter, r *http.Request, key string, sendBody bool) {
	sess := s.db.NewSession()
	meta, ok := sess.GetBlobMeta(key)
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	size := int64(meta.Addr.Size)

	// TTL header
	var ttlSecs int64 = -1
	if meta.ExpiresAt > 0 {
		rem := time.Until(time.Unix(0, meta.ExpiresAt))
		ttlSecs = int64(rem.Seconds())
	}
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Brise-Size", strconv.FormatInt(size, 10))
	w.Header().Set("X-Brise-TTL", strconv.FormatInt(ttlSecs, 10))

	if !sendBody {
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		w.WriteHeader(http.StatusOK)
		return
	}

	// Parse Range header
	rangeHdr := r.Header.Get("Range")
	if rangeHdr != "" {
		start, length, err := parseRange(rangeHdr, size)
		if err != nil {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
			http.Error(w, "bad range: "+err.Error(), http.StatusRequestedRangeNotSatisfiable)
			return
		}
		chunk, err := sess.ReadBlobAt(meta.Addr, start, length)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, start+int64(len(chunk))-1, size))
		w.Header().Set("Content-Length", strconv.Itoa(len(chunk)))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(chunk)
		return
	}

	// Full blob
	stream, err := sess.OpenBlob(r.Context(), meta.Addr)
	if err != nil {
		s.log.Error("getBlob failed", "key", key, "error", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer stream.Close()
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, stream); err != nil {
		s.log.Error("stream blob failed", "key", key, "error", err)
	}
}

func (s *Server) deleteBlob(w http.ResponseWriter, r *http.Request, key string) {
	sess := s.db.NewSession()
	if err := sess.Delete(key); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ------------------------------------------------------------------ //
// GET /v1/keys?pattern=*
// ------------------------------------------------------------------ //

// handleKeys returns all keys matching a glob pattern.
// Response: JSON {"keys":["k1","k2",...],"count":N}
func (s *Server) handleKeys(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	pattern := r.URL.Query().Get("pattern")
	if pattern == "" {
		pattern = "*"
	}
	sess := s.db.NewSession()
	keys, err := sess.Keys(pattern)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"keys": keys, "count": len(keys)})
}

// ------------------------------------------------------------------ //
// GET /v1/scan?cursor=0&count=100
// ------------------------------------------------------------------ //

// handleScan returns a paginated slice of keys.
// Response: JSON {"next_cursor":N,"keys":["k1",...],"count":N}
func (s *Server) handleScan(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	query := r.URL.Query()
	cursor, count := 0, 100
	if query.Has("cursor") {
		n, err := strconv.Atoi(query.Get("cursor"))
		if err != nil || n < 0 {
			http.Error(w, "cursor must be a non-negative integer", http.StatusBadRequest)
			return
		}
		cursor = n
	}
	if query.Has("count") {
		n, err := strconv.Atoi(query.Get("count"))
		if err != nil || n < 1 || n > brisedb.MaxScanCount {
			http.Error(w, fmt.Sprintf("count must be between 1 and %d", brisedb.MaxScanCount), http.StatusBadRequest)
			return
		}
		count = n
	}
	sess := s.db.NewSession()
	next, keys := sess.Scan(cursor, count)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"next_cursor": next,
		"keys":        keys,
		"count":       len(keys),
	})
}

// ------------------------------------------------------------------ //
// GET /v1/status
// ------------------------------------------------------------------ //

// handleStatus returns server health and volume stats.
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	stats := s.db.VolumeStats()
	type volStat struct {
		VolumeID uint32 `json:"vol_id"`
		Size     uint64 `json:"size_bytes"`
	}
	vs := make([]volStat, len(stats))
	for i, v := range stats {
		vs[i] = volStat{VolumeID: v.VolumeID, Size: v.Size}
	}
	cs := s.db.CacheStats()
	response := map[string]any{
		"status":  "ok",
		"volumes": vs,
		"cache": map[string]any{
			"entries":    cs.Entries,
			"bytes_used": cs.BytesUsed,
			"bytes_max":  cs.BytesMax,
			"hits":       cs.Hits,
			"misses":     cs.Misses,
			"hit_rate":   cs.HitRate(),
			"evictions":  cs.Evictions,
		},
	}
	if r.URL.Query().Get("storage") == "1" {
		storage, err := s.db.StorageStats()
		if err != nil {
			http.Error(w, "storage stats unavailable", http.StatusInternalServerError)
			return
		}
		response["storage"] = storage
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// ------------------------------------------------------------------ //
// Range header parsing
// ------------------------------------------------------------------ //

// parseRange parses a single "bytes=start-end" range header.
// Returns (start, length) clamped to [0, total).
// length == -1 means read to end.
func parseRange(hdr string, total int64) (start, length int64, err error) {
	if total <= 0 {
		return 0, 0, fmt.Errorf("range requires non-empty content")
	}
	if !strings.HasPrefix(hdr, "bytes=") {
		return 0, 0, fmt.Errorf("unsupported range unit")
	}
	spec := strings.TrimPrefix(hdr, "bytes=")
	// Only handle single range (no multi-range)
	if strings.Contains(spec, ",") {
		return 0, 0, fmt.Errorf("multi-range not supported")
	}
	parts := strings.SplitN(spec, "-", 2)
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("invalid range spec")
	}
	startStr, endStr := parts[0], parts[1]

	if startStr == "" {
		// suffix range: bytes=-N  → last N bytes
		n, err := strconv.ParseInt(endStr, 10, 64)
		if err != nil || n <= 0 {
			return 0, 0, fmt.Errorf("invalid suffix range")
		}
		start = total - n
		if start < 0 {
			start = 0
		}
		return start, total - start, nil
	}

	start, err = strconv.ParseInt(startStr, 10, 64)
	if err != nil || start < 0 {
		return 0, 0, fmt.Errorf("invalid range start")
	}
	if start >= total {
		return 0, 0, fmt.Errorf("range start beyond content length")
	}
	if endStr == "" {
		return start, -1, nil // read to end
	}
	end, err := strconv.ParseInt(endStr, 10, 64)
	if err != nil || end < start {
		return 0, 0, fmt.Errorf("invalid range end")
	}
	if end >= total {
		end = total - 1
	}
	return start, end - start + 1, nil
}
