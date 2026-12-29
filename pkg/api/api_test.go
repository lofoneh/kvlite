// pkg/api/api_test.go
package api

import (
	"fmt"
	"io"
	"math"
	"net"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lofoneh/kvlite/internal/config"
	"github.com/lofoneh/kvlite/internal/engine"
	"github.com/lofoneh/kvlite/internal/resp"
	"github.com/lofoneh/kvlite/internal/version"
)

// testHelper is a running server
type testHelper struct {
	server *Server
	engine *engine.Engine
	addr   string
	t      testing.TB
}

func setupTestHelper(t testing.TB) *testHelper {
	return setupWithConfig(t, &config.Config{Host: "localhost"}, true)
}

func setupWithConfig(t testing.TB, cfg *config.Config, analytics bool) *testHelper {
	t.Helper()
	eng, err := engine.New(engine.Options{WALPath: t.TempDir(), EnableAnalytics: analytics})
	if err != nil {
		t.Fatalf("Failed to create engine: %v", err)
	}
	server := NewServer(cfg, eng)
	serve(t, server)
	return &testHelper{server: server, engine: eng, addr: server.Addr(), t: t}
}

// serve starts server in the background. It is ready for connections, and its
// address is known, when serve returns.
func serve(tb testing.TB, server *Server) {
	tb.Helper()
	if err := server.Listen(); err != nil {
		tb.Fatalf("Server failed to start: %v", err)
	}
	go func() { _ = server.Start() }()
}

func (h *testHelper) close() {
	_ = h.server.Shutdown()
	h.engine.Close()
}

// testConn is a client connection
type testConn struct {
	net.Conn
	r *resp.Reader
	t testing.TB
}

func (h *testHelper) connect() *testConn {
	h.t.Helper()
	conn, err := net.Dial("tcp", h.addr)
	if err != nil {
		h.t.Fatalf("Failed to connect: %v", err)
	}
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	return &testConn{Conn: conn, r: resp.NewReader(conn), t: h.t}
}

func (c *testConn) send(data string) {
	c.t.Helper()
	if _, err := io.WriteString(c, data); err != nil {
		c.t.Fatalf("Failed to send: %v", err)
	}
}

func (c *testConn) reply() any {
	c.t.Helper()
	reply, err := c.r.ReadReply()
	if err != nil {
		c.t.Fatalf("Failed to read reply: %v", err)
	}
	return reply
}

// expectClosed checks that the server closed the connection without sending
// anything else.
func (c *testConn) expectClosed() {
	c.t.Helper()
	if reply, err := c.r.ReadReply(); err == nil {
		c.t.Errorf("got %#v, want a closed connection", reply)
	} else if nerr, ok := err.(net.Error); ok && nerr.Timeout() {
		c.t.Error("the connection is still open")
	}
}

// do sends an inline command
func (c *testConn) do(command string) any {
	c.t.Helper()
	c.send(command + "\r\n")
	return c.reply()
}

type (
	list  = []any
	about int64 // matches integers that differ by up to 60, because clocks can jump
	step  struct {
		command string
		want    any
	}
)

