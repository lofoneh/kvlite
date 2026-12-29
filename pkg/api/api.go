// pkg/api/api.go
package api

import (
	"crypto/tls"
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
	conns   map[*session]struct{}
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
		conns:        make(map[*session]struct{}),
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
	var tlsConfig *tls.Config
	if s.cfg.TLSCert != "" {
		cert, err := tls.LoadX509KeyPair(s.cfg.TLSCert, s.cfg.TLSKey)
		if err != nil {
			return fmt.Errorf("failed to load the TLS certificate: %w", err)
		}
		tlsConfig = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	}

	ln, err := net.Listen("tcp", s.cfg.Address())
	if err != nil {
		return fmt.Errorf("failed to start server: %w", err)
	}
	addr, _ := ln.Addr().(*net.TCPAddr)
	if s.cfg.Password == "" && addr != nil && !addr.IP.IsLoopback() {
		log.Printf("WARNING: no password is set. Anyone who can reach %s can read and change all data.", addr)
	}
	if tlsConfig != nil {
		ln = tls.NewListener(ln, tlsConfig)
	}
	s.listener = ln
	log.Printf("kvlite server listening on %s (TLS: %v)", ln.Addr(), tlsConfig != nil)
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

	if s.cfg.IdleTimeout > 0 {
		go s.closeIdleConnections()
	}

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
				// Usually too many open files, which takes a moment to change
				log.Printf("error accepting connection: %v", err)
				time.Sleep(100 * time.Millisecond)
				continue
			}
		}

		// Connections are only added here, so the limit can't be exceeded
		if s.cfg.MaxConnections > 0 && int(s.activeConns.Load()) >= s.cfg.MaxConnections {
			log.Printf("connection limit reached, rejecting %s", conn.RemoteAddr())
			if s.cfg.TLSCert == "" { // a TLS handshake would hold up other clients
				_, _ = conn.Write([]byte("-" + errTooManyConns + "\r\n"))
			}
			go conn.Close()
			continue
		}

		c := newSession(s.lastID.Add(1), conn)
		c.setAuthenticated(s.cfg.Password == "")
		if !s.track(c) {
			conn.Close() // Shutdown started after this connection was accepted
			continue
		}
		go s.serve(c)
	}
}

// closeIdleConnections disconnects clients that have neither sent nor accepted
// any data for the idle timeout.
func (s *Server) closeIdleConnections() {
	ticker := time.NewTicker(max(s.cfg.IdleTimeout/4, time.Millisecond))
	defer ticker.Stop()
	for {
		select {
		case <-s.shutdownChan:
			return
		case <-ticker.C:
		}
		s.connMu.Lock()
		for c := range s.conns {
			if c.idleFor() > s.cfg.IdleTimeout {
				log.Printf("closing idle connection: %s", c.conn.RemoteAddr())
				go c.conn.Close() // TLS may wait to send a last message
			}
		}
		s.connMu.Unlock()
	}
}

// track registers a new connection, or returns false if the server is shutting
// down.
func (s *Server) track(c *session) bool {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	if s.closing {
		return false
	}
	s.conns[c] = struct{}{}
	s.wg.Add(1)
	s.activeConns.Add(1)
	return true
}

func (s *Server) untrack(c *session) {
	s.connMu.Lock()
	delete(s.conns, c)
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
	for c := range s.conns {
		_ = c.conn.SetReadDeadline(time.Now())
		_ = c.conn.SetWriteDeadline(time.Now().Add(shutdownWriteTimeout))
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
