// tests/integration_test.go
package tests

import (
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/lofoneh/kvlite/internal/config"
	"github.com/lofoneh/kvlite/internal/engine"
	"github.com/lofoneh/kvlite/pkg/api"
	"github.com/lofoneh/kvlite/pkg/client"
)

// startServer runs a server that keeps its data in dir, and returns a client
// for it. The caller must call stop.
func startServer(tb testing.TB, dir string) (c *client.Client, stop func()) {
	tb.Helper()
	eng, err := engine.New(engine.Options{WALPath: dir, EnableAnalytics: true})
	if err != nil {
		tb.Fatalf("Failed to create engine: %v", err)
	}
	server := api.NewServer(&config.Config{Host: "localhost"}, eng) // on a free port
	if err := server.Listen(); err != nil {
		tb.Fatalf("Server failed to start: %v", err)
	}
	go func() { _ = server.Start() }()

	c, err = client.NewClient(server.Addr())
	if err != nil {
		tb.Fatalf("Failed to connect: %v", err)
	}
	return c, func() {
		c.Close()
		_ = server.Shutdown()
		eng.Close()
	}
}

func do(t *testing.T, c *client.Client, want any, cmd string, args ...string) {
	t.Helper()
	if got, err := c.Do(cmd, args...); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("%s %q = %#v, %v; want %#v", cmd, args, got, err, want)
	}
}

func TestIntegration_BasicOperations(t *testing.T) {
	c, stop := startServer(t, t.TempDir())
	defer stop()

	do(t, c, "OK", "SET", "key", "value")
	do(t, c, "value", "GET", "key")
	do(t, c, int64(1), "DEL", "key")
	do(t, c, nil, "GET", "key")
}

func TestIntegration_TTL(t *testing.T) {
	c, stop := startServer(t, t.TempDir())
	defer stop()

	do(t, c, "OK", "SETEX", "temp", "1", "value")
	do(t, c, "value", "GET", "temp")
	time.Sleep(1200 * time.Millisecond)
	do(t, c, nil, "GET", "temp")
}

func TestIntegration_ConcurrentClients(t *testing.T) {
	c, stop := startServer(t, t.TempDir())
	defer stop()

	var wg sync.WaitGroup
	for id := range 10 {
		wg.Go(func() {
			for i := range 20 {
				key, value := fmt.Sprintf("key%d_%d", id, i), fmt.Sprintf("value%d_%d", id, i)
				if err := c.Set(key, value); err != nil {
					t.Errorf("Set(%s): %v", key, err)
				}
				if got, err := c.Get(key); err != nil || got != value {
					t.Errorf("Get(%s) = %q, %v; want %q", key, got, err, value)
				}
			}
		})
	}
	wg.Wait()
	do(t, c, int64(200), "DBSIZE")
}

func TestIntegration_Persistence(t *testing.T) {
	dir := t.TempDir()
	const binary = "line one\r\nline two \x00\xff"

	c, stop := startServer(t, dir)
	do(t, c, "OK", "SET", "text", "in the snapshot")
	do(t, c, "OK", "SET", "deleted", "v")
	do(t, c, "OK", "COMPACT")
	do(t, c, "OK", "SET", "binary", binary)
	do(t, c, "OK", "SETEX", "temp", "100", "v")
	do(t, c, int64(1), "DEL", "deleted")
	stop()

	c, stop = startServer(t, dir)
	defer stop()
	do(t, c, "in the snapshot", "GET", "text")
	do(t, c, binary, "GET", "binary")
	if _, err := c.Get("deleted"); !errors.Is(err, client.ErrNotFound) {
		t.Errorf("a deleted key came back (err = %v)", err)
	}
	if ttl, err := c.Do("TTL", "temp"); err != nil || ttl.(int64) < 90 || ttl.(int64) > 100 {
		t.Errorf("TTL after a restart = %v, %v; want about 100", ttl, err)
	}
}

func TestIntegration_Analytics(t *testing.T) {
	c, stop := startServer(t, t.TempDir())
	defer stop()

	for range 50 {
		do(t, c, "OK", "SET", "busy", "v")
		do(t, c, "v", "GET", "busy")
	}
	do(t, c, "OK", "SET", "quiet", "v")
	do(t, c, []any{[]any{"busy", int64(50), int64(50)}}, "HOTKEYS", "1")
}

func BenchmarkIntegration_SET(b *testing.B) {
	c, stop := startServer(b, b.TempDir())
	defer stop()
	for b.Loop() {
		if err := c.Set("bench", "value"); err != nil {
			b.Fatal(err)
		}
	}
}
