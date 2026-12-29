// pkg/client/security_test.go
package client

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lofoneh/kvlite/internal/config"
)

// writeCert saves the certificate that httptest uses for 127.0.0.1, and returns
// the files and a pool that trusts it.
func writeCert(t *testing.T) (cert, key string, roots *x509.CertPool) {
	t.Helper()
	web := httptest.NewTLSServer(nil)
	defer web.Close()
	keyDER, err := x509.MarshalPKCS8PrivateKey(web.TLS.Certificates[0].PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cert, key = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	for path, block := range map[string]*pem.Block{cert: {Type: "CERTIFICATE", Bytes: web.Certificate().Raw}, key: {Type: "PRIVATE KEY", Bytes: keyDER}} {
		if err := os.WriteFile(path, pem.EncodeToMemory(block), 0600); err != nil {
			t.Fatal(err)
		}
	}
	roots = x509.NewCertPool()
	roots.AddCert(web.Certificate())
	return cert, key, roots
}

func TestClient_PasswordAndTLS(t *testing.T) {
	cert, key, roots := writeCert(t)
	ts := setupWithConfig(t, &config.Config{Host: "127.0.0.1", Password: "pass word", TLSCert: cert, TLSKey: key})
	defer ts.close()

	c, err := NewClientWithOptions(PoolOptions{Addr: ts.addr, Password: "pass word", TLS: &tls.Config{RootCAs: roots}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	big := strings.Repeat("x", 1<<20)
	for range 3 {
		if err := c.Set("k", big); err != nil {
			t.Fatalf("Set: %v", err)
		}
		if got, err := c.Get("k"); err != nil || got != big {
			t.Fatalf("Get returned %d bytes, %v", len(got), err)
		}
	}
	conn, err := c.pool.Get()
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	time.Sleep(checkAfter + 50*time.Millisecond) // the check must not break TLS
	if got, err := c.Get("k"); err != nil || got != big {
		t.Errorf("Get after a pause returned %d bytes, %v", len(got), err)
	}
	if again, err := c.pool.Get(); err != nil || again != conn {
		t.Errorf("the connection was not reused (%v)", err)
	} else {
		again.Close()
	}
	if n := c.Stats()["active"]; n != 1 {
		t.Errorf("%d connections opened, want 1 that is reused", n)
	}

	for name, opts := range map[string]PoolOptions{
		"wrong password":        {Password: "wrong", TLS: &tls.Config{RootCAs: roots}},
		"no password":           {TLS: &tls.Config{RootCAs: roots}},
		"unknown certificate":   {Password: "pass word", TLS: &tls.Config{}},
		"certificate for other": {Password: "pass word", TLS: &tls.Config{RootCAs: roots, ServerName: "other.test"}},
		"no TLS":                {Password: "pass word", Timeout: 5 * time.Second},
	} {
		opts.Addr = ts.addr
		c, err := NewClientWithOptions(opts)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Set("k", "v"); err == nil {
			t.Errorf("%s: Set succeeded", name)
		} else if strings.Contains(err.Error(), "pass word") {
			t.Errorf("%s: the error contains the password: %v", name, err)
		}
		c.Close()
	}
}

func TestClient_Timeout(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0") // accepts connections, but never replies
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c, err := NewClientWithOptions(PoolOptions{Addr: ln.Addr().String(), Timeout: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	start := time.Now()
	if _, err := c.Get("k"); !errors.Is(err, ErrTimeout) {
		t.Errorf("err = %v, want ErrTimeout", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("it took %v", d)
	}
}

func TestClient_TimeoutIsPerCommand(t *testing.T) {
	ts := setupTestServer(t)
	defer ts.close()
	c, err := NewClientWithOptions(PoolOptions{Addr: ts.addr, Timeout: 200 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for range 3 {
		if err := c.Set("k", "v"); err != nil {
			t.Fatalf("Set: %v", err)
		}
		time.Sleep(150 * time.Millisecond)
	}
	if n := c.Stats()["active"]; n != 1 {
		t.Errorf("%d connections, want 1", n)
	}
}

// The server closes idle connections, and the client must not trip over them
func TestClient_IdleConnections(t *testing.T) {
	ts := setupWithConfig(t, &config.Config{Host: "localhost", IdleTimeout: 100 * time.Millisecond})
	defer ts.close()
	for _, clientTimeout := range []time.Duration{time.Hour, 50 * time.Millisecond} {
		c, err := NewClientWithOptions(PoolOptions{Addr: ts.addr, IdleTimeout: clientTimeout})
		if err != nil {
			t.Fatal(err)
		}
		for range 3 {
			if err := c.Set("k", "v"); err != nil {
				t.Errorf("client timeout %v: Set: %v", clientTimeout, err)
			}
			time.Sleep(checkAfter + 200*time.Millisecond)
		}
		c.Close()
	}

	plain := setupTestServer(t)
	defer plain.close()
	pool, _ := NewPool(PoolOptions{Addr: plain.addr, IdleTimeout: 50 * time.Millisecond})
	defer pool.Close()
	first, err := pool.Get()
	if err != nil {
		t.Fatal(err)
	}
	first.Close()
	time.Sleep(100 * time.Millisecond)
	if second, err := pool.Get(); err != nil || second == first {
		t.Errorf("an idle connection was reused after its timeout (%v)", err)
	}
}
