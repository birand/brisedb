package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/birand/brisedb/pkg/access"
	"github.com/birand/brisedb/pkg/brisedb"
)

const (
	defaultMaxReplicaConnections = 8
	defaultMaxReplicaQueueBytes  = 64 << 20
	defaultMaxCommandBytes       = 256 << 10
	replicationHeartbeatInterval = 15 * time.Second
)

var errCommandTooLong = errors.New("command line exceeds size limit")

// Server accepts TCP connections and handles brisedb commands per connection.
type Server struct {
	readTimeout      time.Duration
	writeTimeout     time.Duration
	maxConnections   int
	maxCommandBytes  int
	tokens           access.Tokens
	replicationToken string
	db               *brisedb.BriseDB
	listener         net.Listener
	wg               sync.WaitGroup
	mu               sync.Mutex
	closing          bool
	conns            map[net.Conn]struct{}
	ReadOnly         bool // when true, write commands are rejected (replica mode)

	maxReplicaConnections int
	maxReplicaQueueBytes  uint64
	replicaConnections    int // guarded by mu
}

// New creates a Server bound to addr.
func New(db *brisedb.BriseDB, addr string) (*Server, error) {
	return NewWithReplicationToken(db, addr, "")
}

// NewWithReplicationToken optionally requires a token for REPLICATE.
func NewWithReplicationToken(db *brisedb.BriseDB, addr, token string) (*Server, error) {
	return NewWithOptions(db, addr, Options{ReplicationToken: token})
}

// Options configures protection for TCP connections and replication.
type Options struct {
	TLSConfig        *tls.Config
	ReplicationToken string
	ClientTokens     access.Tokens
	ReadTimeout      time.Duration // zero uses the two-minute default
	WriteTimeout     time.Duration // zero uses the 30-second default
	MaxConnections   int           // zero uses the 1024-connection default
	MaxCommandBytes  int           // zero uses the 256 KiB default, excluding the line ending

	MaxReplicaConnections int    // zero uses the eight-connection default
	MaxReplicaQueueBytes  uint64 // zero uses the 64 MiB per-replica default
}

// NewWithOptions creates a TCP server with optional TLS and replication auth.
func NewWithOptions(db *brisedb.BriseDB, addr string, opts Options) (*Server, error) {
	if opts.ReadTimeout < 0 || opts.WriteTimeout < 0 || opts.MaxConnections < 0 || opts.MaxReplicaConnections < 0 {
		return nil, fmt.Errorf("TCP deadlines and connection limits must be non-negative")
	}
	if opts.MaxCommandBytes < 0 || opts.MaxCommandBytes > math.MaxInt-2 {
		return nil, fmt.Errorf("TCP command size limit must be between 0 and %d bytes", math.MaxInt-2)
	}
	if opts.ReadTimeout == 0 {
		opts.ReadTimeout = 2 * time.Minute
	}
	if opts.WriteTimeout == 0 {
		opts.WriteTimeout = 30 * time.Second
	}
	if opts.MaxConnections == 0 {
		opts.MaxConnections = 1024
	}
	if opts.MaxReplicaQueueBytes == 0 {
		opts.MaxReplicaQueueBytes = defaultMaxReplicaQueueBytes
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("listen %s: %w", addr, err)
	}
	if opts.TLSConfig != nil {
		l = tls.NewListener(l, opts.TLSConfig.Clone())
	}
	return &Server{
		db: db, listener: l, conns: make(map[net.Conn]struct{}), replicationToken: opts.ReplicationToken, tokens: opts.ClientTokens,
		readTimeout: opts.ReadTimeout, writeTimeout: opts.WriteTimeout, maxConnections: opts.MaxConnections,
		maxReplicaConnections: opts.MaxReplicaConnections, maxCommandBytes: opts.MaxCommandBytes,
		maxReplicaQueueBytes: opts.MaxReplicaQueueBytes,
	}, nil
}

