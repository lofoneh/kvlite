// pkg/client/framing_test.go
package client

import (
	"reflect"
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

func TestClient_MGetReturnsEveryValueInOrder(t *testing.T) {
	ts, c := newTestClient(t)
	defer ts.close()
	defer c.Close()

	_ = c.Set("a", "1")
	_ = c.Set("b", "two words")
	got, err := c.MGet([]string{"a", "missing", "b"})
	if err != nil {
		t.Fatalf("MGet: %v", err)
	}
	if want := []string{"1", "(nil)", "two words"}; !reflect.DeepEqual(got, want) {
		t.Errorf("MGet = %q, want %q", got, want)
	}

	// The pooled connection must not hand leftovers to the next command.
	if v, err := c.Get("a"); err != nil || v != "1" {
		t.Errorf("Get after MGet = %q, %v; want 1", v, err)
	}
	if got, err := c.MGet(nil); err != nil || len(got) != 0 {
		t.Errorf("MGet(nil) = %q, %v; want empty", got, err)
	}
}

func TestPool_DoesNotReuseConnectionWithUnreadReply(t *testing.T) {
	ts, c := newTestClient(t)
	defer ts.close()
	defer c.Close()
	_ = c.MSet(map[string]string{"a": "1", "b": "2", "c": "3"})

	conn, err := c.pool.Get()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Do("KEYS", "*"); err != nil { // reads 1 of 3 lines
		t.Fatal(err)
	}
	conn.Close()

	if v, err := c.Get("a"); err != nil || v != "1" {
		t.Errorf("Get after a partly read reply = %q, %v; want 1", v, err)
	}
}

func TestClient_RejectsNewlineInjection(t *testing.T) {
	ts, c := newTestClient(t)
	defer ts.close()
	defer c.Close()
	_ = c.Set("victim", "safe")

	if err := c.Set("k", "x\nCLEAR"); err == nil {
		t.Error("Set accepted a value containing a newline")
	}
	if _, err := c.Get("k\nCLEAR"); err == nil {
		t.Error("Get accepted a key containing a newline")
	}
	if v, err := c.Get("victim"); err != nil || v != "safe" {
		t.Errorf("victim = %q, %v; an injected command ran", v, err)
	}
}

func TestClient_RejectsArgumentsThatWouldSplit(t *testing.T) {
	ts, c := newTestClient(t)
	defer ts.close()
	defer c.Close()
	_ = c.Set("a", "keep")

	if err := c.Delete("a b"); err == nil {
		t.Error("Delete accepted a key with a space")
	}
	if v, _ := c.Get("a"); v != "keep" {
		t.Error(`Delete("a b") removed key "a"`)
	}
	if err := c.Set("", "v"); err == nil {
		t.Error("Set accepted an empty key")
	}
	if _, err := c.MGet([]string{"a", "x y"}); err == nil {
		t.Error("MGet accepted a key with a space")
	}
	// Two values with one space each still add up to an even argument count,
	// so the server would store the wrong pairs and report success.
	if err := c.MSet(map[string]string{"p": "1 2", "q": "3 4"}); err == nil {
		t.Error("MSet accepted values with spaces")
	}
}