func TestCommands(t *testing.T) {
	const wrongArgs = "ERR wrong number of arguments for '%s' command"
	const overflow = resp.Error("ERR increment or decrement would overflow")
	badExpiry := func(name string) resp.Error { return resp.Error("ERR invalid expire time in '" + name + "' command") }
	inAnHour := time.Now().Add(time.Hour).Unix()
	badArgs := func(name string) resp.Error { return resp.Error(fmt.Sprintf(wrongArgs, name)) }

	tests := map[string][]step{
		"strings": {
			{"SET k v", "OK"}, {"GET k", "v"}, {"get k", "v"}, {"GeT k", "v"},
			{"GET missing", nil},
			{`SET k "two  words\r\n"`, "OK"}, {"GET k", "two  words\r\n"},
			{`SET k ""`, "OK"}, {"GET k", ""},
			{"SET k", badArgs("set")}, {"GET", badArgs("get")}, {"GET a b", badArgs("get")},
			{"SET k unquoted words", errSyntax}, {"GET k", ""},
			{"STRLEN missing", int64(0)}, {"APPEND s Hello", int64(5)}, {`APPEND s " World"`, int64(11)},
			{"GET s", "Hello World"}, {"STRLEN s", int64(11)},
		},
		"counters": {
			{"INCR n", int64(1)}, {"INCR n", int64(2)}, {"DECR n", int64(1)}, {"DECR m", int64(-1)},
			{"INCRBY n 10", int64(11)}, {"DECRBY n 4", int64(7)}, {"INCRBY n -7", int64(0)}, {"INCRBY n 0", int64(0)},
			{"INCRBY n x", errNotInteger}, {"INCRBY n 9223372036854775808", errNotInteger},
			{"DECRBY n -9223372036854775808", errNotInteger}, {"INCRBY n", badArgs("incrby")},
			{"SET text hello", "OK"}, {"INCR text", errNotInteger}, {"GET text", "hello"},
			{"SET big 9223372036854775807", "OK"}, {"INCR big", overflow}, {"GET big", "9223372036854775807"},
			{"DECRBY big 9223372036854775807", int64(0)}, {"INCRBY big -9223372036854775808", int64(math.MinInt64)},
			{"DECR big", overflow}, {"INCRBY big 1", int64(math.MinInt64 + 1)},
		},
		"expiration": {
			{"SETEX k 60 v", "OK"}, {"GET k", "v"}, {"TTL k", int64(60)},
			{"PERSIST k", int64(1)}, {"TTL k", int64(-1)}, {"PERSIST k", int64(0)},
			{"EXPIRE k 120", int64(1)}, {"TTL k", int64(120)},
			{"EXPIRE missing 60", int64(0)}, {"TTL missing", int64(-2)}, {"PERSIST missing", int64(0)},
			{"SET k v", "OK"}, {"TTL k", int64(-1)},
			{"SETEX k x new", errNotInteger}, {"SETEX k 0 new", badExpiry("setex")}, {"PSETEX k -5 new", badExpiry("psetex")},
			// These would overflow when converted to nanoseconds
			{"SETEX k 9223372036854775807 new", badExpiry("setex")}, {"EXPIRE k 9300000000", badExpiry("expire")},
			{"PEXPIREAT k 9223372036854775807", badExpiry("pexpireat")},
			{"GET k", "v"}, {"TTL k", int64(-1)}, {"PTTL k", int64(-1)}, {"PTTL missing", int64(-2)},
			{"PSETEX k 60400 v", "OK"}, {"TTL k", int64(60)},
			{"PEXPIRE k 90000", int64(1)}, {"TTL k", int64(90)}, {fmt.Sprintf("EXPIREAT k %d", inAnHour), int64(1)}, {"TTL k", about(3600)},
			// Not in the future: the key is deleted
			{"EXPIRE k 0", int64(1)}, {"EXISTS k", int64(0)}, {"EXPIRE k 0", int64(0)},
			{"SET k v", "OK"}, {"EXPIRE k -9223372036854775808", int64(1)}, {"EXISTS k", int64(0)},
			{"SET k v", "OK"}, {"PEXPIREAT k 1000", int64(1)}, {"EXISTS k", int64(0)},
		},
		"SET options": {
			{"SET k 1 XX", nil}, {"SET k 1 NX", "OK"}, {"SET k 2 nx", nil}, {"GET k", "1"}, {"SET k 2 xx", "OK"}, {"GET k", "2"},
			{"SET k 3 GET", "2"}, {"SET k 4 NX GET", "3"}, {"GET k", "3"}, {"SET new 1 GET", nil}, {"GET new", "1"},
			{"SET k 4 IFEQ x", nil}, {"SET k 4 IFEQ 3", "OK"}, {"SET k 5 IFNE 4", nil}, {"SET k 5 IFNE x", "OK"}, {"GET k", "5"},
			{"SET none 1 IFEQ x", nil}, {"EXISTS none", int64(0)}, {"SET none 1 IFNE x", "OK"},
			{"SET k v EX 100", "OK"}, {"TTL k", int64(100)}, {"SET k v IFEQ v PX 50000", "OK"}, {"TTL k", int64(50)},
			{"SET k w KEEPTTL", "OK"}, {"TTL k", int64(50)}, {"SET k 1 NX EX 10", nil}, {"TTL k", int64(50)},
			{fmt.Sprintf("SET k v EXAT %d", inAnHour), "OK"}, {"TTL k", about(3600)},
			{fmt.Sprintf("SET k v PXAT %d000 XX GET", inAnHour), "v"}, {"TTL k", about(3600)},
			{"SET k v", "OK"}, {"TTL k", int64(-1)}, {"SET k new KEEPTTL", "OK"}, {"TTL k", int64(-1)},
			{"SET k v EXAT 1", "OK"}, {"GET k", nil}, {"SET k v", "OK"},
			{"SET k x NX XX", errSyntax}, {"SET k x IFEQ v XX", errSyntax}, {"SET k x EX 10 PX 10", errSyntax}, {"SET k x EX 10 KEEPTTL", errSyntax},
			{"SET k x EX", errSyntax}, {"SET k x IFEQ", errSyntax}, {"SET k x EX NX", errNotInteger}, {"SET k x EX 0", badExpiry("set")},
			{"SET k x PX -1", badExpiry("set")}, {"SET k x EX 9223372036854775807", badExpiry("set")}, {"GET k", "v"},
		},
		"conditional": {
			{"SETNX k 1", int64(1)}, {"SETNX k 2", int64(0)}, {"GET k", "1"},
			{"DELEX k IFEQ 2", int64(0)}, {"DELEX k IFNE 1", int64(0)}, {"DELEX k ifeq 1", int64(1)}, {"DELEX k IFEQ 1", int64(0)},
			{"DELEX k IFNE 1", int64(0)}, {"SET k 1", "OK"}, {"DELEX k", int64(1)}, {"DELEX k IFEQ", badArgs("delex")}, {"DELEX k WHERE 1", errSyntax},
			{"SET k 1", "OK"}, {"GETDEL k", "1"}, {"GETDEL k", nil},
		},
		"many keys": {
			{"MSET a 1 b 2 c 3", "OK"}, {"MGET a missing c", list{"1", nil, "3"}},
			{"MSET a 1 b", badArgs("mset")}, {"MGET", badArgs("mget")},
			{"EXISTS a", int64(1)}, {"EXISTS a b missing a", int64(3)},
			{"DEL a missing", int64(1)}, {"GET a", nil}, {"DEL a", int64(0)}, {"MSET a 1 a 2", "OK"}, {"GET a", "2"}, {"DEL a a", int64(1)},
			{"DELETE b", int64(1)}, {"SET b 1", "OK"}, {"MDEL b c", int64(2)},
			{"SET a 1", "OK"}, {"UNLINK a", int64(1)}, {"DBSIZE", int64(0)},
		},
		"finding keys": {
			{"KEYS *", list{}}, {"SCAN 0", list{"0", list{}}},
			{"MSET user:1 a config:app b", "OK"}, {"KEYS user:*", list{"user:1"}},
			{"SCAN 0 MATCH config:* COUNT 9223372036854775807", list{"0", list{"config:app"}}},
			{"SCAN 0 count 100 match user:?", list{"0", list{"user:1"}}},
			{"TYPE user:1", "string"}, {"TYPE missing", "none"}, {"DBSIZE", int64(2)},
			{"SCAN -1", resp.Error("ERR invalid cursor")}, {"SCAN x", resp.Error("ERR invalid cursor")},
			{"SCAN 0 COUNT 0", errSyntax}, {"SCAN 0 COUNT", errSyntax}, {"SCAN 0 WHERE x", errSyntax},
			{"SCAN 9223372036854775807 COUNT 9223372036854775807", list{"0", list{}}},
		},
		"clear": {
			{"SET a 1", "OK"}, {"CLEAR", "OK"}, {"DBSIZE", int64(0)},
			{"SET a 1", "OK"}, {"FLUSHALL", "OK"}, {"DBSIZE", int64(0)},
			{"SET a 1", "OK"}, {"FLUSHDB ASYNC", "OK"}, {"DBSIZE", int64(0)},
			{"FLUSHDB nonsense", errSyntax},
		},
		"connection": {
			{"PING", "PONG"}, {"ping", "PONG"}, {`PING "a b"`, "a b"}, {"ECHO hi", "hi"},
			{"SELECT 0", "OK"}, {"SELECT 1", resp.Error("ERR DB index is out of range (kvlite only has database 0)")},
			{"CLIENT GETNAME", nil}, {"CLIENT SETNAME worker-1", "OK"}, {"CLIENT GETNAME", "worker-1"},
			{`CLIENT SETNAME "a b"`, resp.Error("ERR Client names cannot contain spaces, newlines or special characters.")},
			{"CLIENT SETINFO LIB-NAME go-redis", "OK"},
			{"HELLO 4", resp.Error("NOPROTO unsupported protocol version")},
			{"HELLO 3 SETNAME", errSyntax}, {"GET missing", nil}, // still version 2
			{"AUTH x", resp.Error("ERR AUTH <password> called without any password configured for the default user. Are you sure your configuration is correct?")},
			{"AUTH default x", "OK"}, {"AUTH other x", errWrongPass}, // as in Redis
			{"COMMAND DOCS", list{}}, {"COMMAND COUNT", int64(len(commands))},
		},
		"server": {
			{"FSYNC", "OK"}, {"COMPACT", "OK"},
			{"CONFIG GET host", list{"host", "localhost"}},
			{"CONFIG GET max_connections PORT", list{"max_connections", "0", "port", "0"}},
			{"CONFIG GET save", list{"save", ""}}, {"CONFIG GET nonsense", list{}},
			{"CONFIG SET port 1", resp.Error("ERR unknown subcommand or wrong number of arguments for 'SET' in 'config' command")},
		},
		"analytics": {
			{"ANALYZE k", nil}, {"HOTKEYS", list{}}, {"ANOMALIES", list{}}, {"SUGGEST-TTL k", nil},
			{"SET k v", "OK"}, {"GET k", "v"}, {"GET k", "v"},
			{"HOTKEYS 5", list{list{"k", int64(2), int64(1)}}}, {"HOTKEYS 0", errNotInteger},
		},
		"unknown commands": {
			{"NOPE a b", resp.Error("ERR unknown command 'NOPE'")},
			{"averyveryverylongcommandname", resp.Error("ERR unknown command 'averyveryverylongcommandname'")},
			{`"bad\r\n+OK"`, resp.Error("ERR unknown command 'bad  +OK'")},
			{"PING", "PONG"},
		},
	}
	for name, steps := range tests {
		t.Run(name, func(t *testing.T) {
			h := setupTestHelper(t)
			defer h.close()
			c := h.connect()
			c.t = t
			defer c.Close()
			for _, s := range steps {
				got := c.do(s.command)
				if want, ok := s.want.(about); ok {
					if n, ok := got.(int64); ok && n >= int64(want)-60 && n <= int64(want)+60 {
						continue
					}
				}
				if !reflect.DeepEqual(got, s.want) {
					t.Errorf("%s\n got %#v\nwant %#v", s.command, got, s.want)
				}
			}
		})
	}
}

