// examples/sessions.go
// Demonstrates session management patterns with kvlite

package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"time"

	"github.com/lofoneh/kvlite/pkg/client"
)

// Session represents a user session
type Session struct {
	ID        string    `json:"id"`
	UserID    int       `json:"user_id"`
	Username  string    `json:"username"`
	Role      string    `json:"role"`
	IPAddress string    `json:"ip_address"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

// SessionManager handles session operations
type SessionManager struct {
	client *client.Client
	ttl    int // Session TTL in seconds
}

// NewSessionManager creates a new session manager
func NewSessionManager(addr string, ttlSeconds int) (*SessionManager, error) {
	c, err := client.NewClient(addr)
	if err != nil {
		return nil, err
	}
	return &SessionManager{client: c, ttl: ttlSeconds}, nil
}

// Close closes the connection
func (sm *SessionManager) Close() {
	sm.client.Close()
}

// store saves a value for as long as a session lasts
func (sm *SessionManager) store(key, value string) error {
	_, err := sm.client.Do("SETEX", key, strconv.Itoa(sm.ttl), value)
	return err
}

// generateSessionID creates a secure random session ID
func generateSessionID() string {
	bytes := make([]byte, 32)
	rand.Read(bytes)
	return hex.EncodeToString(bytes)
}

// CreateSession creates a new session for a user
func (sm *SessionManager) CreateSession(userID int, username, role, ipAddress string) (*Session, error) {
	session := &Session{
		ID:        generateSessionID(),
		UserID:    userID,
		Username:  username,
		Role:      role,
		IPAddress: ipAddress,
		CreatedAt: time.Now(),
		ExpiresAt: time.Now().Add(time.Duration(sm.ttl) * time.Second),
	}

	// Serialize session data
	data, err := json.Marshal(session)
	if err != nil {
		return nil, err
	}

	// Store with TTL using SETEX
	if err := sm.store("session:"+session.ID, string(data)); err != nil {
		return nil, fmt.Errorf("failed to create session: %w", err)
	}

	// Also maintain user -> session mapping for single-session enforcement
	if err := sm.store(fmt.Sprintf("user:session:%d", userID), session.ID); err != nil {
		return nil, fmt.Errorf("failed to create session: %w", err)
	}
	return session, nil
}

// GetSession retrieves a session by ID
func (sm *SessionManager) GetSession(sessionID string) (*Session, error) {
	data, err := sm.client.Get("session:" + sessionID)
	if errors.Is(err, client.ErrNotFound) {
		return nil, fmt.Errorf("session not found")
	}
	if err != nil {
		return nil, err
	}
	var session Session
	if err := json.Unmarshal([]byte(data), &session); err != nil {
		return nil, err
	}

	return &session, nil
}

// RefreshSession extends the session TTL
func (sm *SessionManager) RefreshSession(sessionID string) error {
	reply, err := sm.client.Do("EXPIRE", "session:"+sessionID, strconv.Itoa(sm.ttl))
	if err != nil {
		return err
	}
	if reply == int64(0) {
		return fmt.Errorf("session not found")
	}
	return nil
}

// InvalidateSession destroys a session
func (sm *SessionManager) InvalidateSession(sessionID string) error {
	keys := []string{"session:" + sessionID}

	// Also remove the user -> session mapping
	if session, err := sm.GetSession(sessionID); err == nil {
		keys = append(keys, fmt.Sprintf("user:session:%d", session.UserID))
	}

	_, err := sm.client.Do("DEL", keys...)
	return err
}

// GetUserSession gets the current session for a user
func (sm *SessionManager) GetUserSession(userID int) (*Session, error) {
	sessionID, err := sm.client.Get(fmt.Sprintf("user:session:%d", userID))
	if errors.Is(err, client.ErrNotFound) {
		return nil, fmt.Errorf("no active session for user")
	}
	if err != nil {
		return nil, err
	}
	return sm.GetSession(sessionID)
}

// InvalidateAllUserSessions invalidates all sessions for a user
func (sm *SessionManager) InvalidateAllUserSessions(userID int) error {
	session, err := sm.GetUserSession(userID)
	if err != nil {
		return nil // No sessions to invalidate
	}

	return sm.InvalidateSession(session.ID)
}

func main() {
	fmt.Println("kvlite Session Management Demo")
	fmt.Println("==============================")

	// Connect to kvlite server
	sm, err := NewSessionManager("localhost:6380", 3600) // 1 hour TTL
	if err != nil {
		log.Fatal("Failed to connect:", err)
	}
	defer sm.Close()

	// Example 1: Create a session
	fmt.Println("\n1. Creating User Session")
	session, err := sm.CreateSession(
		1001,
		"alice",
		"admin",
		"192.168.1.100",
	)
	if err != nil {
		log.Printf("Failed to create session: %v", err)
		return
	}
	fmt.Printf("   Session created: %s\n", session.ID[:16]+"...")
	fmt.Printf("   User: %s (ID: %d)\n", session.Username, session.UserID)
	fmt.Printf("   Role: %s\n", session.Role)
	fmt.Printf("   Expires: %s\n", session.ExpiresAt.Format(time.RFC3339))

	// Example 2: Retrieve session
	fmt.Println("\n2. Retrieving Session")
	retrieved, err := sm.GetSession(session.ID)
	if err != nil {
		log.Printf("Failed to get session: %v", err)
	} else {
		fmt.Printf("   Retrieved session for: %s\n", retrieved.Username)
		fmt.Printf("   From IP: %s\n", retrieved.IPAddress)
	}

	// Example 3: Refresh session
	fmt.Println("\n3. Refreshing Session (extending TTL)")
	if err := sm.RefreshSession(session.ID); err != nil {
		log.Printf("Failed to refresh session: %v", err)
	} else {
		fmt.Println("   Session TTL extended")
	}

	// Example 4: Get user's current session
	fmt.Println("\n4. Getting User's Current Session")
	userSession, err := sm.GetUserSession(1001)
	if err != nil {
		log.Printf("Failed to get user session: %v", err)
	} else {
		fmt.Printf("   Active session for user 1001: %s\n", userSession.ID[:16]+"...")
	}

	// Example 5: Create second session (demonstrates single-session enforcement)
	fmt.Println("\n5. Creating Second Session (replaces first)")
	session2, _ := sm.CreateSession(1001, "alice", "admin", "192.168.1.101")
	fmt.Printf("   New session: %s\n", session2.ID[:16]+"...")
	fmt.Printf("   From new IP: %s\n", session2.IPAddress)

	// Example 6: Invalidate session
	fmt.Println("\n6. Invalidating Session (logout)")
	if err := sm.InvalidateSession(session2.ID); err != nil {
		log.Printf("Failed to invalidate: %v", err)
	} else {
		fmt.Println("   Session invalidated")
	}

	// Verify session is gone
	_, err = sm.GetSession(session2.ID)
	if err != nil {
		fmt.Println("   Confirmed: session no longer exists")
	}

	// Example 7: Session data structure
	fmt.Println("\n7. Session Data Structure")
	fmt.Println("   Key pattern: session:{session_id}")
	fmt.Println("   User mapping: user:session:{user_id} -> session_id")
	fmt.Println("   TTL: Auto-expires after configured duration")
	fmt.Println("   Data: JSON-serialized session object")

	fmt.Println("\nSession management demo complete!")
}
