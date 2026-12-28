// pkg/client/pool.go
package client

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"
	"unicode"
)

var (
	ErrPoolClosed = errors.New("connection pool is closed")
	ErrTimeout    = errors.New("operation timeout")

	// ErrInvalidArgument is returned, before anything is sent, for arguments
	// the line-based protocol can't represent. Sending them would make the
	// server run a different command than the one asked for.
	ErrInvalidArgument = errors.New("invalid argument")
)

// checkWord returns an error unless s would reach the server as exactly one
// argument, which keys and MSET values must.
func checkWord(what, s string) error {
	if s == "" {
		return fmt.Errorf("%w: %s is empty", ErrInvalidArgument, what)
	}
	if strings.IndexFunc(s, unicode.IsSpace) >= 0 {
		return fmt.Errorf("%w: %s %q contains whitespace", ErrInvalidArgument, what, s)
	}
	return nil
}

// Connection wraps a net.Conn with read/write helpers
type Connection struct {
	conn   net.Conn
	reader *bufio.Reader
	writer *bufio.Writer
	pool   *Pool
}

// Pool manages a pool of connections to kvlite
type Pool struct {
	mu          sync.Mutex
	addr        string
	maxIdle     int
	maxActive   int
	idleTimeout time.Duration
	conns       chan *Connection
	active      int
	closed      bool
}

// PoolOptions configures the connection pool
type PoolOptions struct {
	Addr        string        // Server address (host:port)
	MaxIdle     int           // Max idle connections
	MaxActive   int           // Max active connections (0 = unlimited)
	IdleTimeout time.Duration // Idle connection timeout
}

// NewPool creates a new connection pool
func NewPool(opts PoolOptions) (*Pool, error) {
	if opts.Addr == "" {
		return nil, errors.New("addr is required")
	}

	if opts.MaxIdle <= 0 {
		opts.MaxIdle = 5
	}

	if opts.IdleTimeout == 0 {
		opts.IdleTimeout = 5 * time.Minute
	}

	return &Pool{
		addr:        opts.Addr,
		maxIdle:     opts.MaxIdle,
		maxActive:   opts.MaxActive,
		idleTimeout: opts.IdleTimeout,
		conns:       make(chan *Connection, opts.MaxIdle),
		active:      0,
		closed:      false,
	}, nil
}

// Get retrieves a connection from the pool.
//
// dial() is invoked without holding p.mu so a slow TCP connect doesn't block
// every other Get/Put/Stats caller. The active-count slot is reserved before
// releasing the mutex (and refunded on dial failure) so concurrent dialers
// still respect maxActive.
func (p *Pool) Get() (*Connection, error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, ErrPoolClosed
	}

	// Try to get an idle connection
	select {
	case conn := <-p.conns:
		if conn.isAlive() {
			p.mu.Unlock()
			return conn, nil
		}
		conn.close()
		p.active--
	default:
	}

	if p.maxActive > 0 && p.active >= p.maxActive {
		p.mu.Unlock()
		return nil, errors.New("connection pool exhausted")
	}
	p.active++ // reserve the slot before releasing the lock
	p.mu.Unlock()

	conn, err := p.dial()
	if err != nil {
		p.mu.Lock()
		p.active--
		p.mu.Unlock()
		return nil, err
	}
	return conn, nil
}

// Put returns a connection to the pool
func (p *Pool) Put(conn *Connection) {
	if conn == nil {
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.closed {
		conn.close()
		return
	}

	// Try to return to pool
	select {
	case p.conns <- conn:
		// Successfully returned to pool
	default:
		// Pool is full, close connection
		conn.close()
		p.active--
	}
}

// dial creates a new connection
func (p *Pool) dial() (*Connection, error) {
	netConn, err := net.DialTimeout("tcp", p.addr, 5*time.Second)
	if err != nil {
		return nil, fmt.Errorf("failed to connect: %w", err)
	}

	reader := bufio.NewReader(netConn)
	writer := bufio.NewWriter(netConn)

	// Read welcome message
	if _, err := reader.ReadString('\n'); err != nil {
		netConn.Close()
		return nil, fmt.Errorf("failed to read welcome: %w", err)
	}

	return &Connection{
		conn:   netConn,
		reader: reader,
		writer: writer,
		pool:   p,
	}, nil
}

// Close closes all connections in the pool
func (p *Pool) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.closed {
		return nil
	}

	p.closed = true
	close(p.conns)

	// Close all idle connections
	for conn := range p.conns {
		conn.close()
	}

	return nil
}

// Stats returns pool statistics
func (p *Pool) Stats() map[string]int {
	p.mu.Lock()
	defer p.mu.Unlock()

	return map[string]int{
		"active": p.active,
		"idle":   len(p.conns),
	}
}

// Connection methods

// Do executes a command and returns the first line of the response.
//
// Commands with multi-line replies (KEYS, SCAN, MGET, HOTKEYS, ANOMALIES,
// HEALTH) leave the other lines unread. The pool won't reuse a connection in
// that state, but don't send further commands on it yourself.
func (c *Connection) Do(cmd string, args ...string) (string, error) {
	lines, err := c.do(1, cmd, args...)
	if err != nil {
		return "", err
	}
	return lines[0], nil
}