func TestCommands_RESP3(t *testing.T) {
	h := setupTestHelper(t)
	defer h.close()
	c := h.connect()
	defer c.Close()

	// Commands sent together with HELLO already get replies in the new version
	c.send("GET k\r\nHELLO 3\r\nGET k\r\nMGET k\r\nCONFIG GET port\r\nCOMMAND DOCS\r\nHELLO 2\r\nGET k\r\nQUIT\r\n")
	got, err := io.ReadAll(c)
	if err != nil {
		t.Fatal(err)
	}
	hello := func(start string, proto int) string {
		return fmt.Sprintf("%s\r\n$6\r\nserver\r\n$6\r\nkvlite\r\n$7\r\nversion\r\n$%d\r\n%s\r\n$5\r\nproto\r\n:%d\r\n$2\r\nid\r\n:1\r\n"+
			"$4\r\nmode\r\n$10\r\nstandalone\r\n$4\r\nrole\r\n$6\r\nmaster\r\n$7\r\nmodules\r\n*0\r\n", start, len(version.Version), version.Version, proto)
	}
	want := "$-1\r\n" + hello("%7", 3) + "_\r\n*1\r\n_\r\n%1\r\n$4\r\nport\r\n$1\r\n0\r\n%0\r\n" + hello("*14", 2) + "$-1\r\n+OK\r\n"
	if string(got) != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

func TestCommands_AnalyticsDisabled(t *testing.T) {
	h := setupWithConfig(t, &config.Config{Host: "localhost"}, false)
	defer h.close()
	c := h.connect()
	defer c.Close()
	for _, command := range []string{"ANALYZE k", "HOTKEYS", "SUGGEST-TTL k", "ANOMALIES"} {
		if got := c.do(command); got != errNoAnalytics {
			t.Errorf("%s = %#v, want %q", command, got, errNoAnalytics)
		}
	}
	if got, ok := c.do("STATS").(list); !ok || len(got) != 20 {
		t.Errorf("STATS = %#v, want 10 fields", got)
	}
}

func TestCommands_ServerInformation(t *testing.T) {
	h := setupTestHelper(t)
	defer h.close()
	c := h.connect()
	defer c.Close()
	c.do("SET k v")
	_, port, _ := net.SplitHostPort(h.addr)

	info := c.do("INFO").(string)
	for _, line := range []string{"# Server", "redis_version:6.0.0", "tcp_port:" + port, "loading:0",
		"connected_clients:1", "wal_healthy:1", "db0:keys=1"} {
		if !strings.Contains(info, line+"\r\n") {
			t.Errorf("INFO has no line %q:\n%s", line, info)
		}
	}
	if got := c.do("INFO keyspace"); got != "# Keyspace\r\ndb0:keys=1\r\n" {
		t.Errorf("INFO keyspace = %q", got)
	}

	fields := map[any]any{}
	for _, command := range []string{"STATS", "ANALYZE k", "HELLO 2"} {
		reply := c.do(command).(list)
		for i := 0; i < len(reply); i += 2 {
			fields[reply[i]] = reply[i+1]
		}
	}
	for name, want := range map[string]any{"keys": int64(1), "wal_entries": int64(1), "needs_compaction": int64(0),
		"writes": int64(1), "server": "kvlite", "proto": int64(2)} {
		if fields[name] != want {
			t.Errorf("%s = %#v, want %#v", name, fields[name], want)
		}
	}
	if got := c.do("HEALTH").(string); !strings.Contains(got, `"status":"healthy","keys":1,`) {
		t.Errorf("HEALTH = %s", got)
	}
}

func TestServer_HealthReportsAFailedLog(t *testing.T) {
	h := setupTestHelper(t)
	defer func() { _ = h.server.Shutdown() }()
	c := h.connect()
	defer c.Close()
	h.engine.Close() // like a disk that stopped working

	if got, ok := c.do("SET k v").(resp.Error); !ok {
		t.Errorf("SET = %#v, want an error", got)
	}
	if got := c.do("GET k"); got != nil {
		t.Errorf("GET = %#v; a write that failed is visible", got)
	}
	if got := c.do("HEALTH").(string); !strings.Contains(got, `"status":"degraded"`) {
		t.Errorf("HEALTH = %s, want degraded", got)
	}
}

func TestServer_ConcurrentClients(t *testing.T) {
	h := setupTestHelper(t)
	defer h.close()
	var wg sync.WaitGroup
	for id := range 10 {
		c := h.connect()
		wg.Go(func() {
			defer c.Close()
			for i := range 50 {
				value := fmt.Sprintf("%d-%d", id, i)
				c.send(fmt.Sprintf("SET key%d %s\r\nGET key%d\r\nINCR total\r\n", id, value, id))
				set, _ := c.r.ReadReply()
				got, _ := c.r.ReadReply()
				if _, err := c.r.ReadReply(); err != nil || set != "OK" || got != value {
					t.Errorf("SET = %v, GET = %v (%v), want %s", set, got, err, value)
					return
				}
			}
		})
	}
	wg.Wait()
	c := h.connect()
	defer c.Close()
	if got := c.do("GET total"); got != "500" {
		t.Errorf("total = %v, want 500", got)
	}
}

func benchmarkServer(b *testing.B, pipeline int, args ...string) {
	h := setupWithConfig(b, &config.Config{Host: "localhost"}, false)
	defer h.close()
	c := h.connect()
	defer c.Close()
	_ = c.SetDeadline(time.Time{})
	c.do("SET bench value")

	var batch []byte
	for range pipeline {
		batch = resp.AppendCommand(batch, args[0], args[1:]...)
	}
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		if i%pipeline != 0 {
			continue // sent with the batch already
		}
		if _, err := c.Write(batch); err != nil {
			b.Fatal(err)
		}
		for range pipeline {
			if _, err := c.r.ReadReply(); err != nil {
				b.Fatal(err)
			}
		}
	}
}

func BenchmarkServer_SET(b *testing.B)          { benchmarkServer(b, 1, "SET", "bench", "value") }
func BenchmarkServer_GET(b *testing.B)          { benchmarkServer(b, 1, "GET", "bench") }
func BenchmarkServer_GETPipelined(b *testing.B) { benchmarkServer(b, 100, "GET", "bench") }
