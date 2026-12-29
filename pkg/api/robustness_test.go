// pkg/api/robustness_test.go
package api

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lofoneh/kvlite/internal/config"
	"github.com/lofoneh/kvlite/internal/resp"
)

func TestServer_SendsNothingBeforeTheFirstCommand(t *testing.T) {
	h := setupTestHelper(t)
	defer h.close()
	c := h.connect()
	defer c.Close()

	// A client would take a greeting for the reply to its first command
	c.send("ECHO first\r\n")
	if got := c.reply(); got != "first" {
		t.Errorf("first reply = %#v, want first", got)
	}
}

func TestServer_BinaryKeysAndValues(t *testing.T) {
	h := setupTestHelper(t)
	defer h.close()
	c := h.connect()
	defer c.Close()

	var all [256]byte
	for i := range all {
		all[i] = byte(i)
	}
	big := strings.Repeat("0123456789\r\n", 1<<19) // 6 MB
	for key, value := range map[string]string{string(all[:]): "v", "bytes": string(all[:]), "": "empty key", "big": big} {
		c.send(string(resp.AppendCommand(nil, "SET", key, value)))
		if got := c.reply(); got != "OK" {
			t.Fatalf("SET %q = %#v", key, got)
		}
		c.send(string(resp.AppendCommand(nil, "GET", key)))
		if got := c.reply(); got != value {
			t.Errorf("GET %q returned a different value", key)
		}
	}
}

func TestServer_ReplyIsNotHeldBackByAPartialCommand(t *testing.T) {
	h := setupTestHelper(t)
	defer h.close()
	c := h.connect()
	defer c.Close()

	c.send("PING\r\n*2\r\n$4\r\nEC")
	if got := c.reply(); got != "PONG" {
		t.Errorf("PING = %#v, want PONG", got)
	}
	c.send("HO\r\n$2\r\nhi\r\n")
	if got := c.reply(); got != "hi" {
		t.Errorf("ECHO = %#v, want hi", got)
	}
}

// Clients commonly send a whole pipeline before they read the first reply
func TestServer_LargePipelineDoesNotDeadlock(t *testing.T) {
	h := setupTestHelper(t)
	defer h.close()
	c := h.connect()
	defer c.Close()
	value := strings.Repeat("v", 500)
	c.do("SET value " + value)
	_ = c.SetDeadline(time.Now().Add(2 * time.Minute)) // slow with the race detector on a busy machine

	// 6 MB of commands and 100 MB of replies, far more than fits in the
	// network buffers.
	const commands = 200_000
	var pipeline []byte
	for i := range commands {
		if i%1000 == 0 {
			pipeline = resp.AppendCommand(pipeline, "ECHO", fmt.Sprint(i))
		} else {
			pipeline = resp.AppendCommand(pipeline, "GET", "value")
		}
	}
	// In chunks, because Windows buffers a single write of any size
	for chunk := range slices.Chunk(pipeline, 16<<10) {
		if _, err := c.Write(chunk); err != nil {
			t.Fatalf("sending the pipeline: %v", err)
		}
	}
	for i := range commands {
		want := value
		if i%1000 == 0 {
			want = fmt.Sprint(i)
		}
		if got := c.reply(); got != want {
			t.Fatalf("reply %d = %.40v, want %.40v", i, got, want)
		}
	}
}

func TestServer_RepliesStayInOrderWhileEarlierOnesAreBeingSent(t *testing.T) {
	h := setupTestHelper(t)
	defer h.close()
	c := h.connect()
	defer c.Close()
	value := strings.Repeat("v", 10_000)
	c.do("SET value " + value)

	const commands = 3000 // 30 MB of replies
	c.send(strings.Repeat("GET value\r\n", commands))
	for i := range 3 {
		time.Sleep(50 * time.Millisecond) // so that each arrives on its own
		c.send(fmt.Sprintf("ECHO %d\r\n", i))
	}
	for i := range commands {
		if got := c.reply(); got != value {
			t.Fatalf("reply %d = %.40v, want the value", i, got)
		}
	}
	for i := range 3 {
		if got := c.reply(); got != fmt.Sprint(i) {
			t.Errorf("ECHO %d = %.40v", i, got)
		}
	}
}

