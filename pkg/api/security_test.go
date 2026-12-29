// pkg/api/security_test.go
package api

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"log"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lofoneh/kvlite/internal/config"
	"github.com/lofoneh/kvlite/internal/resp"
)

func TestAuth(t *testing.T) {
	h := setupWithConfig(t, &config.Config{Host: "localhost", Password: "s3cret pass"}, true)
	defer h.close()

	// Everything except AUTH, HELLO and QUIT needs the password
	c := h.connect()
	for name, cmd := range commands {
		if name == "auth" || name == "hello" || name == "quit" {
			continue
		}
		if got := c.do(name + strings.Repeat(" 1", cmd.minArgs)); got != errNoAuth {
			t.Errorf("%s without a password = %#v, want %q", name, got, errNoAuth)
		}
	}
	if got, ok := c.do("HELLO 3").(resp.Error); !ok || !strings.HasPrefix(string(got), "NOAUTH ") {
		t.Errorf("HELLO without a password = %#v, want NOAUTH", got)
	}
	for _, command := range []string{"AUTH wrong", `AUTH ""`, "AUTH default wrong", `AUTH other "s3cret pass"`,
		"HELLO 2 AUTH default wrong", `HELLO 2 AUTH other "s3cret pass"`} {
		if got := c.do(command); got != errWrongPass {
			t.Errorf("%s = %#v, want %q", command, got, errWrongPass)
		}
	}
	if got := c.do("GET k"); got != errNoAuth {
		t.Errorf("GET after wrong passwords = %#v, want %q", got, errNoAuth)
	}
	if got := c.do("QUIT"); got != "OK" {
		t.Errorf("QUIT = %#v, want OK", got)
	}
	c.Close()

	for _, login := range []string{`AUTH "s3cret pass"`, `auth default "s3cret pass"`, `HELLO 2 AUTH default "s3cret pass" SETNAME me`} {
		c := h.connect()
		if err, failed := c.do(login).(resp.Error); failed {
			t.Errorf("%s: %v", login, err)
		}
		if got := c.do("SET k v"); got != "OK" {
			t.Errorf("SET after %s = %#v", login, got)
		}
		// A wrong password later doesn't log out, as in Redis
		c.do("AUTH wrong")
		if got := c.do("GET k"); got != "v" {
			t.Errorf("GET after a wrong password = %#v", got)
		}
		c.Close()
	}
}

func TestAuth_LimitsCommandsBeforeLogin(t *testing.T) {
	h := setupWithConfig(t, &config.Config{Host: "localhost", Password: "pw"}, false)
	defer h.close()
	big := strings.Repeat("x", 100_000)

	for _, start := range []string{"*2\r\n$4\r\nAUTH\r\n$60000000\r\n", "*1000000\r\n"} {
		c := h.connect()
		c.send(start)
		if got, ok := c.reply().(resp.Error); !ok || !strings.HasPrefix(string(got), "ERR Protocol error") {
			t.Errorf("%q = %#v, want a protocol error", start, got)
		}
		c.expectClosed()
		c.Close()
	}

	// The limits are gone right after logging in, also within a pipeline
	c := h.connect()
	defer c.Close()
	pipeline := resp.AppendCommand(nil, "AUTH", "pw")
	pipeline = resp.AppendCommand(pipeline, "SET", "k", big)
	c.send(string(resp.AppendCommand(pipeline, "STRLEN", "k")))
	if got := []any{c.reply(), c.reply(), c.reply()}; !reflect.DeepEqual(got, []any{"OK", "OK", int64(len(big))}) {
		t.Errorf("pipeline = %#v", got)
	}
}

func TestServer_WarnsAboutMissingPassword(t *testing.T) {
	var out bytes.Buffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	for _, tt := range []struct {
		host, password string
		want           bool
	}{{"127.0.0.1", "", false}, {"0.0.0.0", "", true}, {"0.0.0.0", "pw", false}} {
		out.Reset()
		s := NewServer(&config.Config{Host: tt.host, Password: tt.password}, nil)
		if err := s.Listen(); err != nil {
			t.Fatal(err)
		}
		s.listener.Close()
		if got := strings.Contains(out.String(), "WARNING"); got != tt.want {
			t.Errorf("host %s, password %q: warning = %v, want %v", tt.host, tt.password, got, tt.want)
		}
		if tt.password != "" && strings.Contains(out.String(), tt.password) {
			t.Error("the password is in the log")
		}
	}
}