// Start accepts connections until Shutdown is called.
func (s *Server) Start() error {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			s.mu.Lock()
			closing := s.closing
			s.mu.Unlock()
			if closing {
				s.wg.Wait()
				return nil
			}
			return err
		}
		s.mu.Lock()
		if s.closing || len(s.conns) >= s.maxConnections {
			s.mu.Unlock()
			conn.Close()
			continue
		}
		s.conns[conn] = struct{}{}
		s.wg.Add(1)
		s.mu.Unlock()
		go func(conn net.Conn) {
			defer s.wg.Done()
			defer func() {
				s.mu.Lock()
				delete(s.conns, conn)
				s.mu.Unlock()
			}()
			s.handleConn(conn)
		}(conn)
	}
}

// Shutdown closes the listener and active connections, then waits for handlers.
func (s *Server) Shutdown() error {
	s.mu.Lock()
	var err error
	if !s.closing {
		s.closing = true
		err = s.listener.Close()
		for conn := range s.conns {
			conn.Close()
		}
	}
	s.mu.Unlock()
	s.wg.Wait()
	return err
}

// Addr returns the address the server is listening on.
func (s *Server) Addr() string {
	return s.listener.Addr().String()
}

func (s *Server) writeLine(conn net.Conn, w *bufio.Writer, mu *sync.Mutex, line string) error {
	mu.Lock()
	defer mu.Unlock()
	if !safeTextLine(line) {
		line = "-ERROR: response cannot be represented as a text line"
	}
	if s.writeTimeout > 0 {
		if err := conn.SetWriteDeadline(time.Now().Add(s.writeTimeout)); err != nil {
			return err
		}
		defer conn.SetWriteDeadline(time.Time{})
	}
	if _, err := fmt.Fprintf(w, "%s\n", line); err != nil {
		return err
	}
	return w.Flush()
}

func safeTextLine(value string) bool {
	return utf8.ValidString(value) && !strings.ContainsAny(value, "\r\n")
}

func safeTextLines(values []string) bool {
	for _, value := range values {
		if !safeTextLine(value) {
			return false
		}
	}
	return true
}

func newCommandScanner(r io.Reader, limit int) *bufio.Scanner {
	scanner := bufio.NewScanner(r)
	// Allow room for CRLF and detect oversize input before Scanner fills
	// its buffer and emits its own token-size error.
	scanner.Buffer(nil, limit+2)
	scanner.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		if atEOF && bytes.IndexByte(data, '\n') < 0 {
			if len(data) > limit {
				return 0, nil, errCommandTooLong
			}
			return len(data), nil, nil
		}
		advance, line, err := bufio.ScanLines(data, atEOF)
		if len(line) > limit || (line == nil && len(data) > limit+1) {
			return 0, nil, errCommandTooLong
		}
		return advance, line, err
	})
	return scanner
}

