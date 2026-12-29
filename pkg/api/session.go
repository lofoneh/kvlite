// pkg/api/session.go
package api

import (
	"errors"
	"io"
	"log"
	"net"
	"runtime/debug"
	"sync"

	"github.com/lofoneh/kvlite/internal/resp"
)

const (
	// flushSize is how many bytes of replies are collected before they are sent
	// even though more commands are waiting
	flushSize = 64 << 10

	// directSize is the largest reply written without involving send
	directSize = 32 << 10

	// maxPending is how many bytes of replies are kept for a client that sends
	// commands faster than it reads the replies
	maxPending = 256 << 20
)

// session is the state of one client connection
type session struct {
	id   int64
	conn net.Conn
	r    *resp.Reader
	w    resp.Writer // replies that haven't been flushed yet
	name string      // set with CLIENT SETNAME
	quit bool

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
	return c
}

// flushFirst reads from the connection, after sending all replies. The session
// reads through it, so replies to pipelined commands are sent together, but
// never held back while waiting for the client.
type flushFirst struct{ c *session }

func (f flushFirst) Read(p []byte) (int, error) {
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
		_, err := c.conn.Write(buf)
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

// finish sends all remaining replies and waits until they are written
func (c *session) finish() {
	_ = c.flush()
	c.mu.Lock()
	defer c.mu.Unlock()
	for c.sending {
		c.changed.Wait()
	}
}

// handleConnection processes commands from a single client
func (s *Server) handleConnection(conn net.Conn) {
	clientAddr := conn.RemoteAddr().String()
	defer func() {
		// A bug triggered by one client must not take down the others
		if r := recover(); r != nil {
			log.Printf("panic while serving %s: %v\n%s", clientAddr, r, debug.Stack())
		}
		conn.Close()
		s.untrackConn(conn)
	}()

	log.Printf("client connected: %s", clientAddr)
	c := newSession(s.lastID.Add(1), conn)
	err := s.serveCommands(c)
	c.finish()
	if err != nil && !s.isShuttingDown() {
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
			if err := c.flush(); err != nil {
				return err
			}
		}
	}
	return nil
}
