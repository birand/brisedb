package httpbody

import (
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"
)

const (
	DefaultReadTimeout    = 2 * time.Minute
	DefaultWriteTimeout   = 5 * time.Minute
	DefaultMaxConnections = 1024
)

// NewServer sets network deadlines for HTTP endpoints, including uploads.
func NewServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr: addr, Handler: handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       DefaultReadTimeout,
		WriteTimeout:      DefaultWriteTimeout,
		IdleTimeout:       time.Minute,
	}
}

// ListenAndServe applies a connection limit before HTTP or TLS processing.
// A zero limit selects DefaultMaxConnections.
func ListenAndServe(server *http.Server, maxConnections int) error {
	if maxConnections < 0 {
		return fmt.Errorf("HTTP connection limit must be non-negative")
	}
	if maxConnections == 0 {
		maxConnections = DefaultMaxConnections
	}

	addr := server.Addr
	if addr == "" {
		addr = ":http"
		if server.TLSConfig != nil {
			addr = ":https"
		}
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	listener = limitConnections(listener, maxConnections)
	defer listener.Close()
	if server.TLSConfig != nil {
		return server.ServeTLS(listener, "", "")
	}
	return server.Serve(listener)
}

func limitConnections(listener net.Listener, limit int) net.Listener {
	return &limitedListener{Listener: listener, active: make(chan struct{}, limit)}
}

type limitedListener struct {
	net.Listener
	active chan struct{}
}

func (l *limitedListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		select {
		case l.active <- struct{}{}:
			return &limitedConn{Conn: conn, release: func() { <-l.active }}, nil
		default:
			conn.Close()
		}
	}
}

type limitedConn struct {
	net.Conn
	release  func()
	once     sync.Once
	closeErr error
}

func (c *limitedConn) Close() error {
	c.once.Do(func() {
		c.closeErr = c.Conn.Close()
		c.release()
	})
	return c.closeErr
}
