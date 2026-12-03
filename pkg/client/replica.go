package client

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"strings"
	"time"
	"unicode"
)

const replicaLiveIdleTimeout = time.Minute

// ReplicaConn connects to a primary brisedb server and streams WAL entries.
// Callers provide an ApplyFunc that is invoked for each JSON entry line.
type ReplicaConn struct {
	conn            net.Conn
	r               *bufio.Reader
	reader          *replicaReader
	liveIdleTimeout time.Duration
}

type replicaReader struct {
	net.Conn
	idleTimeout time.Duration
}

func (r *replicaReader) Read(p []byte) (int, error) {
	if r.idleTimeout > 0 {
		// Refresh on each socket read so large frames can keep making progress.
		if err := r.SetReadDeadline(time.Now().Add(r.idleTimeout)); err != nil {
			return 0, err
		}
	}
	return r.Conn.Read(p)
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

// ReplicaOptions configures the primary connection and snapshot reads.
type ReplicaOptions struct {
	Token               string
	TLSConfig           *tls.Config
	ConnectTimeout      time.Duration // Maximum time for DNS, TCP, and TLS setup. Zero uses the caller's context.
	SnapshotIdleTimeout time.Duration // Maximum wait for a snapshot socket read. Zero disables it.
}

// DialReplicaWithOptions applies the snapshot over the configured transport.
func DialReplicaWithOptions(ctx context.Context, primaryAddr string, opts ReplicaOptions, applyFn func([]byte) error) (*ReplicaConn, error) {
	if opts.ConnectTimeout < 0 {
		return nil, fmt.Errorf("replica: connect timeout must be non-negative")
	}
	if opts.SnapshotIdleTimeout < 0 {
		return nil, fmt.Errorf("replica: snapshot idle timeout must be non-negative")
	}
	token := opts.Token
	command := "REPLICATE\n"
	if token != "" {
		if strings.IndexFunc(token, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
			return nil, fmt.Errorf("replica: token must not contain spaces or control characters")
		}
		command = "REPLICATE " + token + "\n"
	}
	dialCtx := ctx
	cancelDial := func() {}
	if opts.ConnectTimeout > 0 {
		dialCtx, cancelDial = context.WithTimeout(ctx, opts.ConnectTimeout)
	}
	conn, err := dialTCP(dialCtx, primaryAddr, opts.TLSConfig)
	cancelDial()
	if err != nil {
		return nil, fmt.Errorf("replica: dial %s: %w", primaryAddr, err)
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	if _, err := io.WriteString(conn, command); err != nil {
		conn.Close()
		return nil, fmt.Errorf("replica: send REPLICATE: %w", err)
	}

	reader := &replicaReader{Conn: conn, idleTimeout: opts.SnapshotIdleTimeout}
	r := bufio.NewReader(reader)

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

	if reader.idleTimeout > 0 {
		if err := conn.SetReadDeadline(time.Time{}); err != nil {
			conn.Close()
			return nil, fmt.Errorf("replica: clear snapshot read deadline: %w", err)
		}
		reader.idleTimeout = 0
	}
	if !stop() {
		conn.Close()
		return nil, ctx.Err()
	}
	return &ReplicaConn{conn: conn, r: r, reader: reader, liveIdleTimeout: replicaLiveIdleTimeout}, nil
}

// Stream reads live WAL entries from the primary and calls applyFn for each.
// Blocks until the connection closes, a read times out, or another error occurs.
func (rc *ReplicaConn) Stream(applyFn func([]byte) error) error {
	for {
		line, err := rc.r.ReadString('\n')
		if err != nil {
			return err
		}
		line = strings.TrimRight(line, "\n")
		if line == "!HEARTBEAT" {
			// Older primaries may stay silent on an idle stream indefinitely.
			rc.reader.idleTimeout = rc.liveIdleTimeout
			continue
		}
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
