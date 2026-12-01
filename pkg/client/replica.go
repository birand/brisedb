package client

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"strings"
	"unicode"
)

// ReplicaConn connects to a primary brisedb server and streams WAL entries.
// Callers provide an ApplyFunc that is invoked for each JSON entry line.
type ReplicaConn struct {
	conn net.Conn
	r    *bufio.Reader
}

// DialReplica connects to primaryAddr and sends the REPLICATE handshake.
// It applies snapshot entries up to +READY and returns a live stream.
func DialReplica(primaryAddr string, applyFn func([]byte) error) (*ReplicaConn, error) {
	return DialReplicaContext(context.Background(), primaryAddr, applyFn)
}

// DialReplicaContext allows cancellation while connecting and applying the snapshot.
// The caller owns the returned connection and controls the live stream separately.
func DialReplicaContext(ctx context.Context, primaryAddr string, applyFn func([]byte) error) (*ReplicaConn, error) {
	return DialReplicaWithToken(ctx, primaryAddr, "", applyFn)
}

// DialReplicaWithToken authenticates the replication handshake when a token is set.
func DialReplicaWithToken(ctx context.Context, primaryAddr, token string, applyFn func([]byte) error) (*ReplicaConn, error) {
	return DialReplicaWithOptions(ctx, primaryAddr, ReplicaOptions{Token: token}, applyFn)
}

// ReplicaOptions configures authentication and TLS for the primary connection.
type ReplicaOptions struct {
	Token     string
	TLSConfig *tls.Config
}

// DialReplicaWithOptions applies the snapshot over the configured transport.
func DialReplicaWithOptions(ctx context.Context, primaryAddr string, opts ReplicaOptions, applyFn func([]byte) error) (*ReplicaConn, error) {
	token := opts.Token
	command := "REPLICATE\n"
	if token != "" {
		if strings.IndexFunc(token, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
			return nil, fmt.Errorf("replica: token must not contain spaces or control characters")
		}
		command = "REPLICATE " + token + "\n"
	}
	conn, err := dialTCP(ctx, primaryAddr, opts.TLSConfig)
	if err != nil {
		return nil, fmt.Errorf("replica: dial %s: %w", primaryAddr, err)
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	if _, err := io.WriteString(conn, command); err != nil {
		conn.Close()
		return nil, fmt.Errorf("replica: send REPLICATE: %w", err)
	}

	r := bufio.NewReader(conn)

	// Consume snapshot entries until +READY
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			conn.Close()
			return nil, fmt.Errorf("replica: reading snapshot: %w", err)
		}
		line = strings.TrimRight(line, "\n")
		if line == "+READY" {
			break
		}
		if !strings.HasPrefix(line, "+") {
			conn.Close()
			return nil, fmt.Errorf("replica: unexpected line during snapshot: %q", line)
		}
		entry := []byte(line[1:])
		if err := applyFn(entry); err != nil {
			conn.Close()
			return nil, fmt.Errorf("replica: apply snapshot entry: %w", err)
		}
	}

	if !stop() {
		conn.Close()
		return nil, ctx.Err()
	}
	return &ReplicaConn{conn: conn, r: r}, nil
}

// Stream reads live WAL entries from the primary and calls applyFn for each.
// Blocks until the connection is closed or an error occurs.
func (rc *ReplicaConn) Stream(applyFn func([]byte) error) error {
	for {
		line, err := rc.r.ReadString('\n')
		if err != nil {
			return err
		}
		line = strings.TrimRight(line, "\n")
		if !strings.HasPrefix(line, "+") {
			continue
		}
		if err := applyFn([]byte(line[1:])); err != nil {
			return err
		}
	}
}

// Close closes the underlying connection.
func (rc *ReplicaConn) Close() error {
	return rc.conn.Close()
}
