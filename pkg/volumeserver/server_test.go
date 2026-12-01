package volumeserver_test

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/birand/brisedb/pkg/volumeserver"
)

func TestVolumeClientHTTPSVerifiesCertificate(t *testing.T) {
	ts := httptest.NewTLSServer(volumeserver.NewWithOptions(&memBackend{}, nil,
		volumeserver.Options{Token: "https-volume-test"}).Handler())
	defer ts.Close()
	if _, err := volumeserver.NewClientWithTLS(ts.URL, "https-volume-test", &tls.Config{
		RootCAs: x509.NewCertPool(),
	}).Stats(); err == nil {
		t.Fatal("HTTPS client trusted an unknown certificate")
	}
	roots := x509.NewCertPool()
	roots.AddCert(ts.Certificate())
	if _, err := volumeserver.NewClientWithTLS(ts.URL, "https-volume-test", &tls.Config{RootCAs: roots}).Stats(); err != nil {
		t.Fatal(err)
	}
}

func TestVolumeEndpointsRequireConfiguredToken(t *testing.T) {
	backend := &memBackend{}
	ts := httptest.NewServer(volumeserver.NewWithOptions(backend, nil, volumeserver.Options{Token: "volume-test-token"}).Handler())
	defer ts.Close()
	for path, method := range map[string]string{"/write": http.MethodPost, "/read": http.MethodGet, "/status": http.MethodGet} {
		req, err := http.NewRequest(method, ts.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer wrong")
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s: status = %d, want 401", path, resp.StatusCode)
		}
	}
	client := volumeserver.NewClientWithToken(ts.URL, "volume-test-token")
	addr, err := client.Write([]byte("kept"))
	if err != nil {
		t.Fatal(err)
	}
	if data, err := client.ReadRange(addr.VolumeID, addr.Offset, addr.Size, 1, 2); err != nil || string(data) != "ep" {
		t.Fatalf("authorized range = %q, error = %v", data, err)
	}
	if _, err := client.Stats(); err != nil {
		t.Fatal(err)
	}
}

