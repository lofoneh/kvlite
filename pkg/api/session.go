// pkg/api/session.go
package api

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lofoneh/kvlite/internal/resp"
)

const (
	// flushSize is how many bytes of replies are collected before they are sent
	// even though more commands are waiting
	flushSize = 64 << 10

	// directSize is the largest reply written without involving send
	directSize = 32 << 10

	// sendSize is how many bytes are written at once in the background, so that
	// the idle timeout can tell a slow client from one that stopped reading
	sendSize = 1 << 20

	// handshakeTimeout limits how long a client can take to set up TLS
	handshakeTimeout = 10 * time.Second

	// Limits for commands until the client has sent the password
	loginMaxSize = 16 << 10
	loginMaxArgs = 10
)

// maxPending is how many bytes of replies are kept for a client that sends
// commands faster than it reads the replies. Only tests change it.
var maxPending = 256 << 20

// now is the time since the program started, in nanoseconds. Unlike the system
// time, it doesn't jump when the clock is adjusted.
func now() int64 { return int64(time.Since(programStart)) }

var programStart = time.Now()

// session is the state of one client connection
type session struct {
	id   int64
	conn net.Conn
	r    *resp.Reader
	w    resp.Writer // replies that haven't been flushed yet
	name string      // set with CLIENT SETNAME
	quit bool

	authenticated bool // change with setAuthenticated

	// When the session started to wait for the client, or last sent something
	// while waiting, as returned by now. 0 while it runs commands.
	waitingSince atomic.Int64

	unflushed int // number of commands answered in w

	// Replies handed over to send
	mu      sync.Mutex
	changed sync.Cond
	pending []byte
	sending bool // send is running
	sendErr error
}

func newSession(id int64, conn net.Conn) *session {
	c := &session{id: id, conn: conn}
	c.changed.L = &c.mu
	c.r = resp.NewReader(flushFirst{c})
	c.startWaiting()
	return c
}

// setAuthenticated records whether the client may run all commands. Until then
// it can't make the server read large amounts of data either.
func (c *session) setAuthenticated(yes bool) {
	c.authenticated = yes
	if yes {
		c.r.SetLimits(resp.MaxCommandSize, resp.MaxArgs)
	} else {
		c.r.SetLimits(loginMaxSize, loginMaxArgs)
	}
}

func (c *session) startWaiting() { c.waitingSince.Store(now()) }
func (c *session) stopWaiting()  { c.waitingSince.Store(0) }

// idleFor returns how long nothing has been sent or received
func (c *session) idleFor() time.Duration {
	since := c.waitingSince.Load()
	if since == 0 {
		return 0
	}
	return time.Duration(now() - since)
}

// flushFirst reads from the connection, after sending all replies. The session
// reads through it, so replies to pipelined commands are sent together, but
// never held back while waiting for the client.
type flushFirst struct{ c *session }

func (f flushFirst) Read(p []byte) (int, error) {
	f.c.startWaiting()
	defer f.c.stopWaiting()
	if err := f.c.flush(); err != nil {
		return 0, err
	}
	return f.c.conn.Read(p)
}

// flush sends the collected replies.
//
// Clients that pipeline often send all their commands before they read any
// reply. Once the network buffers are full, a server that waits for its
// replies to be read would never get to the remaining commands, and both sides
// would be stuck. So unless this is a small reply to a single command, it is
// sent in the background while the session continues.
func (c *session) flush() error {
	if c.w.Len() == 0 {
		return nil
	}
	single := c.unflushed == 1 && c.w.Len() <= directSize
	c.unflushed = 0
	defer c.w.Reset()

	c.mu.Lock()
	defer c.mu.Unlock()
	for c.sending && len(c.pending) >= maxPending {
		c.changed.Wait()
	}
	if c.sendErr != nil {
		return c.sendErr
	}
	if single && !c.sending {
		_, err := c.conn.Write(c.w.Bytes())
		return err
	}
	c.pending = append(c.pending, c.w.Bytes()...)
	if !c.sending {
		c.sending = true
		go c.send()
	}
	return nil
}

// send writes pending replies until there are none left
func (c *session) send() {
	c.mu.Lock()
	defer c.mu.Unlock()
	var buf []byte
	for len(c.pending) > 0 && c.sendErr == nil {
		buf, c.pending = c.pending, buf[:0]
		c.changed.Broadcast()

		c.mu.Unlock()
		err := c.writeAll(buf)
		c.mu.Lock()

		if err != nil {
			c.sendErr = err
			c.conn.Close() // wakes up the session if it's waiting for input
		}
	}
	c.pending = nil
	c.sending = false
	c.changed.Broadcast()
}

// writeAll writes buf in parts, and notes the progress for the idle timeout
func (c *session) writeAll(buf []byte) error {
	for part := range slices.Chunk(buf, sendSize) {
		if _, err := c.conn.Write(part); err != nil {
			return err
		}
		if since := c.waitingSince.Load(); since != 0 {
			c.waitingSince.CompareAndSwap(since, now())
		}
	}
	return nil
}

// finish sends all remaining replies and waits until they are written
func (c *session) finish() {
	c.startWaiting()
	_ = c.flush()
	c.mu.Lock()
	defer c.mu.Unlock()
	for c.sending {
		c.changed.Wait()
	}
}

// serve processes commands from a single client
func (s *Server) serve(c *session) {
	clientAddr := c.conn.RemoteAddr().String()
	defer func() {
		// A bug triggered by one client must not take down the others
		if r := recover(); r != nil {
			log.Printf("panic while serving %s: %v\n%s", clientAddr, r, debug.Stack())
		}
		c.conn.Close()
		s.untrack(c)
	}()

	if conn, ok := c.conn.(*tls.Conn); ok {
		ctx, cancel := context.WithTimeout(context.Background(), handshakeTimeout)
		err := conn.HandshakeContext(ctx)
		cancel()
		if err != nil {
			log.Printf("TLS handshake with %s failed: %v", clientAddr, err)
			return
		}
	}

	log.Printf("client connected: %s", clientAddr)
	err := s.serveCommands(c)
	c.finish()
	if err != nil && !errors.Is(err, net.ErrClosed) && !s.isShuttingDown() {
		log.Printf("closing connection to %s: %v", clientAddr, err)
	}
	log.Printf("client disconnected: %s", clientAddr)
}

// serveCommands runs commands until the client disconnects or QUITs
func (s *Server) serveCommands(c *session) error {
	for !c.quit {
		args, err := c.r.ReadCommand()
		if err == io.EOF {
			return nil
		}
		var perr resp.ProtocolError
		if errors.As(err, &perr) {
			c.unflushed++
			c.w.Error(resp.Error("ERR " + perr.Error()))
		}
		if err != nil {
			return err
		}

		if err := s.execute(c, args); err != nil {
			return err
		}
		c.unflushed++
		if c.w.Len() >= flushSize {
			c.startWaiting()
			err := c.flush()
			c.stopWaiting()
			if err != nil {
				return err
			}
		}
	}
	return nil
}
