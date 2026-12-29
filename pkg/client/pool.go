// Package client is a Go client for kvlite. It speaks the Redis protocol, so
// other Redis clients work with kvlite too.
package client

import (
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/lofoneh/kvlite/internal/resp"
)

var (
	ErrPoolClosed = errors.New("connection pool is closed")
	ErrTimeout    = errors.New("operation timeout")

	// ErrNotFound is returned by Get and Delete if the key doesn't exist
	ErrNotFound = errors.New("key not found")
)

// Error is an error reply from the server, such as "ERR syntax error"
type Error = resp.Error

// Connection is a connection to the server. Return it to its pool with Close.
type Connection struct {
	conn   net.Conn
	reader *resp.Reader
	buf    []byte // reused to encode commands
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

	return &Connection{conn: netConn, reader: resp.NewReader(netConn), pool: p}, nil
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

// maxRetainedBuffer limits the memory kept after sending a large command
const maxRetainedBuffer = 64 << 10

// Do runs a command and returns its reply:
//
//	status or value   string
//	integer           int64
//	missing value     nil
//	list              []any of these
//
// Arguments can contain any bytes. If the server replies with an error, Do
// returns it as an Error, and the connection can still be used.
func (c *Connection) Do(cmd string, args ...string) (any, error) {
	buf := resp.AppendCommand(c.buf[:0], cmd, args...)
	if cap(buf) <= maxRetainedBuffer {
		c.buf = buf
	}
	if _, err := c.conn.Write(buf); err != nil {
		c.close()
		return nil, err
	}

	reply, err := c.reader.ReadReply()
	if err != nil {
		c.close()
		return nil, err
	}
	if err, ok := reply.(Error); ok {
		return nil, err
	}
	return reply, nil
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

// Do runs any command. See Connection.Do for the types of replies.
func (c *Client) Do(cmd string, args ...string) (any, error) {
	conn, err := c.pool.Get()
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return conn.Do(cmd, args...)
}

// Set stores a value. Keys and values can contain any bytes.
func (c *Client) Set(key, value string) error {
	_, err := c.Do("SET", key, value)
	return err
}

// Get returns the value of a key, or ErrNotFound
func (c *Client) Get(key string) (string, error) {
	reply, err := c.Do("GET", key)
	if err != nil {
		return "", err
	}
	if reply == nil {
		return "", ErrNotFound
	}
	value, ok := reply.(string)
	if !ok {
		return "", unexpected("GET", reply)
	}
	return value, nil
}

// Delete removes a key. It returns ErrNotFound if the key doesn't exist.
func (c *Client) Delete(key string) error {
	reply, err := c.Do("DEL", key)
	if err != nil {
		return err
	}
	if reply == int64(0) {
		return ErrNotFound
	}
	return nil
}

// MSet stores multiple values
func (c *Client) MSet(pairs map[string]string) error {
	if len(pairs) == 0 {
		return nil
	}
	args := make([]string, 0, len(pairs)*2)
	for k, v := range pairs {
		args = append(args, k, v)
	}
	_, err := c.Do("MSET", args...)
	return err
}

// MGet returns the values of multiple keys. Keys that don't exist are not in
// the result.
func (c *Client) MGet(keys []string) (map[string]string, error) {
	found := make(map[string]string, len(keys))
	if len(keys) == 0 {
		return found, nil
	}
	reply, err := c.Do("MGET", keys...)
	if err != nil {
		return nil, err
	}
	values, ok := reply.([]any)
	if !ok || len(values) != len(keys) {
		return nil, unexpected("MGET", reply)
	}
	for i, v := range values {
		if value, ok := v.(string); ok {
			found[keys[i]] = value
		}
	}
	return found, nil
}

func unexpected(cmd string, reply any) error {
	return fmt.Errorf("unexpected reply to %s: %T", cmd, reply)
}

// Close closes the client and its connection pool
func (c *Client) Close() error {
	return c.pool.Close()
}

// Stats returns client statistics
func (c *Client) Stats() map[string]int {
	return c.pool.Stats()
}