func TestServer_UploadLimit(t *testing.T) {
	backend := &memBackend{}
	handler := volumeserver.NewWithOptions(backend, nil, volumeserver.Options{MaxUploadBytes: 4}).Handler()
	for _, chunked := range []bool{false, true} {
		req := httptest.NewRequest(http.MethodPost, "/write?vol=1", strings.NewReader("large"))
		if chunked {
			req.ContentLength = -1
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusRequestEntityTooLarge || len(backend.blobs) != 0 {
			t.Fatalf("oversized upload, chunked=%t: status = %d, records = %d", chunked, w.Code, len(backend.blobs))
		}
	}
	req := httptest.NewRequest(http.MethodPost, "/write?vol=1", strings.NewReader("okay"))
	req.ContentLength = -1
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK || len(backend.blobs) != 1 {
		t.Fatalf("upload at limit: status = %d, records = %d", w.Code, len(backend.blobs))
	}
}

func TestDurableAppendRejectsLegacyAcknowledgement(t *testing.T) {
	legacy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"vol_id":1,"offset":0,"size":4}`)
	}))
	defer legacy.Close()
	client := volumeserver.NewClient(legacy.URL)
	if _, err := client.WriteToVolumeSync(1, []byte("data")); err == nil {
		t.Fatal("accepted durable write without a sync acknowledgement")
	}
	if _, err := client.WriteToVolume(1, []byte("data")); err != nil {
		t.Fatal(err)
	}
}

// memBackend is an in-memory Backend for unit tests.
type memBackend struct {
	blobs [][]byte
}

func (m *memBackend) WriteToVolume(_ uint32, data []byte) (volumeserver.WriteResult, error) {
	return m.Write(data) // reuse same logic for tests
}

func (m *memBackend) Write(data []byte) (volumeserver.WriteResult, error) {
	id := uint32(len(m.blobs))
	m.blobs = append(m.blobs, data)
	return volumeserver.WriteResult{VolumeID: 0, Offset: uint64(id), Size: uint64(len(data))}, nil
}

func (m *memBackend) Read(volID uint32, offset, size uint64) ([]byte, error) {
	idx := int(offset)
	if idx >= len(m.blobs) {
		return nil, nil
	}
	return m.blobs[idx], nil
}

func (m *memBackend) Stats() []volumeserver.VolumeStat {
	return []volumeserver.VolumeStat{{VolumeID: 0, Drive: "/tmp", Path: "/tmp/vol-0.data", Size: 100}}
}

func TestServer_WriteRead(t *testing.T) {
	srv := volumeserver.New(&memBackend{}, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	client := volumeserver.NewClient(ts.URL)

	payload := []byte("hello brisedb")
	res, err := client.Write(payload)
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if res.Size != uint64(len(payload)) {
		t.Errorf("Size: want %d, got %d", len(payload), res.Size)
	}

	got, err := client.Read(res.VolumeID, res.Offset, res.Size)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Errorf("Read: want %q, got %q", payload, got)
	}
}

func TestClient_ReadRange(t *testing.T) {
	const payload = "0123456789"
	for _, partial := range []bool{true, false} {
		t.Run(fmt.Sprintf("range_backend_%t", partial), func(t *testing.T) {
			fallback := &memBackend{blobs: [][]byte{[]byte(payload)}}
			var backend volumeserver.Backend = fallback
			if partial {
				backend = &volumeserver.FuncBackend{
					ReadFn: func(uint32, uint64, uint64) ([]byte, error) {
						return nil, fmt.Errorf("did not expect a full blob read")
					},
					ReadRangeFn: func(_ uint32, _, size, start, length uint64) ([]byte, error) {
						if size != 10 || start != 3 || length != 2 {
							return nil, fmt.Errorf("unexpected range: size=%d, start=%d, length=%d", size, start, length)
						}
						return []byte(payload[start : start+length]), nil
					},
				}
			}
			ts := httptest.NewServer(volumeserver.New(backend, nil).Handler())
			defer ts.Close()
			data, err := volumeserver.NewClient(ts.URL).ReadRange(0, 0, 10, 3, 2)
			if err != nil || string(data) != "34" {
				t.Fatalf("range read = %q, error = %v, want 34", data, err)
			}
		})
	}
}

func TestServer_Status(t *testing.T) {
	backend := &memBackend{}
	srv := volumeserver.New(backend, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/status")
	if err != nil {
		t.Fatalf("GET /status: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /status status = %d, want %d", resp.StatusCode, http.StatusOK)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("read /status: %v", err)
	}
	var entries []map[string]json.RawMessage
	if err := json.Unmarshal(body, &entries); err != nil {
		t.Fatalf("decode /status: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("/status entries = %d, want 1", len(entries))
	}
	for _, field := range []string{"drive", "path"} {
		if _, ok := entries[0][field]; ok {
			t.Errorf("/status exposed %q: %s", field, body)
		}
	}
	var volID uint32
	var size uint64
	if err := json.Unmarshal(entries[0]["vol_id"], &volID); err != nil || volID != 0 {
		t.Errorf("/status vol_id = %s, want 0", entries[0]["vol_id"])
	}
	if err := json.Unmarshal(entries[0]["size_bytes"], &size); err != nil || size != 100 {
		t.Errorf("/status size_bytes = %s, want 100", entries[0]["size_bytes"])
	}
	if got := backend.Stats()[0]; got.Drive != "/tmp" || got.Path != "/tmp/vol-0.data" {
		t.Fatalf("backend stats changed: %+v", got)
	}

	client := volumeserver.NewClient(ts.URL)
	stats, err := client.Stats()
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if len(stats) == 0 {
		t.Error("expected at least one stat entry")
	} else if stats[0].VolumeID != 0 || stats[0].Size != 100 {
		t.Errorf("Stats = %+v, want volume ID 0 and size 100", stats[0])
	}
}
