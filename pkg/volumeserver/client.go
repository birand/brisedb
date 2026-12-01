package volumeserver

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"time"

	"github.com/birand/brisedb/internal/httpbody"
	"github.com/birand/brisedb/internal/storagequota"
)

// Client talks to a remote volume server over HTTP.
type Client struct {
	baseURL string
	http    *http.Client
	token   string
}

// NewClient creates a Client for the volume server at baseURL (e.g. "http://host:8080").
// Each Client gets its own http.Transport so its connection pool is not shared
// with other clients or the process-wide http.DefaultTransport.
// Pool sizing is tuned for concurrent blob writes (replication fan-out).
func NewClient(baseURL string) *Client {
	return NewClientWithToken(baseURL, "")
}

// NewClientWithToken sends a bearer token to the configured volume server.
func NewClientWithToken(baseURL, token string) *Client {
	return NewClientWithTLS(baseURL, token, nil)
}

// NewClientWithTLS configures trust for HTTPS volume requests.
func NewClientWithTLS(baseURL, token string, config *tls.Config) *Client {
	t := &http.Transport{
		// Allow up to 64 idle keep-alive connections to this one server so
		// concurrent replicated writes don't queue behind each other.
		MaxIdleConnsPerHost: 64,
		MaxConnsPerHost:     64,
		// Keep connections alive for 90 s (well above a typical request RTT).
		IdleConnTimeout: 90 * time.Second,
		// Standard dial / TLS timeouts.
		ResponseHeaderTimeout: 30 * time.Second,
		DisableCompression:    true, // blobs are already binary; compression wastes CPU
	}
	if config != nil {
		t.TLSClientConfig = config.Clone()
	}
	client := &Client{
		baseURL: baseURL,
		http:    &http.Client{Timeout: 30 * time.Second, Transport: t},
		token:   token,
	}
	if token != "" {
		client.http.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	return client
}

func (c *Client) do(ctx context.Context, method, url string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	return c.http.Do(req)
}

// WriteToVolume sends data to a specific volume on the remote server.
// Used for replicated writes to ensure all group members use the same volume ID.
func (c *Client) WriteToVolume(id uint32, data []byte) (WriteResult, error) {
	return c.writeToVolume(id, data, false)
}

// WriteToVolumeSync requires acknowledgement that the remote append is durable.
func (c *Client) WriteToVolumeSync(id uint32, data []byte) (WriteResult, error) {
	return c.writeToVolume(id, data, true)
}

func (c *Client) writeToVolume(id uint32, data []byte, durable bool) (WriteResult, error) {
	url := fmt.Sprintf("%s/write?vol=%d", c.baseURL, id)
	if durable {
		url += "&sync=1"
	}
	resp, err := c.do(context.Background(), http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		return WriteResult{}, fmt.Errorf("volume client write-to-volume: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusRequestEntityTooLarge {
		return WriteResult{}, httpbody.ErrUploadTooLarge
	}
	if resp.StatusCode == http.StatusInsufficientStorage {
		return WriteResult{}, storagequota.ErrExceeded
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return WriteResult{}, fmt.Errorf("volume client write-to-volume: server returned %d: %s", resp.StatusCode, body)
	}
	if durable && resp.Header.Get(volumeSyncedHeader) != "1" {
		return WriteResult{}, fmt.Errorf("volume client write-to-volume: server did not confirm sync")
	}
	var result WriteResult
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return WriteResult{}, fmt.Errorf("volume client write-to-volume: decode: %w", err)
	}
	return result, nil
}

// Write sends data to the remote volume server and returns the blob address.
func (c *Client) Write(data []byte) (WriteResult, error) {
	resp, err := c.do(context.Background(), http.MethodPost, c.baseURL+"/write", bytes.NewReader(data))
	if err != nil {
		return WriteResult{}, fmt.Errorf("volume client write: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusRequestEntityTooLarge {
		return WriteResult{}, httpbody.ErrUploadTooLarge
	}
	if resp.StatusCode == http.StatusInsufficientStorage {
		return WriteResult{}, storagequota.ErrExceeded
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return WriteResult{}, fmt.Errorf("volume client write: server returned %d: %s", resp.StatusCode, body)
	}
	var result WriteResult
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return WriteResult{}, fmt.Errorf("volume client write: decode response: %w", err)
	}
	return result, nil
}

// Read retrieves a blob from the remote volume server.
func (c *Client) Read(volID uint32, offset, size uint64) ([]byte, error) {
	body, err := c.OpenRead(context.Background(), volID, offset, size)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	data, err := io.ReadAll(body)
	if err != nil {
		return nil, err
	}
	if uint64(len(data)) != size {
		return nil, fmt.Errorf("volume client read: got %d bytes, want %d", len(data), size)
	}
	return data, nil
}

// OpenRead opens a remote blob body without buffering it in memory.
func (c *Client) OpenRead(ctx context.Context, volID uint32, offset, size uint64) (io.ReadCloser, error) {
	url := fmt.Sprintf("%s/read?vol=%d&off=%d&sz=%d", c.baseURL, volID, offset, size)
	resp, err := c.do(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("volume client read: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("volume client read: server returned %d: %s", resp.StatusCode, body)
	}
	if resp.ContentLength >= 0 && uint64(resp.ContentLength) != size {
		resp.Body.Close()
		return nil, fmt.Errorf("volume client read: response length = %d, want %d", resp.ContentLength, size)
	}
	return resp.Body, nil
}

// ReadRange retrieves part of a blob, with support for older volume servers
// that respond with the full blob.
func (c *Client) ReadRange(volID uint32, offset, size, start, length uint64) ([]byte, error) {
	if start > size || length > size-start || size > math.MaxInt64 || length >= math.MaxInt64 {
		return nil, fmt.Errorf("volume client read: invalid range")
	}
	if length == 0 {
		return []byte{}, nil
	}
	url := fmt.Sprintf("%s/read?vol=%d&off=%d&sz=%d&start=%d&length=%d", c.baseURL, volID, offset, size, start, length)
	resp, err := c.do(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("volume client read range: %w", err)
	}
	defer resp.Body.Close()

	limit := int64(length)
	switch resp.StatusCode {
	case http.StatusPartialContent:
		want := fmt.Sprintf("bytes %d-%d/%d", start, start+length-1, size)
		if got := resp.Header.Get("Content-Range"); got != want {
			return nil, fmt.Errorf("volume client read range: got %q, want %q", got, want)
		}
		limit++
	case http.StatusOK:
		if resp.ContentLength >= 0 && uint64(resp.ContentLength) != size {
			return nil, fmt.Errorf("volume client read range: full response size = %d, want %d", resp.ContentLength, size)
		}
		if _, err := io.CopyN(io.Discard, resp.Body, int64(start)); err != nil {
			return nil, fmt.Errorf("volume client read range: skip prefix: %w", err)
		}
	default:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("volume client read range: server returned %d: %s", resp.StatusCode, body)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return nil, err
	}
	if uint64(len(data)) != length {
		return nil, fmt.Errorf("volume client read range: got %d bytes, want %d", len(data), length)
	}
	return data, nil
}

// Stats returns volume info from the remote server.
func (c *Client) Stats() ([]VolumeStat, error) {
	resp, err := c.do(context.Background(), http.MethodGet, c.baseURL+"/status", nil)
	if err != nil {
		return nil, fmt.Errorf("volume client status: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("volume client status: server returned %d: %s", resp.StatusCode, body)
	}
	var stats []VolumeStat
	if err := json.NewDecoder(resp.Body).Decode(&stats); err != nil {
		return nil, fmt.Errorf("volume client status: decode: %w", err)
	}
	return stats, nil
}

// BaseURL returns the server's base URL (used as a unique identifier).
func (c *Client) BaseURL() string { return c.baseURL }
