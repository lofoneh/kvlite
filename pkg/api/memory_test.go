// pkg/api/memory_test.go
package api

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/lofoneh/kvlite/internal/config"
	"github.com/lofoneh/kvlite/internal/engine"
	"github.com/lofoneh/kvlite/internal/resp"
)

func setupWithMemoryLimit(t *testing.T, policy string) *testHelper {
	t.Helper()
	eng, err := engine.New(engine.Options{WALPath: t.TempDir(), MaxMemory: 1 << 20, NoEviction: policy == config.EvictNothing})
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(&config.Config{Host: "localhost", EvictionPolicy: policy}, eng)
	serve(t, server)
	return &testHelper{server: server, engine: eng, addr: server.Addr(), t: t}
}

func TestMemoryLimit_NoEviction(t *testing.T) {
	h := setupWithMemoryLimit(t, config.EvictNothing)
	defer h.close()
	c := h.connect()
	defer c.Close()
	big := strings.Repeat("x", 10_000)
	c.do("SET n 1")
	n := 0
	for c.do(fmt.Sprintf("SET key%d %s", n, big)) == "OK" {
		if n++; n > 200 {
			t.Fatal("the limit has no effect")
		}
	}

	for _, command := range []string{"SET", "SETNX", "APPEND", "MSET"} {
		if got := c.do(command + " new " + big); got != errOutOfMemory {
			t.Errorf("%s = %#v, want %q", command, got, errOutOfMemory)
		}
	}
	for _, command := range []string{"SET new " + big + " EX 100", "SETEX new 100 " + big, "PSETEX new 100000 " + big} {
		if got := c.do(command); got != errOutOfMemory {
			t.Errorf("%.20s... = %#v, want %q", command, got, errOutOfMemory)
		}
	}
	for _, s := range []step{
		{"EXISTS new", int64(0)}, {"INCR n", int64(2)}, {"EXPIRE key0 100", int64(1)}, {"STRLEN key0", int64(len(big))},
		{"DEL key0 key1", int64(2)}, {"SET new " + big, "OK"}, {"DBSIZE", int64(n)},
		{"CONFIG GET maxmemory maxmemory-policy", list{"maxmemory", "1048576", "maxmemory-policy", "noeviction"}},
	} {
		if got := c.do(s.command); !reflect.DeepEqual(got, s.want) {
			t.Errorf("%.40s = %#v, want %#v", s.command, got, s.want)
		}
	}
}

func TestMemoryLimit_Eviction(t *testing.T) {
	h := setupWithMemoryLimit(t, "")
	defer h.close()
	c := h.connect()
	defer c.Close()
	big := strings.Repeat("x", 10_000)
	for i := range 300 {
		if got := c.do(fmt.Sprintf("SET key%d %s", i, big)); got != "OK" {
			t.Fatalf("SET = %#v", got)
		}
	}
	keys, _ := c.do("DBSIZE").(int64)
	if keys < 80 || keys > 110 {
		t.Errorf("%d keys of 10 KB with a limit of 1 MB", keys)
	}
	c.send(string(resp.AppendCommand(nil, "SET", "big", strings.Repeat("x", 1<<20))))
	if got := c.reply(); got != errOutOfMemory {
		t.Errorf("SET with a value over the limit = %#v", got)
	}

	used := h.engine.Memory().Used
	info, _ := c.do("INFO").(string)
	for _, line := range []string{
		"# Memory", fmt.Sprintf("used_memory:%d", used), "maxmemory:1048576", "maxmemory_human:1.00M",
		"maxmemory_policy:allkeys-lru", fmt.Sprintf("evicted_keys:%d", 300-keys),
	} {
		if !strings.Contains(info, line+"\r\n") {
			t.Errorf("INFO has no line %q:\n%s", line, info)
		}
	}
	stats, _ := c.do("STATS").(list)
	if want := (list{"memory", used, "memory_limit", int64(1 << 20), "evicted", 300 - keys}); len(stats) < 10 || !reflect.DeepEqual(stats[4:10], want) {
		t.Errorf("STATS = %#v, want it to contain %#v", stats, want)
	}
}

func TestHumanSize(t *testing.T) {
	for n, want := range map[int64]string{0: "0B", 1023: "1023B", 1024: "1.00K", 1536: "1.50K", 1 << 20: "1.00M", 5 << 29: "2.50G", 1 << 62: "4.00E"} {
		if got := humanSize(n); got != want {
			t.Errorf("humanSize(%d) = %s, want %s", n, got, want)
		}
	}
}