// writeCert creates a certificate for localhost and returns its files and a
// client configuration that trusts it.
func writeCert(t *testing.T) (cert, key string, client *tls.Config) {
	t.Helper()
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour),
		DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}}
	certDER, err := x509.CreateCertificate(rand.Reader, template, template, private.Public(), private)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cert, key = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
	for path, data := range map[string][]byte{cert: certPEM, key: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})} {
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(certPEM)
	return cert, key, &tls.Config{RootCAs: roots}
}

func (h *testHelper) connectTLS(cfg *tls.Config) *testConn {
	h.t.Helper()
	conn, err := tls.Dial("tcp", h.addr, cfg)
	if err != nil {
		h.t.Fatalf("Failed to connect: %v", err)
	}
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	return &testConn{Conn: conn, r: resp.NewReader(conn), t: h.t}
}

func TestTLS(t *testing.T) {
	cert, key, clientConfig := writeCert(t)
	h := setupWithConfig(t, &config.Config{Host: "localhost", TLSCert: cert, TLSKey: key, MaxConnections: 2}, false)
	stopped := false
	defer func() {
		if !stopped {
			h.close()
		}
	}()

	c := h.connectTLS(clientConfig)
	defer c.Close()
	value := strings.Repeat("v", 100_000)
	c.send(string(resp.AppendCommand(nil, "SET", "k", value)))
	if got := c.reply(); got != "OK" {
		t.Fatalf("SET = %#v", got)
	}
	const pipelined = 300 // 30 MB of replies
	c.send(strings.Repeat("GET k\r\n", pipelined))
	for i := range pipelined {
		if got := c.reply(); got != value {
			t.Fatalf("GET %d returned a different value", i)
		}
	}

	// Without TLS there is no way in, and it doesn't hold up others
	plain := h.connect()
	defer plain.Close()
	plain.send("PING\r\n")
	if reply, err := plain.r.ReadReply(); err == nil {
		t.Errorf("PING without TLS = %#v, want a closed connection", reply)
	}
	silent := h.connect() // never starts the handshake
	defer silent.Close()
	time.Sleep(50 * time.Millisecond)
	refused := h.connect() // over the limit
	defer refused.Close()
	refused.expectClosed()
	if got := c.do("PING"); got != "PONG" {
		t.Errorf("PING = %#v, want PONG", got)
	}

	// Neither an idle client nor an unfinished handshake delays the shutdown
	start := time.Now()
	h.close()
	stopped = true
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("shutdown took %v", d)
	}
}

func TestTLS_RefusesBadConfiguration(t *testing.T) {
	cert, key, _ := writeCert(t)
	for _, cfg := range []config.Config{{TLSCert: cert}, {TLSKey: key}, {TLSCert: cert, TLSKey: cert}, {TLSCert: "missing.pem", TLSKey: key}} {
		cfg.Host = "localhost"
		if err := NewServer(&cfg, nil).Listen(); err == nil {
			t.Errorf("%+v: the server started without working TLS", cfg)
		}
	}
}

func TestIdleTimeout(t *testing.T) {
	const timeout = 400 * time.Millisecond
	h := setupWithConfig(t, &config.Config{Host: "localhost", IdleTimeout: timeout}, false)
	defer h.close()

	idle, active := h.connect(), h.connect()
	defer idle.Close()
	defer active.Close()
	idle.do("PING")
	start := time.Now()
	for time.Since(start) < 3*timeout || h.server.activeConns.Load() > 1 {
		time.Sleep(timeout / 5)
		if got := active.do("PING"); got != "PONG" {
			t.Fatalf("PING on an active connection = %#v", got)
		}
		if time.Since(start) > 10*time.Second {
			t.Fatalf("%d connections left after 10s, want only the active one", h.server.activeConns.Load())
		}
	}
	t.Logf("only the active connection was left after %v", time.Since(start))
	idle.expectClosed()
}

