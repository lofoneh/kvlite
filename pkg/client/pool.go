// Package client is a Go client for kvlite. It speaks the Redis protocol, so
// other Redis clients work with kvlite too.
package client

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"time"

	"github.com/lofoneh/kvlite/internal/resp"
)

var (
	ErrPoolClosed = errors.New("connection pool is closed")

	// ErrTimeout is returned if a command takes longer than PoolOptions.Timeout.
	// The server may still have run it.
	ErrTimeout = errors.New("operation timeout")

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

	returnedAt time.Time // when it became idle
	closed     bool
}

// Pool manages a pool of connections to kvlite
type Pool struct {
	opts PoolOptions

	mu     sync.Mutex
	conns  chan *Connection
	active int
	closed bool
}

// PoolOptions configures the connection pool
type PoolOptions struct {
	Addr        string        // Server address (host:port)
	MaxIdle     int           // Max idle connections
	MaxActive   int           // Max active connections (0 = unlimited)
	IdleTimeout time.Duration // Idle connections older than this are replaced (default: 5 minutes)

	Password string        // Password of the server, if it has one
	TLS      *tls.Config   // Connect with TLS; use &tls.Config{} for the defaults
	Timeout  time.Duration // How long a command may take before it fails with ErrTimeout (0 = no limit)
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

	return &Pool{opts: opts, conns: make(chan *Connection, opts.MaxIdle)}, nil
}

// Get retrieves a connection from the pool.
//
// Connections are checked and opened without holding p.mu, so that this doesn't
// hold up other callers. They count as active in the meantime, so concurrent
// calls still respect MaxActive.
func (p *Pool) Get() (*Connection, error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, ErrPoolClosed
	}
	var idle *Connection
	select {
	case idle = <-p.conns:
	default:
		if p.opts.MaxActive > 0 && p.active >= p.opts.MaxActive {
			p.mu.Unlock()
			return nil, errors.New("connection pool exhausted")
		}
		p.active++
	}
	p.mu.Unlock()

	if idle != nil {
		if idle.usable() {
			return idle, nil
		}
		idle.close() // the new connection takes its place
	}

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
	if conn.closed { // after an error
		p.active--
		return
	}

	// Try to return to pool
	conn.returnedAt = time.Now()
	select {
	case p.conns <- conn:
		// Successfully returned to pool
	default:
		// Pool is full, close connection
		conn.close()
		p.active--
	}
}

// connectTimeout limits how long it takes to connect, set up TLS and log in
const connectTimeout = 5 * time.Second

// dial creates a new connection and logs in
func (p *Pool) dial() (*Connection, error) {
	deadline := time.Now().Add(connectTimeout)
	dialer := &net.Dialer{Deadline: deadline}
	var netConn net.Conn
	var err error
	if p.opts.TLS != nil {
		netConn, err = tls.DialWithDialer(dialer, "tcp", p.opts.Addr, p.opts.TLS)
	} else {
		netConn, err = dialer.Dial("tcp", p.opts.Addr)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to connect: %w", err)
	}

	conn := &Connection{conn: netConn, reader: resp.NewReader(netConn), pool: p}
	if p.opts.Password != "" {
		if _, err := conn.do(deadline, "AUTH", p.opts.Password); err != nil {
			conn.close()
			return nil, fmt.Errorf("failed to log in: %w", err)
		}
	}
	return conn, nil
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
	var deadline time.Time // none
	if c.pool.opts.Timeout > 0 {
		deadline = time.Now().Add(c.pool.opts.Timeout)
	}
	return c.do(deadline, cmd, args...)
}

func (c *Connection) do(deadline time.Time, cmd string, args ...string) (any, error) {
	_ = c.conn.SetDeadline(deadline)
	buf := resp.AppendCommand(c.buf[:0], cmd, args...)
	if cap(buf) <= maxRetainedBuffer {
		c.buf = buf
	}
	if _, err := c.conn.Write(buf); err != nil {
		return nil, c.broken(err)
	}

	reply, err := c.reader.ReadReply()
	if err != nil {
		return nil, c.broken(err)
	}
	if err, ok := reply.(Error); ok {
		return nil, err
	}
	return reply, nil
}

// broken closes the connection after an error, because a reply that arrives
// later would be taken for the reply to the next command.
func (c *Connection) broken(err error) error {
	c.close()
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return ErrTimeout
	}
	return err
}

// Close returns the connection to the pool
func (c *Connection) Close() {
	c.pool.Put(c)
}

// close actually closes the underlying connection
func (c *Connection) close() {
	c.closed = true
	c.conn.Close()
}

const (
	// checkAfter is how long a connection has to be idle before it is checked.
	// Busy connections skip the check, which takes about as long as checkTime.
	checkAfter = time.Second
	checkTime  = time.Millisecond
)

// usable reports whether an idle connection can be used again. The server may
// have closed it in the meantime.
func (c *Connection) usable() bool {
	idle := time.Since(c.returnedAt)
	if idle >= c.pool.opts.IdleTimeout {
		return false
	}
	// Leftovers of an earlier reply would be returned to the next command
	if c.reader.Buffered() > 0 {
		return false
	}
	if idle < checkAfter {
		return true
	}
	// There is nothing to read, so anything but a timeout means that it's
	// closed. The deadline can't be right now, or Read wouldn't even try.
	_ = c.conn.SetReadDeadline(time.Now().Add(checkTime))
	_, err := c.conn.Read(make([]byte, 1))
	return errors.Is(err, os.ErrDeadlineExceeded)
}

// Client provides a high-level API using the connection pool
type Client struct {
	pool *Pool
}

// NewClient creates a new kvlite client
func NewClient(addr string) (*Client, error) {
	return NewClientWithOptions(PoolOptions{Addr: addr})
}

// NewClientWithOptions creates a client for a server that needs a password or
// TLS, or with different limits. Unlike a Pool, it keeps up to 10 idle
// connections and opens up to 50 by default. A negative MaxActive means
// unlimited.
func NewClientWithOptions(opts PoolOptions) (*Client, error) {
	if opts.MaxIdle == 0 {
		opts.MaxIdle = 10
	}
	if opts.MaxActive == 0 {
		opts.MaxActive = 50
	}
	pool, err := NewPool(opts)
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