func TestServer_QuitSendsAllReplies(t *testing.T) {
	h := setupTestHelper(t)
	defer h.close()
	for _, commands := range []int{0, 1, 50_000} {
		c := h.connect()
		c.send(strings.Repeat("PING\r\n", commands) + "QUIT\r\n")
		for range commands {
			if got := c.reply(); got != "PONG" {
				t.Fatalf("PING = %#v", got)
			}
		}
		if got := c.reply(); got != "OK" {
			t.Errorf("QUIT = %#v, want OK", got)
		}
		c.expectClosed()
		c.Close()
	}
}

// `echo PING | nc` closes its side for writing right after the command
func TestServer_AnswersAfterClientStopsSending(t *testing.T) {
	h := setupTestHelper(t)
	defer h.close()
	c := h.connect()
	defer c.Close()
	c.send("PING\r\n")
	_ = c.Conn.(interface{ CloseWrite() error }).CloseWrite()
	if got := c.reply(); got != "PONG" {
		t.Errorf("PING = %#v, want PONG", got)
	}
	c.expectClosed()
}

func TestServer_ProtocolErrorClosesTheConnection(t *testing.T) {
	h := setupTestHelper(t)
	defer h.close()
	c := h.connect()
	defer c.Close()

	c.send("PING\r\n*1\r\n$x\r\nCLEAR\r\n")
	if got := c.reply(); got != "PONG" {
		t.Errorf("PING = %#v, want PONG", got)
	}
	if got := c.reply(); got != resp.Error("ERR Protocol error: invalid bulk length") {
		t.Errorf("got %#v, want a protocol error", got)
	}
	c.expectClosed()
}

// A web page can send such a request to a server on the visitor's machine
func TestServer_RefusesHTTPRequests(t *testing.T) {
	h := setupTestHelper(t)
	defer h.close()
	c := h.connect()
	defer c.Close()
	c.do("SET k v")

	for _, request := range []string{"POST / HTTP/1.1\r\nHost: localhost\r\n\r\nCLEAR\r\n",
		"GET / HTTP/1.1\r\nHost: localhost\r\n\r\nCLEAR\r\n"} {
		attacker := h.connect()
		attacker.send(request)
		_, _ = io.Copy(io.Discard, attacker) // until the server closes it
		attacker.Close()
	}
	if got := c.do("GET k"); got != "v" {
		t.Errorf("k = %#v; a command in an HTTP body was run", got)
	}
}

func TestServer_ConnectionLimit(t *testing.T) {
	h := setupWithConfig(t, &config.Config{Host: "localhost", MaxConnections: 2}, false)
	defer h.close()
	first, second := h.connect(), h.connect()
	defer second.Close()
	first.do("PING")
	second.do("PING")

	third := h.connect()
	defer third.Close()
	if got := third.reply(); got != errTooManyConns {
		t.Errorf("third connection: %#v, want %q", got, errTooManyConns)
	}
	third.expectClosed()

	// A slot becomes free again
	first.do("QUIT")
	first.Close()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		c := h.connect()
		c.send("PING\r\n")
		got, _ := c.r.ReadReply()
		c.Close()
		if got == "PONG" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("still refused after a client left: %#v", got)
		}
	}
}

func TestServer_ShutdownDoesNotWaitForIdleClients(t *testing.T) {
	h := setupTestHelper(t)
	c := h.connect()
	defer c.Close()
	c.do("PING")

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

func TestServer_ShutdownDoesNotWaitForeverForUnreadReplies(t *testing.T) {
	h := setupTestHelper(t)
	c := h.connect()
	defer c.Close()
	c.do("SET big " + strings.Repeat("x", 10_000))
	c.send(strings.Repeat("GET big\r\n", 5000)) // and never read the 50 MB of replies
	time.Sleep(200 * time.Millisecond)

	done := make(chan struct{})
	go func() {
		h.close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(shutdownWriteTimeout + 5*time.Second):
		t.Fatal("shutdown is still waiting for a client that doesn't read")
	}
}

func TestServer_PanicInOneConnectionDoesNotStopTheServer(t *testing.T) {
	// A nil engine makes GET panic while PING still works.
	server := NewServer(&config.Config{Host: "localhost", Port: 0}, nil)
	serve(t, server)
	h := &testHelper{server: server, addr: server.Addr(), t: t}
	defer func() { _ = server.Shutdown() }()

	c := h.connect()
	defer c.Close()
	c.send("GET k\r\n")
	c.expectClosed()

	other := h.connect()
	defer other.Close()
	if got := other.do("PING"); got != "PONG" {
		t.Errorf("PING on a new connection = %#v, want PONG", got)
	}
}