// A client that is slow, but makes progress, or waits for a slow command is not idle
func TestIdleTimeout_SlowIsNotIdle(t *testing.T) {
	h := setupWithConfig(t, &config.Config{Host: "localhost", IdleTimeout: 300 * time.Millisecond}, false)
	defer h.close()
	commands["test-slow"] = command{0, 0, func(_ *Server, c *session, _ []string) {
		time.Sleep(900 * time.Millisecond)
		c.w.Simple("DONE")
	}}
	defer delete(commands, "test-slow")

	c := h.connect()
	defer c.Close()
	if got := c.do("test-slow"); got != "DONE" {
		t.Errorf("slow command = %#v, want DONE", got)
	}
	for _, part := range []string{"*2\r\n", "$4\r\nEC", "HO\r\n$", "5\r\nhel", "lo\r\n"} {
		c.send(part)
		time.Sleep(150 * time.Millisecond)
	}
	if got := c.reply(); got != "hello" {
		t.Errorf("slowly sent command = %#v, want hello", got)
	}
}

func TestIdleTimeout_UnreadReplies(t *testing.T) {
	const replies, size = 400, 100_000 // 40 MB
	pipeline := strings.Repeat("GET big\r\n", replies)
	defer func(n int) { maxPending = n }(maxPending)

	// With the lower limit, the server stops running commands until the client
	// has read some replies. With the other, it holds all of them.
	for _, maxPending = range []int{4 << 20, 256 << 20} {
		h := setupWithConfig(t, &config.Config{Host: "localhost", IdleTimeout: 400 * time.Millisecond}, false)
		if err := h.engine.Set("big", strings.Repeat("x", size)); err != nil {
			t.Fatal(err)
		}

		// A client that reads slowly gets everything
		slow := h.connect()
		slow.send(pipeline)
		start := time.Now()
		for i := range replies {
			if got, _ := slow.reply().(string); len(got) != size {
				t.Fatalf("reply %d has %d bytes, want %d", i, len(got), size)
			}
			if i%20 == 0 {
				time.Sleep(80 * time.Millisecond)
			}
		}
		if d := time.Since(start); d < 3*h.server.cfg.IdleTimeout {
			t.Errorf("reading took only %v, which doesn't test the timeout", d)
		}

		// One that doesn't read is disconnected
		stuck := h.connect()
		stuck.send(pipeline)
		for deadline := time.Now().Add(5 * time.Second); h.server.activeConns.Load() > 0; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("still connected after 5s")
			}
		}
		slow.Close()
		stuck.Close()
		h.close()
	}
}
func TestLocking(t *testing.T) {
	h := setupTestHelper(t)
	defer h.close()
	const clients, rounds = 8, 40
	done := make(chan int, clients)
	inside := make(chan struct{}, 1) // has room for one lock holder

	for id := range clients {
		c := h.connect()
		go func() {
			defer c.Close()
			taken := 0
			for taken < rounds {
				c.send(fmt.Sprintf("SET lock %d NX PX 10000\r\n", id))
				if reply, err := c.r.ReadReply(); err != nil {
					t.Error(err)
					break
				} else if reply == nil {
					continue
				}
				select {
				case inside <- struct{}{}:
				default:
					t.Error("two clients have the lock")
				}
				taken++
				<-inside
				c.send(fmt.Sprintf("DELEX lock IFEQ nobody\r\nDELEX lock IFEQ %d\r\n", id))
				wrong, _ := c.r.ReadReply()
				if right, err := c.r.ReadReply(); err != nil || wrong != int64(0) || right != int64(1) {
					t.Errorf("DELEX = %v and %v (%v), want 0 and 1", wrong, right, err)
				}
			}
			done <- taken
		}()
	}
	for range clients {
		if n := <-done; n != rounds {
			t.Errorf("a client got the lock %d times, want %d", n, rounds)
		}
	}
}
