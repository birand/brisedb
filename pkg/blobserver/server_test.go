package blobserver_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/birand/brisedb/internal/httpbody"
	"github.com/birand/brisedb/pkg/access"
	"github.com/birand/brisedb/pkg/blobserver"
	"github.com/birand/brisedb/pkg/brisedb"
	"github.com/birand/brisedb/pkg/volumeserver"
)

func TestTimedOutUploadPreservesBlob(t *testing.T) {
	db, err := brisedb.NewBriseDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.NewSession().SetBlob("key", []byte("original"), 0); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := httpbody.NewServer(listener.Addr().String(), blobserver.New(db, nil).Handler())
	srv.ReadTimeout = 200 * time.Millisecond
	go srv.Serve(listener)
	defer srv.Close()
	conn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := fmt.Fprint(conn, "PUT /v1/blobs/key HTTP/1.1\r\nHost: localhost\r\nContent-Length: 4\r\n\r\na"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodPut})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode < 400 {
		t.Fatalf("incomplete upload returned HTTP %d", resp.StatusCode)
	}
	if got, ok := db.NewSession().Get("key"); !ok || got != "original" {
		t.Fatalf("timed-out upload changed value to %q, present = %t", got, ok)
	}
	if err := db.NewSession().SetBlobStream("next", strings.NewReader("valid"), 5, 0); err != nil {
		t.Fatalf("write after timed-out upload: %v", err)
	}
	if got, ok := db.NewSession().Get("next"); !ok || got != "valid" {
		t.Fatalf("next write = %q, present = %t", got, ok)
	}
}

func TestBlobClientRoles(t *testing.T) {
	db, err := brisedb.NewBriseDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	handler := blobserver.NewWithOptions(db, nil, blobserver.Options{
		ClientTokens: access.Tokens{Read: "read-test", Write: "write-test", Admin: "admin-test"},
	}).Handler()
	for _, tc := range []struct {
		method, path, token string
		status              int
	}{
		{http.MethodGet, "/v1/keys", "", http.StatusUnauthorized},
		{http.MethodGet, "/v1/scan", "wrong", http.StatusUnauthorized},
		{http.MethodPut, "/v1/blobs/key", "read-test", http.StatusForbidden},
		{http.MethodPut, "/v1/blobs/key", "write-test", http.StatusCreated},
		{http.MethodGet, "/v1/blobs/key", "read-test", http.StatusOK},
		{http.MethodGet, "/v1/status", "write-test", http.StatusForbidden},
		{http.MethodGet, "/v1/status", "admin-test", http.StatusOK},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader("value"))
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != tc.status {
			t.Errorf("%s %s: status = %d, want %d", tc.method, tc.path, w.Code, tc.status)
		}
	}
}

