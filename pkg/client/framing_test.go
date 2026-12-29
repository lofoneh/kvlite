// pkg/client/framing_test.go
package client

import (
	"errors"
	"maps"
	"net"
	"reflect"
	"strings"
	"testing"
)

func newTestClient(t *testing.T) (*testServer, *Client) {
	t.Helper()
	ts := setupTestServer(t)
	c, err := NewClient(ts.addr)
	if err != nil {
		ts.close()
		t.Fatalf("NewClient: %v", err)
	}
	return ts, c
}

func TestClient_AnyKeyAndValueRoundTrips(t *testing.T) {
	ts, c := newTestClient(t)
	defer ts.close()
	defer c.Close()
	_ = c.Set("victim", "safe")

	pairs := map[string]string{
		"k":           "x\r\nCLEAR",
		"k\nCLEAR":    "line\nbreaks",
		"with spaces": "a   b ",
		"":            "",
		"quotes":      `"'\n`,
		"binary\xff":  "\x00\xff\xfe",
		"looks nil":   "(nil)",
		"looks bad":   "-ERR key not found",
		"large":       strings.Repeat("x", 5<<20),
	}
	for k, v := range pairs {
		if err := c.Set(k, v); err != nil {
			t.Errorf("Set(%q): %v", k, err)
		}
		if got, err := c.Get(k); err != nil || got != v {
			t.Errorf("Get(%q) = %.40q, %v; want %.40q", k, got, err, v)
		}
	}
	if err := c.MSet(pairs); err != nil {
		t.Errorf("MSet: %v", err)
	}
	keys := []string{"missing"}
	for k := range pairs {
		keys = append(keys, k)
	}
	if got, err := c.MGet(keys); err != nil || !maps.Equal(got, pairs) {
		t.Errorf("MGet returned %d values that differ from the %d stored (%v)", len(got), len(pairs), err)
	}
	if v, err := c.Get("victim"); err != nil || v != "safe" {
		t.Errorf("victim = %q, %v; an injected command ran", v, err)
	}
}

func TestClient_EmptyLists(t *testing.T) {
	ts, c := newTestClient(t)
	defer ts.close()
	defer c.Close()
	if got, err := c.MGet(nil); err != nil || len(got) != 0 {
		t.Errorf("MGet(nil) = %q, %v; want empty", got, err)
	}
	if err := c.MSet(nil); err != nil {
		t.Errorf("MSet(nil): %v", err)
	}
}

func TestClient_NotFound(t *testing.T) {
	ts, c := newTestClient(t)
	defer ts.close()
	defer c.Close()
	if _, err := c.Get("missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get: err = %v, want ErrNotFound", err)
	}
	if err := c.Delete("missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Delete: err = %v, want ErrNotFound", err)
	}
}

func TestClient_Do(t *testing.T) {
	ts, c := newTestClient(t)
	defer ts.close()
	defer c.Close()
	for _, tt := range []struct {
		args []string
		want any
	}{
		{[]string{"SET", "k", "v"}, "OK"},
		{[]string{"EXPIRE", "k", "60"}, int64(1)},
		{[]string{"MGET", "k", "missing"}, []any{"v", nil}},
		{[]string{"SCAN", "0"}, []any{"0", []any{"k"}}},
	} {
		if got, err := c.Do(tt.args[0], tt.args[1:]...); err != nil || !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%q = %#v, %v; want %#v", tt.args, got, err, tt.want)
		}
	}
}

func TestClient_ErrorReplyKeepsTheConnection(t *testing.T) {
	ts, c := newTestClient(t)
	defer ts.close()
	defer c.Close()

	var serverErr Error
	if _, err := c.Do("INCR"); !errors.As(err, &serverErr) || !strings.HasPrefix(string(serverErr), "ERR wrong number") {
		t.Errorf("err = %v, want an Error about the arguments", err)
	}
	if _, err := c.Do("PING"); err != nil {
		t.Errorf("PING after an error: %v", err)
	}
	if s := c.Stats(); s["active"] != 1 {
		t.Errorf("%d connections opened, want 1", s["active"])
	}
}

func TestPool_DoesNotReuseConnectionWithUnreadReply(t *testing.T) {
	ts, c := newTestClient(t)
	defer ts.close()
	defer c.Close()
	_ = c.Set("a", "1")

	conn, err := c.pool.Get()
	if err != nil {
		t.Fatal(err)
	}
	// Ask for two replies but read only one
	if _, err := conn.conn.Write([]byte("PING\r\nPING\r\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.reader.ReadReply(); err != nil {
		t.Fatal(err)
	}
	conn.Close()

	if v, err := c.Get("a"); err != nil || v != "1" {
		t.Errorf("Get after a partly read reply = %q, %v; want 1", v, err)
	}
}

func TestClient_ReplacesBrokenConnections(t *testing.T) {
	ln, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for i := 0; ; i++ {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			reply := "+PONG\r\n"
			if i == 0 {
				reply = "HTTP/1.1 400 Bad Request\r\n"
			}
			_, _ = conn.Read(make([]byte, 100))
			_, _ = conn.Write([]byte(reply))
			defer conn.Close()
		}
	}()

	c, err := NewClient(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Do("PING"); err == nil {
		t.Error("accepted a reply that isn't RESP")
	}
	if got, err := c.Do("PING"); err != nil || got != "PONG" {
		t.Errorf("second PING = %v, %v; want PONG on a new connection", got, err)
	}
}