func (s *Server) handleConn(conn net.Conn) {
	defer conn.Close()
	if tlsConn, ok := conn.(*tls.Conn); ok {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := tlsConn.HandshakeContext(ctx)
		cancel()
		if err != nil {
			return
		}
	}

	session := s.db.NewSession()
	ps := s.db.PubSub()

	// msgCh receives pub/sub messages for this connection.
	msgCh := make(chan brisedb.Message, 256)
	// done signals the message-forwarder goroutine to stop.
	done := make(chan struct{})

	// subChannels tracks which channels this connection is subscribed to.
	subChannels := make(map[string]bool)

	commandLimit := s.maxCommandBytes
	if commandLimit == 0 {
		commandLimit = defaultMaxCommandBytes
	}
	scanner := newCommandScanner(conn, commandLimit)
	w := bufio.NewWriter(conn)
	var wmu sync.Mutex

	respond := func(msg string) {
		if err := s.writeLine(conn, w, &wmu, msg); err != nil {
			conn.Close()
		}
	}

	// Forwarder: pushes received pub/sub messages to the client.
	go func() {
		for {
			select {
			case msg := <-msgCh:
				respond(fmt.Sprintf("+MESSAGE %s %s", msg.Channel, msg.Payload))
			case <-done:
				return
			}
		}
	}()

	defer func() {
		ps.UnsubscribeAll(msgCh)
		close(done)
	}()

	role := access.None
	for {
		deadline := time.Time{}
		if len(subChannels) == 0 {
			deadline = time.Now().Add(s.readTimeout)
		}
		if err := conn.SetReadDeadline(deadline); err != nil || !scanner.Scan() {
			if errors.Is(scanner.Err(), errCommandTooLong) {
				respond(fmt.Sprintf("-ERROR: command exceeds %d bytes", commandLimit))
			}
			return
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		parts := strings.Fields(line)
		cmd := strings.ToUpper(parts[0])
		args := parts[1:]

		if cmd == "AUTH" {
			if !s.tokens.Enabled() || role != access.None || len(args) != 1 {
				respond("-ERROR: authentication unavailable")
				continue
			}
			role = s.tokens.Authenticate(args[0])
			if role == access.None {
				respond("-ERROR: invalid client token")
			} else {
				respond("+OK")
			}
			continue
		}
		if s.tokens.Enabled() && cmd != "REPLICATE" && cmd != "STOP" {
			if role == access.None {
				respond("-ERROR: authentication required")
				continue
			}
			if role < commandRole(cmd) {
				respond("-ERROR: permission denied")
				continue
			}
		}

		// Replica mode: only allow reads, REPLICATE is only for primary→replica handshake.
		if s.ReadOnly {
			switch cmd {
			case "GET", "GETB", "COUNT", "TTL", "KEYS", "SCAN", "STOP", "VOLINFO":
				// allowed
			default:
				respond("-ERROR: server is read-only")
				continue
			}
		}

		switch cmd {
		case "REPLICATE":
			if s.tokens.Enabled() && s.replicationToken == "" {
				respond("-ERROR: replication is disabled")
				return
			}
			if s.replicationToken != "" && (len(args) != 1 ||
				subtle.ConstantTimeCompare([]byte(args[0]), []byte(s.replicationToken)) != 1) {
				respond("-ERROR: replication authentication required")
				return
			}
			// Hand off to dedicated handler; does not return until conn closes.
			conn.SetReadDeadline(time.Time{})
			s.handleReplicate(conn, w, &wmu, replicationHeartbeatInterval)
			return
		case "SET":
			// SET key value [EX seconds]
			if len(args) < 2 {
				respond("-ERROR: SET requires key and value")
				continue
			}
			if len(args) >= 4 && strings.ToUpper(args[2]) == "EX" {
				secs, err := strconv.ParseInt(args[3], 10, 64)
				if err != nil || secs <= 0 {
					respond("-ERROR: EX requires a positive integer")
					continue
				}
				if err := session.SetEX(args[0], args[1], time.Duration(secs)*time.Second); err != nil {
					respond("-" + err.Error())
				} else {
					respond("+OK")
				}
			} else {
				if err := session.Set(args[0], args[1]); err != nil {
					respond("-" + err.Error())
				} else {
					respond("+OK")
				}
			}
		case "GET":
			if len(args) < 1 {
				respond("-ERROR: GET requires key")
				continue
			}
			if val, ok := session.Get(args[0]); ok {
				respond("+" + val)
			} else {
				respond("+nil")
			}
		case "GETB":
			if len(args) != 1 {
				respond("-ERROR: GETB requires one base64 key")
				continue
			}
			key, err := base64.StdEncoding.Strict().DecodeString(args[0])
			if err != nil || len(key) == 0 || len(key) > brisedb.MaxKeyBytes {
				respond("-ERROR: invalid GETB key")
				continue
			}
			if value, ok := session.Get(string(key)); ok {
				respond("+VALUE " + base64.StdEncoding.EncodeToString([]byte(value)))
			} else {
				respond("+MISSING")
			}
		case "DELETE":
			if len(args) < 1 {
				respond("-ERROR: DELETE requires key")
				continue
			}
			if err := session.Delete(args[0]); err != nil {
				respond("-" + err.Error())
			} else {
				respond("+OK")
			}
		case "COUNT":
			if len(args) < 1 {
				respond("-ERROR: COUNT requires value")
				continue
			}
			respond(fmt.Sprintf("+%d", session.Count(args[0])))
		case "TTL":
			if len(args) < 1 {
				respond("-ERROR: TTL requires key")
				continue
			}
			respond(fmt.Sprintf("+%d", session.TTL(args[0])))
		case "PERSIST":
			if len(args) < 1 {
				respond("-ERROR: PERSIST requires key")
				continue
			}
			removed, err := session.PersistWithError(args[0])
			if err != nil {
				respond("-" + err.Error())
			} else if removed {
				respond("+1")
			} else {
				respond("+0")
			}
		case "KEYS":
			if len(args) < 1 {
				respond("-ERROR: KEYS requires a pattern")
				continue
			}
			keys, err := session.Keys(args[0])
			if err != nil {
				respond("-" + err.Error())
				continue
			}
			if !safeTextLines(keys) {
				respond("-ERROR: keys cannot be represented as text lines")
				continue
			}
			respond(fmt.Sprintf("+%d", len(keys)))
			for _, k := range keys {
				respond("+" + k)
			}
		case "SCAN":
			// SCAN <cursor> COUNT <count>
			if len(args) < 1 {
				respond("-ERROR: SCAN requires a cursor")
				continue
			}
			cursor, err := strconv.Atoi(args[0])
			if err != nil || cursor < 0 {
				respond("-ERROR: cursor must be a non-negative integer")
				continue
			}
			count := 10
			if len(args) != 1 {
				if len(args) != 3 || !strings.EqualFold(args[1], "COUNT") {
					respond("-ERROR: expected SCAN cursor [COUNT count]")
					continue
				}
				count, err = strconv.Atoi(args[2])
				if err != nil || count < 1 || count > brisedb.MaxScanCount {
					respond(fmt.Sprintf("-ERROR: count must be between 1 and %d", brisedb.MaxScanCount))
					continue
				}
			}
			next, keys := session.Scan(cursor, count)
			if !safeTextLines(keys) {
				respond("-ERROR: keys cannot be represented as text lines")
				continue
			}
			respond(fmt.Sprintf("+%d %d", next, len(keys)))
			for _, k := range keys {
				respond("+" + k)
			}
		case "SUBSCRIBE":
			if len(args) < 1 {
				respond("-ERROR: SUBSCRIBE requires at least one channel")
				continue
			}
			for _, ch := range args {
				if !subChannels[ch] {
					ps.Subscribe(msgCh, ch)
					subChannels[ch] = true
				}
				respond(fmt.Sprintf("+SUBSCRIBE %s %d", ch, len(subChannels)))
			}
		case "UNSUBSCRIBE":
			channels := args
			if len(channels) == 0 {
				// unsubscribe from all
				for ch := range subChannels {
					channels = append(channels, ch)
				}
			}
			for _, ch := range channels {
				if subChannels[ch] {
					ps.Unsubscribe(msgCh, ch)
					delete(subChannels, ch)
				}
				respond(fmt.Sprintf("+UNSUBSCRIBE %s %d", ch, len(subChannels)))
			}
		case "PUBLISH":
			if len(args) < 2 {
				respond("-ERROR: PUBLISH requires channel and message")
				continue
			}
			respond(fmt.Sprintf("+%d", ps.Publish(args[0], args[1])))
		case "BEGIN":
			if err := session.TryBeginTransaction(); err != nil {
				respond("-" + err.Error())
			} else {
				respond("+OK")
			}
		case "COMMIT":
			if err := session.CommitTransaction(); err != nil {
				respond("-" + err.Error())
			} else {
				respond("+OK")
			}
		case "ROLLBACK", "END":
			if err := session.RollbackTransaction(); err != nil {
				respond("-" + err.Error())
			} else {
				respond("+OK")
			}
		case "COMPACT":
			if err := s.db.Compact(); err != nil {
				respond("-" + err.Error())
			} else {
				respond("+OK")
			}
		case "VOLINFO":
			// The middle field is reserved to preserve the legacy row shape.
			stats := s.db.VolumeStats()
			respond(fmt.Sprintf("+%d", len(stats)))
			for _, vi := range stats {
				respond(fmt.Sprintf("+%d - %d", vi.VolumeID, vi.Size))
			}
		case "STOP":
			respond("+OK")
			return
		default:
			respond("-ERROR: unknown command " + cmd)
		}
	}
}

func commandRole(cmd string) access.Role {
	switch cmd {
	case "GET", "GETB", "COUNT", "TTL", "KEYS", "SCAN", "SUBSCRIBE", "UNSUBSCRIBE":
		return access.Read
	case "SET", "DELETE", "PERSIST", "PUBLISH", "BEGIN", "COMMIT", "ROLLBACK", "END":
		return access.Write
	default:
		return access.Admin
	}
}

func (s *Server) reserveReplica() bool {
	limit := s.maxReplicaConnections
	if limit == 0 {
		limit = defaultMaxReplicaConnections
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.replicaConnections >= limit {
		return false
	}
	s.replicaConnections++
	return true
}

func (s *Server) releaseReplica() {
	s.mu.Lock()
	s.replicaConnections--
	s.mu.Unlock()
}

// handleReplicate streams WAL entries to a replica that sent REPLICATE.
// It first sends a snapshot of the current store, then streams live entries
// until the connection is closed.
func (s *Server) handleReplicate(conn net.Conn, w *bufio.Writer, wmu *sync.Mutex, heartbeatInterval time.Duration) {
	respond := func(msg string) error { return s.writeLine(conn, w, wmu, msg) }
	if !s.reserveReplica() {
		respond("-ERROR: replication connection limit reached")
		return
	}
	defer s.releaseReplica()

	rm := s.db.Replication()

	ch := make(chan []byte, 4096)
	snapshot, stale, err := s.db.BeginReplicationStreamWithByteLimit(ch, s.maxReplicaQueueBytes)
	defer rm.Unregister(ch)
	if err != nil {
		return
	}
	select {
	case <-stale:
		return
	default:
	}
	done := make(chan struct{})
	defer close(done)
	defer conn.Close()
	go func() {
		select {
		case <-stale:
			// Interrupt a blocked snapshot or live write immediately.
			conn.Close()
		case <-done:
		}
	}()

	connClosed := make(chan struct{})
	go func() {
		io.Copy(io.Discard, conn)
		close(connClosed)
	}()

sendSnapshot:
	for {
		select {
		case <-stale:
			return
		case <-connClosed:
			return
		default:
		}
		entry, err := snapshot.Next()
		switch {
		case err == io.EOF:
			break sendSnapshot
		case err != nil:
			return
		}
		if err := respond("+" + string(entry)); err != nil {
			return
		}
	}
	// Signal end of snapshot
	if err := respond("+READY"); err != nil {
		return
	}

	// Drain any entries that arrived during snapshot, then stream live ones.
	heartbeat := time.NewTicker(heartbeatInterval)
	defer heartbeat.Stop()
	for {
		select {
		case entry := <-ch:
			if err := respond("+" + string(entry)); err != nil {
				return
			}
			rm.Release(ch, len(entry))
		case <-heartbeat.C:
			if err := respond("!HEARTBEAT"); err != nil {
				return
			}
		case <-stale:
			return
		case <-connClosed:
			return
		}
	}
}