func newTestServer(t *testing.T) (*httptest.Server, *brisedb.BriseDB) {
	t.Helper()
	db, err := brisedb.NewBriseDB(t.TempDir())
	if err != nil {
		t.Fatalf("NewBriseDB: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	srv := blobserver.New(db, nil)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, db
}

func TestBlob_PutGet(t *testing.T) {
	ts, _ := newTestServer(t)

	body := []byte("hello brisedb blob")
	req, _ := http.NewRequest(http.MethodPut, ts.URL+"/v1/blobs/mykey", bytes.NewReader(body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PUT: %v", err)
	}
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("PUT status: want 201, got %d", resp.StatusCode)
	}
	resp.Body.Close()

	resp, err = http.Get(ts.URL + "/v1/blobs/mykey")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET status: want 200, got %d", resp.StatusCode)
	}
	got, _ := io.ReadAll(resp.Body)
	if !bytes.Equal(got, body) {
		t.Errorf("GET body: want %q, got %q", body, got)
	}
}

func TestBlob_FullDownloadDoesNotPopulateCache(t *testing.T) {
	db, err := brisedb.NewBriseDB(t.TempDir(), brisedb.DBOptions{CacheSize: 4 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	server := httptest.NewServer(blobserver.New(db, nil).Handler())
	defer server.Close()

	payload := bytes.Repeat([]byte{0xff, 0, 0x80, 0x42}, 1<<18)
	if err := db.NewSession().SetBlob("large", payload, 0); err != nil {
		t.Fatal(err)
	}
	resp, err := server.Client().Get(server.URL + "/v1/blobs/large")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength != int64(len(payload)) {
		t.Fatalf("download status = %d, length = %d", resp.StatusCode, resp.ContentLength)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil || !bytes.Equal(data, payload) {
		t.Fatalf("download got %d bytes, error = %v, want %d matching bytes", len(data), err, len(payload))
	}
	if stats := db.CacheStats(); stats.Entries != 0 {
		t.Fatalf("download populated the full-blob cache: %+v", stats)
	}
}

func TestBlob_UploadLimitPreservesExistingBlob(t *testing.T) {
	db, err := brisedb.NewBriseDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ts := httptest.NewServer(blobserver.NewWithOptions(db, nil, blobserver.Options{MaxUploadBytes: 4}).Handler())
	defer ts.Close()

	put := func(data string, chunked bool) int {
		t.Helper()
		req, err := http.NewRequest(http.MethodPut, ts.URL+"/v1/blobs/key", strings.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		if chunked {
			req.ContentLength = -1
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	for _, chunked := range []bool{false, true} {
		if got := put("kept", chunked); got != http.StatusCreated {
			t.Fatalf("upload at the limit, chunked=%t: status = %d", chunked, got)
		}
		if got := put("over!", chunked); got != http.StatusRequestEntityTooLarge {
			t.Fatalf("oversized upload, chunked=%t: status = %d", chunked, got)
		}
		if got, ok := db.NewSession().Get("key"); !ok || got != "kept" {
			t.Fatalf("after oversized upload, chunked=%t: value = %q, present = %t", chunked, got, ok)
		}
	}
}

func TestBlob_StorageQuotaReturns507(t *testing.T) {
	db, err := brisedb.NewBriseDB(t.TempDir(), brisedb.DBOptions{MaxStorageBytes: 12})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	handler := blobserver.New(db, nil).Handler()
	for _, tc := range []struct {
		body string
		code int
	}{{"kept", http.StatusCreated}, {"next", http.StatusInsufficientStorage}} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/v1/blobs/key", strings.NewReader(tc.body)))
		if w.Code != tc.code {
			t.Fatalf("PUT: status = %d, want %d", w.Code, tc.code)
		}
	}
	if got, ok := db.NewSession().Get("key"); !ok || got != "kept" {
		t.Fatalf("stored value after rejected overwrite = %q, present = %t", got, ok)
	}
}

func TestBlob_RemoteStorageQuotaReturns507(t *testing.T) {
	remote := httptest.NewServer(volumeserver.New(&volumeserver.FuncBackend{
		WriteToVolumeFn: func(uint32, []byte) (volumeserver.WriteResult, error) {
			return volumeserver.WriteResult{}, brisedb.ErrStorageQuota
		},
	}, nil).Handler())
	defer remote.Close()
	db, err := brisedb.NewBriseDB(t.TempDir(), brisedb.DBOptions{
		VolumeServers: []string{remote.URL}, ReplicationFactor: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/v1/blobs/key", strings.NewReader("value"))
	blobserver.New(db, nil).Handler().ServeHTTP(w, req)
	if w.Code != http.StatusInsufficientStorage {
		t.Fatalf("remote quota status = %d, body = %s", w.Code, w.Body)
	}
	if _, ok := db.NewSession().GetBlobMeta("key"); ok {
		t.Fatal("write rejected by the remote quota was published")
	}
}

func TestBlob_RemoteUploadLimitReturns413(t *testing.T) {
	remote := httptest.NewServer(volumeserver.NewWithOptions(
		&volumeserver.FuncBackend{}, nil, volumeserver.Options{MaxUploadBytes: 3},
	).Handler())
	defer remote.Close()
	db, err := brisedb.NewBriseDB(t.TempDir(), brisedb.DBOptions{
		VolumeServers: []string{remote.URL}, ReplicationFactor: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/v1/blobs/key", strings.NewReader("over"))
	blobserver.New(db, nil).Handler().ServeHTTP(recorder, req)
	if recorder.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("remote limit status = %d, body = %s", recorder.Code, recorder.Body)
	}
	if _, ok := db.NewSession().GetBlobMeta("key"); ok {
		t.Fatal("a rejected replicated upload was published")
	}
}

func TestBlob_Head(t *testing.T) {
	ts, _ := newTestServer(t)

	body := []byte("metadata test")
	req, _ := http.NewRequest(http.MethodPut, ts.URL+"/v1/blobs/headkey", bytes.NewReader(body))
	http.DefaultClient.Do(req)

	resp, err := http.Head(ts.URL + "/v1/blobs/headkey")
	if err != nil {
		t.Fatalf("HEAD: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HEAD status: want 200, got %d", resp.StatusCode)
	}
	if resp.Header.Get("X-Brise-Size") == "" {
		t.Error("HEAD: missing X-Brise-Size header")
	}
}

func TestBlob_Delete(t *testing.T) {
	ts, _ := newTestServer(t)

	body := []byte("delete me")
	req, _ := http.NewRequest(http.MethodPut, ts.URL+"/v1/blobs/delkey", bytes.NewReader(body))
	http.DefaultClient.Do(req)

	req, _ = http.NewRequest(http.MethodDelete, ts.URL+"/v1/blobs/delkey", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("DELETE: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE status: want 204, got %d", resp.StatusCode)
	}

	resp, _ = http.Get(ts.URL + "/v1/blobs/delkey")
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("after DELETE: want 404, got %d", resp.StatusCode)
	}
}

func TestBlob_RangeRequest(t *testing.T) {
	ts, _ := newTestServer(t)

	body := []byte("0123456789abcdef")
	req, _ := http.NewRequest(http.MethodPut, ts.URL+"/v1/blobs/rangekey", bytes.NewReader(body))
	put, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	put.Body.Close()
	if put.StatusCode != http.StatusCreated {
		t.Fatalf("PUT status = %d", put.StatusCode)
	}

	// Request bytes 4-7 (inclusive)
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/v1/blobs/rangekey", nil)
	req.Header.Set("Range", "bytes=4-7")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET Range: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("Range status: want 206, got %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Range"); got != "bytes 4-7/16" {
		t.Fatalf("Content-Range = %q", got)
	}
	got, _ := io.ReadAll(resp.Body)
	if string(got) != "4567" {
		t.Errorf("Range body: want %q, got %q", "4567", got)
	}
}

func TestBlob_RangeOnEmptyBlob(t *testing.T) {
	ts, db := newTestServer(t)
	if err := db.NewSession().SetBlob("empty", nil, 0); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodGet, ts.URL+"/v1/blobs/empty", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=-1")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if got := resp.Header.Get("Content-Range"); resp.StatusCode != http.StatusRequestedRangeNotSatisfiable || got != "bytes */0" {
		t.Fatalf("empty range status = %d, Content-Range = %q", resp.StatusCode, got)
	}
}

func TestBlob_TTL(t *testing.T) {
	ts, _ := newTestServer(t)

	body := []byte("expires soon")
	req, _ := http.NewRequest(http.MethodPut, ts.URL+"/v1/blobs/ttlkey?ttl=1h", bytes.NewReader(body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	resp, err = http.Get(ts.URL + "/v1/blobs/ttlkey")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET with TTL: want 200, got %d", resp.StatusCode)
	}
	ttlHdr := resp.Header.Get("X-Brise-TTL")
	if ttlHdr == "" || ttlHdr == "0" {
		t.Errorf("expected non-zero X-Brise-TTL, got %q", ttlHdr)
	}
}

func TestBlob_NotFound(t *testing.T) {
	ts, _ := newTestServer(t)
	resp, _ := http.Get(ts.URL + "/v1/blobs/nosuchkey")
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("want 404, got %d", resp.StatusCode)
	}
}

func TestKeys_Endpoint(t *testing.T) {
	ts, _ := newTestServer(t)

	for _, k := range []string{"foo", "bar", "baz"} {
		req, _ := http.NewRequest(http.MethodPut, ts.URL+"/v1/blobs/"+k, strings.NewReader("v"))
		http.DefaultClient.Do(req)
	}

	resp, err := http.Get(ts.URL + "/v1/keys?pattern=b*")
	if err != nil {
		t.Fatalf("GET /v1/keys: %v", err)
	}
	defer resp.Body.Close()
	var result struct {
		Keys  []string `json:"keys"`
		Count int      `json:"count"`
	}
	json.NewDecoder(resp.Body).Decode(&result)
	if result.Count != 2 {
		t.Errorf("keys b*: want 2, got %d (%v)", result.Count, result.Keys)
	}
}

func TestScanRejectsInvalidPagination(t *testing.T) {
	db, err := brisedb.NewBriseDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	handler := blobserver.New(db, nil).Handler()
	for _, query := range []string{"cursor=-1", "count=10001", "count=bad"} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/scan?"+query, nil))
		if w.Code != http.StatusBadRequest {
			t.Errorf("query %q: status = %d, want 400", query, w.Code)
		}
	}
}

func TestScan_Endpoint(t *testing.T) {
	ts, _ := newTestServer(t)

	for i := 0; i < 5; i++ {
		key := "scankey" + string(rune('0'+i))
		req, _ := http.NewRequest(http.MethodPut, ts.URL+"/v1/blobs/"+key, strings.NewReader("v"))
		http.DefaultClient.Do(req)
	}

	resp, err := http.Get(ts.URL + "/v1/scan?cursor=0&count=3")
	if err != nil {
		t.Fatalf("GET /v1/scan: %v", err)
	}
	defer resp.Body.Close()
	var result struct {
		NextCursor int      `json:"next_cursor"`
		Keys       []string `json:"keys"`
		Count      int      `json:"count"`
	}
	json.NewDecoder(resp.Body).Decode(&result)
	if result.Count != 3 {
		t.Errorf("scan count: want 3, got %d", result.Count)
	}
	if result.NextCursor == 0 {
		t.Error("expected non-zero next_cursor after partial scan")
	}
}

func TestStatus_Endpoint(t *testing.T) {
	db, err := brisedb.NewBriseDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.NewSession().SetBlob("status-test", []byte("value"), 0); err != nil {
		t.Fatal(err)
	}
	stats := db.VolumeStats()
	if len(stats) == 0 || stats[0].Drive == "" || stats[0].Path == "" {
		t.Fatalf("expected internal volume paths, got %+v", stats)
	}
	w := httptest.NewRecorder()
	blobserver.New(db, nil).Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/status", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status: want 200, got %d", w.Code)
	}
	var result map[string]any
	if err := json.NewDecoder(w.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}
	if result["status"] != "ok" {
		t.Errorf("status field: want ok, got %v", result["status"])
	}
	if _, ok := result["storage"]; ok {
		t.Fatal("default status response unexpectedly includes storage stats")
	}
	volumes, ok := result["volumes"].([]any)
	if !ok || len(volumes) != len(stats) {
		t.Fatalf("volumes = %v, want %d entries", result["volumes"], len(stats))
	}
	for i, entry := range volumes {
		volume, ok := entry.(map[string]any)
		if !ok {
			t.Fatalf("volume %d = %v", i, entry)
		}
		if len(volume) != 2 || volume["vol_id"] != float64(stats[i].VolumeID) || volume["size_bytes"] != float64(stats[i].Size) {
			t.Errorf("volume %d = %v, want only vol_id %d and size_bytes %d", i, volume, stats[i].VolumeID, stats[i].Size)
		}
	}
}

func TestStatus_StorageStatsOptIn(t *testing.T) {
	db, err := brisedb.NewBriseDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.NewSession().SetBlob("storage-test", []byte("value"), 0); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	blobserver.New(db, nil).Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/status?storage=1", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status: want 200, got %d: %s", w.Code, w.Body)
	}
	var result map[string]any
	if err := json.NewDecoder(w.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}
	storage, ok := result["storage"].(map[string]any)
	if !ok {
		t.Fatalf("storage = %v, want object", result["storage"])
	}
	stats, err := db.StorageStats()
	if err != nil {
		t.Fatalf("StorageStats: %v", err)
	}
	want := map[string]uint64{
		"volume_bytes":      stats.VolumeBytes,
		"live_bytes":        stats.LiveBytes,
		"reclaimable_bytes": stats.ReclaimableBytes,
	}
	if len(storage) != len(want) {
		t.Fatalf("storage fields = %v, want exactly %v", storage, want)
	}
	for key, value := range want {
		if storage[key] != float64(value) {
			t.Errorf("storage[%q] = %v, want %d", key, storage[key], value)
		}
	}
}
