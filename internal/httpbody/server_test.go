package httpbody

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestConnectionLimitCountsIdleConnections(t *testing.T) {
	for _, mode := range []string{"HTTP", "HTTPS"} {
		t.Run(mode, func(t *testing.T) {
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			}))
			server.Listener = limitConnections(server.Listener, 1)
			accepted := make(chan struct{}, 1)
			closed := make(chan struct{}, 1)
			server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
				switch state {
				case http.StateNew:
					select {
					case accepted <- struct{}{}:
					default:
					}
				case http.StateClosed:
					select {
					case closed <- struct{}{}:
					default:
					}
				}
			}
			if mode == "HTTPS" {
				server.StartTLS()
			} else {
				server.Start()
			}
			defer server.Close()

			addr := server.Listener.Addr().String()
			idle, err := net.DialTimeout("tcp", addr, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer idle.Close()
			select {
			case <-accepted:
			case <-time.After(2 * time.Second):
				t.Fatal("idle connection was not accepted")
			}

			excess, err := net.DialTimeout("tcp", addr, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer excess.Close()
			if err := excess.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, err := excess.Read(make([]byte, 1)); err == nil {
				t.Fatal("connection over the quota received data")
			} else if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				t.Fatal("connection over the quota remained open")
			}

			if err := idle.Close(); err != nil {
				t.Fatal(err)
			}
			select {
			case <-closed:
			case <-time.After(2 * time.Second):
				t.Fatal("server did not close the idle connection")
			}
			client := server.Client()
			client.Timeout = 2 * time.Second
			response, err := client.Get(server.URL)
			if err != nil {
				t.Fatalf("connection after slot release: %v", err)
			}
			defer response.Body.Close()
			if response.StatusCode != http.StatusNoContent {
				t.Fatalf("got HTTP %d after slot release", response.StatusCode)
			}
		})
	}
}
