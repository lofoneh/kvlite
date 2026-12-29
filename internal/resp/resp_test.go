// internal/resp/resp_test.go
package resp

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
)

// readCommands reads until the first error, which is io.EOF for valid input
func readCommands(r io.Reader) ([][]string, error) {
	reader := NewReader(r)
	var all [][]string
	for {
		args, err := reader.ReadCommand()
		if err != nil {
			return all, err
		}
		all = append(all, slices.Clone(args))
	}
}

func TestReadCommand(t *testing.T) {
	big := strings.Repeat("x", 3*bufferSize)
	atLimit := strings.Repeat("y", bufferSize)
	tests := map[string]struct {
		input string
		want  [][]string
	}{
		"array":            {"*2\r\n$3\r\nGET\r\n$1\r\nk\r\n", [][]string{{"GET", "k"}}},
		"empty argument":   {"*2\r\n$3\r\nGET\r\n$0\r\n\r\n", [][]string{{"GET", ""}}},
		"binary":           {"*2\r\n$1\r\n\xff\r\n$4\r\n\r\n\x00*\r\n", [][]string{{"\xff", "\r\n\x00*"}}},
		"pipelined":        {"*1\r\n$4\r\nPING\r\n*1\r\n$4\r\nQUIT\r\n", [][]string{{"PING"}, {"QUIT"}}},
		"larger than buf":  {fmt.Sprintf("*2\r\n$%d\r\n%s\r\n$1\r\nz\r\n", len(big), big), [][]string{{big, "z"}}},
		"as large as buf":  {fmt.Sprintf("*2\r\n$%d\r\n%s\r\n$1\r\nz\r\n", len(atLimit), atLimit), [][]string{{atLimit, "z"}}},
		"empty and null":   {"*0\r\n*-1\r\n\r\n  \r\nPING\r\n", [][]string{{"PING"}}},
		"inline":           {"SET k v\r\nGET  k \n", [][]string{{"SET", "k", "v"}, {"GET", "k"}}},
		"inline and array": {"PING\n*1\r\n$4\r\nPING\r\n", [][]string{{"PING"}, {"PING"}}},
		"double quotes":    {`SET k "a  b\n\"\x41\\\q"` + "\n", [][]string{{"SET", "k", "a  b\n\"A\\q"}}},
		"single quotes":    {`SET k 'a "b" \' \n'` + "\n", [][]string{{"SET", "k", `a "b" ' \n`}}},
		"empty quotes":     {`SET k ""` + "\n", [][]string{{"SET", "k", ""}}},
		"backslash":        {`SET k C:\new` + "\n", [][]string{{"SET", "k", `C:\new`}}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			for _, r := range []io.Reader{strings.NewReader(tt.input), iotest.OneByteReader(strings.NewReader(tt.input))} {
				got, err := readCommands(r)
				if err != io.EOF || !reflect.DeepEqual(got, tt.want) {
					t.Errorf("got %.200q, %v\nwant %.200q", got, err, tt.want)
				}
			}
		})
	}
}

