// pkg/api/robustness_test.go
package api

import (
	"bufio"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/lofoneh/kvlite/internal/config"
)

func TestServer_SCAN_OutOfRangeArgumentsDoNotCrash(t *testing.T) {
	h := setupTestHelper(t)
	defer h.close()
	h.sendCommand("MSET a 1 b 2 c 3")

	if got := h.sendCommand("SCAN -1"); got != "-ERR invalid cursor" {
		t.Errorf("SCAN -1 = %q, want -ERR invalid cursor", got)
	}
	if got := h.sendCommand("SCAN 1 COUNT 9223372036854775807"); got != "0" {
		t.Errorf("SCAN with huge COUNT: next cursor = %q, want 0", got)
	}
	if got := h.sendCommand("PING"); got != "+PONG" {
		t.Errorf("PING after SCAN = %q, want +PONG", got)
	}
}

func TestServer_RejectsTTLThatWouldOverflow(t *testing.T) {
	h := setupTestHelper(t)
	defer h.close()
	h.sendCommand("SET k v")

	for _, cmd := range []string{"SETEX k 9223372036854775807 new", "EXPIRE k 9300000000"} {
		if got := h.sendCommand(cmd); got != "-ERR invalid TTL" {
			t.Errorf("%s = %q, want -ERR invalid TTL", cmd, got)
		}
	}
	if got := h.sendCommand("GET k"); got != "v" {
		t.Errorf("GET k = %q, want the original value", got)
	}
}

func TestServer_ShutdownDoesNotWaitForIdleClients(t *testing.T) {
	h := setupTestHelper(t)

	conn, err := net.Dial("tcp", h.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := bufio.NewReader(conn).ReadString('\n'); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		h.close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown is still waiting for an idle client after 3s")
	}
}

func TestServer_PanicInOneConnectionDoesNotStopTheServer(t *testing.T) {
	// A nil engine makes GET panic while PING still works.
	server := NewServer(&config.Config{Host: "localhost", Port: 0}, nil)
	serve(t, server)
	h := &testHelper{server: server, addr: server.Addr(), t: t}
	defer func() { _ = server.Shutdown() }()

	conn, err := net.Dial("tcp", h.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	reader := bufio.NewReader(conn)
	_, _ = reader.ReadString('\n')
	_, _ = conn.Write([]byte("GET k\n"))
	if got, err := reader.ReadString('\n'); err == nil && !strings.HasPrefix(got, "-ERR") {
		t.Errorf("panicking command replied %q", got)
	}

	if got := h.sendCommand("PING"); got != "+PONG" {
		t.Errorf("PING on a new connection = %q, want +PONG", got)
	}
}
