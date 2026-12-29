// pkg/api/api.go
package api

import (
	"fmt"
	"log"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lofoneh/kvlite/internal/config"
	"github.com/lofoneh/kvlite/internal/engine"
)

// Server handles TCP connections and command processing
type Server struct {
	engine       *engine.Engine
	listener     net.Listener
	listenerMu   sync.RWMutex // Protects listener field
	cfg          *config.Config
	started      time.Time
	activeConns  atomic.Int32
	lastID       atomic.Int64
	shutdownChan chan struct{}
	wg           sync.WaitGroup

	connMu  sync.Mutex // Protects conns and closing
	conns   map[net.Conn]struct{}
	closing bool
}

// shutdownWriteTimeout limits how long Shutdown waits for a client that has
// stopped reading its reply.
const shutdownWriteTimeout = 5 * time.Second

// NewServer creates a new Server instance
func NewServer(cfg *config.Config, eng *engine.Engine) *Server {
	return &Server{
		engine:       eng,
		cfg:          cfg,
		started:      time.Now(),
		shutdownChan: make(chan struct{}),
		conns:        make(map[net.Conn]struct{}),
	}
}

// Listen binds the configured address without serving it yet. Clients can
// connect, and Addr is accurate, as soon as it returns. Start calls it if it
// hasn't been called already.
func (s *Server) Listen() error {
	if err := s.cfg.Validate(); err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}

	s.listenerMu.Lock()
	defer s.listenerMu.Unlock()
	if s.listener != nil {
		return nil
	}
	ln, err := net.Listen("tcp", s.cfg.Address())
	if err != nil {
		return fmt.Errorf("failed to start server: %w", err)
	}
	s.listener = ln
	log.Printf("kvlite server listening on %s", ln.Addr())
	return nil
}

// Start accepts and serves connections until Shutdown is called
func (s *Server) Start() error {
	if err := s.Listen(); err != nil {
		return err
	}
	s.listenerMu.RLock()
	ln := s.listener
	s.listenerMu.RUnlock()

	for {
		select {
		case <-s.shutdownChan:
			return nil
		default:
		}

		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-s.shutdownChan:
				return nil
			default:
				log.Printf("error accepting connection: %v", err)
				continue
			}
		}

		// Check connection limit
		if s.cfg.MaxConnections > 0 {
			current := s.activeConns.Load()
			if current >= int32(s.cfg.MaxConnections) {
				log.Printf("connection limit reached, rejecting %s", conn.RemoteAddr())
				_, _ = conn.Write([]byte("-" + errTooManyConns + "\r\n"))
				conn.Close()
				continue
			}
		}

		if !s.trackConn(conn) {
			conn.Close() // Shutdown started after this connection was accepted
			continue
		}
		go s.handleConnection(conn)
	}
}

// trackConn registers a new connection, or returns false if the server is
// shutting down.
func (s *Server) trackConn(conn net.Conn) bool {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	if s.closing {
		return false
	}
	s.conns[conn] = struct{}{}
	s.wg.Add(1)
	s.activeConns.Add(1)
	return true
}

func (s *Server) untrackConn(conn net.Conn) {
	s.connMu.Lock()
	delete(s.conns, conn)
	s.connMu.Unlock()
	s.activeConns.Add(-1)
	s.wg.Done()
}

// Shutdown gracefully stops the server. Commands that are already running
// finish and send their replies; idle connections are closed.
func (s *Server) Shutdown() error {
	close(s.shutdownChan)
	s.listenerMu.RLock()
	ln := s.listener
	s.listenerMu.RUnlock()
	if ln != nil {
		ln.Close()
	}

	// Expiring the read deadline wakes handlers that are waiting for input
	// without interrupting ones that are busy with a command.
	s.connMu.Lock()
	s.closing = true
	for conn := range s.conns {
		_ = conn.SetReadDeadline(time.Now())
		_ = conn.SetWriteDeadline(time.Now().Add(shutdownWriteTimeout))
	}
	s.connMu.Unlock()

	s.wg.Wait()
	log.Println("server shutdown complete")
	return nil
}

// Addr returns the actual address the server is listening on.
// This is useful when using port 0 for OS-assigned random port.
func (s *Server) Addr() string {
	s.listenerMu.RLock()
	ln := s.listener
	s.listenerMu.RUnlock()
	if ln != nil {
		return ln.Addr().String()
	}
	return s.cfg.Address()
}

func (s *Server) isShuttingDown() bool {
	select {
	case <-s.shutdownChan:
		return true
	default:
		return false
	}
}