func TestReadCommand_ProtocolErrors(t *testing.T) {
	for _, input := range []string{
		"*x\r\n", "*\r\n", "*+1\r\n", "*-2\r\n", "*1048577\r\n", "*99999999999999999999999\r\n",
		"*1\r\nPING\r\n", "*1\r\n:1\r\n",
		"*1\r\n$-1\r\n", "*1\r\n$x\r\n", "*1\r\n$\r\n", "*1\r\n$67108865\r\n",
		"*1\r\n$2\r\nPING\r\n",
		`GET "k` + "\n", `GET 'k` + "\n", `GET "k"x` + "\n", `GET "k\` + "\n",
		strings.Repeat("a", bufferSize+1),
		"*" + strings.Repeat("1", bufferSize+1),
	} {
		_, err := readCommands(strings.NewReader(input))
		var perr ProtocolError
		if !errors.As(err, &perr) {
			t.Errorf("%.40q: err = %v, want a protocol error", input, err)
		}
	}
}

func TestReadCommand_CutOff(t *testing.T) {
	full := "*2\r\n$3\r\nGET\r\n$1\r\nk\r\n"
	for i := 1; i < len(full); i++ {
		if got, err := readCommands(strings.NewReader(full[:i])); err != io.ErrUnexpectedEOF || got != nil {
			t.Errorf("%q: got %q, %v; want ErrUnexpectedEOF", full[:i], got, err)
		}
	}
}

// A client can announce far more data than it sends
func TestReadCommand_MemoryFollowsReceivedData(t *testing.T) {
	for _, input := range []string{"*1048576\r\n$1\r\na\r\n", "*1\r\n$67108000\r\nabc"} {
		allocs := testing.Benchmark(func(b *testing.B) {
			for b.Loop() {
				_, _ = readCommands(strings.NewReader(input))
			}
		}).AllocedBytesPerOp()
		if allocs > 200_000 {
			t.Errorf("%q: allocated %d bytes", input, allocs)
		}
	}

	// Many tiny arguments are limited by their overhead, not just their size
	input := "*1048576\r\n" + strings.Repeat("$64\r\n"+strings.Repeat("a", 64)+"\r\n", 1<<20)
	if _, err := readCommands(strings.NewReader(input)); err != ProtocolError("command is too large") {
		t.Errorf("err = %v, want command is too large", err)
	}
}

func TestReplies(t *testing.T) {
	var w Writer
	w.Simple("OK")
	w.Error("ERR bad\r\n+OK")
	w.Int(-5)
	w.Bulk("a\r\nb\xff")
	w.Bulk("")
	w.Null()
	w.Array(2)
	w.Strings([]string{"x", "y"})
	w.Array(0)

	const wire = "+OK\r\n-ERR bad  +OK\r\n:-5\r\n$5\r\na\r\nb\xff\r\n$0\r\n\r\n$-1\r\n*2\r\n*2\r\n$1\r\nx\r\n$1\r\ny\r\n*0\r\n"
	if string(w.Bytes()) != wire {
		t.Errorf("wrote %q\nwant  %q", w.Bytes(), wire)
	}

	r := NewReader(iotest.OneByteReader(strings.NewReader(wire)))
	for _, want := range []any{"OK", Error("ERR bad  +OK"), int64(-5), "a\r\nb\xff", "", nil,
		[]any{[]any{"x", "y"}, []any{}}} {
		if got, err := r.ReadReply(); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("read %#v, %v; want %#v", got, err, want)
		}
	}
	if _, err := r.ReadReply(); err != io.ErrUnexpectedEOF {
		t.Errorf("at the end: err = %v, want ErrUnexpectedEOF", err)
	}
}

func TestReadReply_ProtocolErrors(t *testing.T) {
	for _, input := range []string{"hello\r\n", ":x\r\n", "$x\r\n", "$1\r\nabc\r\n",
		"+" + strings.Repeat("a", bufferSize) + "\r\n", strings.Repeat("*1\r\n", 100)} {
		_, err := NewReader(strings.NewReader(input)).ReadReply()
		var perr ProtocolError
		if !errors.As(err, &perr) {
			t.Errorf("%.40q: err = %v, want a protocol error", input, err)
		}
	}
}

// Anything ReadCommand accepts must mean the same when sent as an array
func FuzzReadCommand(f *testing.F) {
	for _, s := range []string{"*2\r\n$3\r\nGET\r\n$1\r\nk\r\n", "SET k \"a\\x00\" 'b'\r\n", "*-1\r\n*1\r\n$0\r\n\r\n", "*1\r\n$3\r\nab"} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		commands, err := readCommands(bytes.NewReader(data))
		if err == nil {
			t.Fatal("reading ended without an error")
		}
		var encoded []byte
		for _, c := range commands {
			encoded = AppendCommand(encoded, c[0], c[1:]...)
		}
		if again, err := readCommands(bytes.NewReader(encoded)); err != io.EOF || !reflect.DeepEqual(again, commands) {
			t.Fatalf("got %q, %v after encoding %q", again, err, commands)
		}
		_, _ = NewReader(bytes.NewReader(data)).ReadReply() // must not panic
	})
}

func BenchmarkReadCommand(b *testing.B) {
	input := AppendCommand(nil, "SET", "user:1000", "some value")
	src := bytes.NewReader(nil)
	r := NewReader(src)
	b.ReportAllocs()
	for b.Loop() {
		src.Reset(input)
		if _, err := r.ReadCommand(); err != nil {
			b.Fatal(err)
		}
	}
}