// do executes a command whose reply is exactly n lines long
func (c *Connection) do(n int, cmd string, args ...string) ([]string, error) {
	// Build command
	fullCmd := cmd
	if len(args) > 0 {
		fullCmd += " " + strings.Join(args, " ")
	}
	if strings.ContainsAny(fullCmd, "\r\n") {
		return nil, fmt.Errorf("%w: %s arguments can't contain line breaks", ErrInvalidArgument, cmd)
	}

	// Send command
	if _, err := c.writer.WriteString(fullCmd + "\n"); err != nil {
		c.close()
		return nil, err
	}

	if err := c.writer.Flush(); err != nil {
		c.close()
		return nil, err
	}

	// Read response
	lines := make([]string, n)
	for i := range lines {
		line, err := c.reader.ReadString('\n')
		if err != nil {
			c.close()
			return nil, err
		}
		lines[i] = strings.TrimSpace(line)
	}

	return lines, nil
}

// Close returns the connection to the pool
func (c *Connection) Close() {
	c.pool.Put(c)
}

// close actually closes the underlying connection
func (c *Connection) close() {
	if c.conn != nil {
		c.conn.Close()
	}
}

// isAlive returns true if the connection still appears usable.
// Uses an immediate-deadline read so no 100ms (or any) wait is incurred on
// healthy idle connections: a timeout error means "no data buffered, alive";
// EOF/RST or unexpected bytes mean dead.
func (c *Connection) isAlive() bool {
	if c.conn == nil {
		return false
	}

	// Leftovers of an earlier reply would be returned to the next command
	if c.reader.Buffered() > 0 {
		return false
	}

	_ = c.conn.SetReadDeadline(time.Now())
	defer func() { _ = c.conn.SetReadDeadline(time.Time{}) }()

	buf := make([]byte, 1)
	_, err := c.conn.Read(buf)

	if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
		return true
	}
	return false
}

// Client provides a high-level API using the connection pool
type Client struct {
	pool *Pool
}

// NewClient creates a new kvlite client
func NewClient(addr string) (*Client, error) {
	pool, err := NewPool(PoolOptions{
		Addr:      addr,
		MaxIdle:   10,
		MaxActive: 50,
	})
	if err != nil {
		return nil, err
	}

	return &Client{pool: pool}, nil
}

// Set stores a key-value pair.
// The value can't contain line breaks, and runs of spaces in it are collapsed.
func (c *Client) Set(key, value string) error {
	if err := checkWord("key", key); err != nil {
		return err
	}

	conn, err := c.pool.Get()
	if err != nil {
		return err
	}
	defer conn.Close()

	response, err := conn.Do("SET", key, value)
	if err != nil {
		return err
	}

	if response != "+OK" {
		return fmt.Errorf("SET failed: %s", response)
	}

	return nil
}

// Get retrieves a value by key
func (c *Client) Get(key string) (string, error) {
	if err := checkWord("key", key); err != nil {
		return "", err
	}

	conn, err := c.pool.Get()
	if err != nil {
		return "", err
	}
	defer conn.Close()

	response, err := conn.Do("GET", key)
	if err != nil {
		return "", err
	}

	if strings.HasPrefix(response, "-ERR") {
		return "", errors.New(response)
	}

	return response, nil
}

// Delete removes a key
func (c *Client) Delete(key string) error {
	if err := checkWord("key", key); err != nil {
		return err
	}

	conn, err := c.pool.Get()
	if err != nil {
		return err
	}
	defer conn.Close()

	response, err := conn.Do("DELETE", key)
	if err != nil {
		return err
	}

	if strings.HasPrefix(response, "-ERR") {
		return errors.New(response)
	}

	return nil
}

// MSet sets multiple key-value pairs.
// Unlike with Set, values can't contain spaces: MSET separates its arguments
// with them.
func (c *Client) MSet(pairs map[string]string) error {
	args := make([]string, 0, len(pairs)*2)
	for k, v := range pairs {
		if err := checkWord("key", k); err != nil {
			return err
		}
		if err := checkWord("value", v); err != nil {
			return err
		}
		args = append(args, k, v)
	}

	conn, err := c.pool.Get()
	if err != nil {
		return err
	}
	defer conn.Close()

	response, err := conn.Do("MSET", args...)
	if err != nil {
		return err
	}

	if response != "+OK" {
		return fmt.Errorf("MSET failed: %s", response)
	}

	return nil
}

// MGet retrieves multiple values, in the same order as keys.
// Missing keys are returned as "(nil)".
func (c *Client) MGet(keys []string) ([]string, error) {
	if len(keys) == 0 {
		return []string{}, nil
	}
	for _, key := range keys {
		if err := checkWord("key", key); err != nil {
			return nil, err
		}
	}

	conn, err := c.pool.Get()
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	// The server replies with one line per key
	return conn.do(len(keys), "MGET", keys...)
}

// Close closes the client and its connection pool
func (c *Client) Close() error {
	return c.pool.Close()
}

// Stats returns client statistics
func (c *Client) Stats() map[string]int {
	return c.pool.Stats()
}
