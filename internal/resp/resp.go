// Package resp implements RESP, the protocol used by Redis clients. Replies can
// be written in version 2 or 3 of the protocol, and are read in version 2.
//
// A command is an array of bulk strings, which can hold any bytes:
//
//	*2\r\n$3\r\nGET\r\n$4\r\nname\r\n
//
// The server also accepts "inline" commands, a line of text such as
// "GET name", so it can be used from netcat or telnet.
package resp

import (
	"bufio"
	"errors"
	"io"
	"strconv"
	"strings"
)

const (
	// MaxCommandSize limits the total size of a command's arguments
	MaxCommandSize = 64 << 20

	// MaxArgs limits the number of arguments in a command
	MaxArgs = 1 << 20

	// bufferSize is also the longest inline command
	bufferSize = 16 << 10

	// argOverhead is counted for each argument in addition to its contents, so
	// that a command made of many tiny arguments can't use far more memory
	// than MaxCommandSize.
	argOverhead = 16

	// maxDepth limits how deeply arrays in replies can be nested
	maxDepth = 16
)

// ProtocolError means the other side sent something that isn't RESP. The
// connection can't be used any more, since there is no telling where the next
// message starts.
type ProtocolError string

func (e ProtocolError) Error() string { return "Protocol error: " + string(e) }

// Error is an error reply. By convention it starts with a code in capitals.
type Error string

func (e Error) Error() string { return string(e) }

// Reader reads commands or replies
type Reader struct {
	r    *bufio.Reader
	args []string

	// Limits for commands
	maxSize, maxArgs int
}

// NewReader returns a Reader that reads from r
func NewReader(r io.Reader) *Reader {
	return &Reader{r: bufio.NewReaderSize(r, bufferSize), maxSize: MaxCommandSize, maxArgs: MaxArgs}
}

// SetLimits changes the largest size and number of arguments of a command from
// the defaults, MaxCommandSize and MaxArgs.
func (r *Reader) SetLimits(size, args int) {
	r.maxSize, r.maxArgs = size, args
}

// Buffered returns the number of bytes that were received but not read yet
func (r *Reader) Buffered() int {
	return r.r.Buffered()
}

// ReadCommand returns the next command and its arguments. The slice is only
// valid until the following call. It returns io.EOF if the connection was
// closed between commands, and a ProtocolError for invalid input.
func (r *Reader) ReadCommand() ([]string, error) {
	// Don't keep the last command's data in memory while waiting
	clear(r.args)
	if r.args = r.args[:0]; cap(r.args) > 1024 {
		r.args = nil
	}

	for len(r.args) == 0 { // empty commands are skipped
		first, err := r.r.ReadByte()
		if err != nil {
			return nil, err
		}
		if first == '*' {
			err = r.readArray()
		} else {
			_ = r.r.UnreadByte() // can't fail after ReadByte
			err = r.readInline()
		}
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		if err != nil {
			return nil, err
		}
	}
	return r.args, nil
}

func (r *Reader) readArray() error {
	count, err := r.readLength("invalid multibulk length", r.maxArgs)
	if err != nil {
		return err
	}
	size := 0
	for range count {
		prefix, err := r.r.ReadByte()
		if err != nil {
			return err
		}
		if prefix != '$' {
			return ProtocolError("expected '$', got " + strconv.QuoteToASCII(string(rune(prefix))))
		}
		n, err := r.readLength("invalid bulk length", r.maxSize)
		if err != nil {
			return err
		}
		if n < 0 {
			return ProtocolError("invalid bulk length")
		}
		if size += n + argOverhead; size > r.maxSize {
			return ProtocolError("command is too large")
		}
		arg, err := r.readBulk(n)
		if err != nil {
			return err
		}
		r.args = append(r.args, arg)
	}
	return nil
}

func (r *Reader) readInline() error {
	line, err := r.readLine()
	if err == bufio.ErrBufferFull {
		return ProtocolError("too big inline request")
	}
	if err != nil {
		return err
	}
	var ok bool
	if r.args, ok = splitInline(r.args, line); !ok {
		return ProtocolError("unbalanced quotes in request")
	}
	return nil
}

// readLine returns the next line without its line break. The result is only
// valid until the next read.
func (r *Reader) readLine() ([]byte, error) {
	line, err := r.r.ReadSlice('\n')
	if err != nil {
		return nil, err
	}
	line = line[:len(line)-1]
	if n := len(line); n > 0 && line[n-1] == '\r' {
		line = line[:n-1]
	}
	return line, nil
}

// readLength reads the rest of a line that holds a length of at most limit, or
// -1, which stands for a null value.
func (r *Reader) readLength(problem string, limit int) (int, error) {
	line, err := r.readLine()
	if err == bufio.ErrBufferFull {
		return 0, ProtocolError(problem)
	}
	if err != nil {
		return 0, err
	}
	if string(line) == "-1" {
		return -1, nil
	}
	if len(line) == 0 {
		return 0, ProtocolError(problem)
	}
	n := 0
	for _, c := range line {
		if c < '0' || c > '9' {
			return 0, ProtocolError(problem)
		}
		if n = n*10 + int(c-'0'); n > limit {
			return 0, ProtocolError(problem)
		}
	}
	return n, nil
}

// readBulk reads n bytes and the line break after them
func (r *Reader) readBulk(n int) (string, error) {
	var s string
	if n <= bufferSize {
		b, err := r.r.Peek(n)
		if err != nil {
			return "", err
		}
		s = string(b)
		_, _ = r.r.Discard(n) // can't fail after Peek
	} else {
		// Memory grows as data arrives: n is only what the other side claims
		var b strings.Builder
		if _, err := io.CopyN(&b, r.r, int64(n)); err != nil {
			return "", err
		}
		s = b.String()
	}

	end, err := r.r.Peek(2)
	if err != nil {
		return "", err
	}
	if string(end) != "\r\n" {
		return "", ProtocolError("bulk string is longer than announced")
	}
	_, _ = r.r.Discard(2)
	return s, nil
}

// ReadReply returns a server's reply as a string, an int64, nil, an Error, or
// a []any of these.
func (r *Reader) ReadReply() (any, error) {
	reply, err := r.readReply(0)
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return reply, err
}

func (r *Reader) readReply(depth int) (any, error) {
	kind, err := r.r.ReadByte()
	if err != nil {
		return nil, err
	}
	switch kind {
	case '+', '-', ':':
		line, err := r.readLine()
		if err == bufio.ErrBufferFull {
			return nil, ProtocolError("reply line is too long")
		}
		if err != nil {
			return nil, err
		}
		switch kind {
		case '+':
			return string(line), nil
		case '-':
			return Error(line), nil
		}
		n, err := strconv.ParseInt(string(line), 10, 64)
		if err != nil {
			return nil, ProtocolError("invalid integer")
		}
		return n, nil

	case '$':
		// Values can grow past MaxCommandSize with APPEND
		n, err := r.readLength("invalid bulk length", 1<<30)
		if err != nil || n < 0 {
			return nil, err
		}
		return r.readBulk(n)

	case '*':
		n, err := r.readLength("invalid array length", 1<<30)
		if err != nil || n < 0 {
			return nil, err
		}
		if depth == maxDepth {
			return nil, ProtocolError("arrays are nested too deeply")
		}
		items := make([]any, 0, min(n, 1024))
		for range n {
			item, err := r.readReply(depth + 1)
			if err != nil {
				return nil, err
			}
			items = append(items, item)
		}
		return items, nil

	default:
		return nil, ProtocolError("unexpected reply type " + strconv.QuoteToASCII(string(rune(kind))))
	}
}

// AppendCommand appends a command to dst
func AppendCommand(dst []byte, name string, args ...string) []byte {
	w := Writer{buf: dst}
	w.Array(1 + len(args))
	w.Bulk(name)
	for _, arg := range args {
		w.Bulk(arg)
	}
	return w.buf
}

// Writer collects replies. The zero value is ready to use.
type Writer struct {
	buf []byte

	// RESP3 selects version 3 of the protocol, which has its own types for
	// missing values and maps.
	RESP3 bool
}

// Bytes returns what has been written since the last Reset
func (w *Writer) Bytes() []byte { return w.buf }

// Len returns the number of bytes written since the last Reset
func (w *Writer) Len() int { return len(w.buf) }

// Reset empties the writer
func (w *Writer) Reset() {
	if w.buf = w.buf[:0]; cap(w.buf) > 4*bufferSize {
		w.buf = nil // don't keep the memory of one large reply
	}
}

func (w *Writer) header(kind byte, n int64) {
	w.buf = append(w.buf, kind)
	w.buf = strconv.AppendInt(w.buf, n, 10)
	w.buf = append(w.buf, '\r', '\n')
}

// Simple writes a short status such as OK. It must not contain line breaks.
func (w *Writer) Simple(s string) {
	w.buf = append(w.buf, '+')
	w.buf = append(w.buf, s...)
	w.buf = append(w.buf, '\r', '\n')
}

// Error writes an error. Line breaks, which may come from user input, are
// replaced, because they would end the reply early.
func (w *Writer) Error(e Error) {
	w.buf = append(w.buf, '-')
	start := len(w.buf)
	w.buf = append(w.buf, e...)
	for i, c := range w.buf[start:] {
		if c == '\r' || c == '\n' {
			w.buf[start+i] = ' '
		}
	}
	w.buf = append(w.buf, '\r', '\n')
}

// Int writes an integer
func (w *Writer) Int(n int64) { w.header(':', n) }

// Bulk writes a string that can contain any bytes
func (w *Writer) Bulk(s string) {
	w.header('$', int64(len(s)))
	w.buf = append(w.buf, s...)
	w.buf = append(w.buf, '\r', '\n')
}

// Null writes a missing value
func (w *Writer) Null() {
	if w.RESP3 {
		w.buf = append(w.buf, "_\r\n"...)
	} else {
		w.buf = append(w.buf, "$-1\r\n"...)
	}
}

// Array starts an array. The n items must be written next.
func (w *Writer) Array(n int) { w.header('*', int64(n)) }

// Map starts a map. The n keys must be written next, each followed by its
// value. Version 2 has no maps, and uses an array with the same contents.
func (w *Writer) Map(n int) {
	if w.RESP3 {
		w.header('%', int64(n))
	} else {
		w.Array(2 * n)
	}
}

// Strings writes an array of strings
func (w *Writer) Strings(items []string) {
	w.Array(len(items))
	for _, s := range items {
		w.Bulk(s)
	}
}

var errUnbalanced = errors.New("unbalanced quotes")

// splitInline appends the words in line to args, using the same quoting rules
// as redis-cli: "..." understands escapes such as \n, \" and \xff, and '...'
// only \'. It returns false if a quote isn't closed, or is followed by
// something other than a space.
func splitInline(args []string, line []byte) ([]string, bool) {
	for {
		for len(line) > 0 && isSpace(line[0]) {
			line = line[1:]
		}
		if len(line) == 0 {
			return args, true
		}
		word, rest, err := nextWord(line)
		if err != nil {
			return args, false
		}
		args, line = append(args, word), rest
	}
}

func nextWord(line []byte) (word string, rest []byte, err error) {
	var b strings.Builder
	for i := 0; i < len(line); i++ {
		c := line[i]
		if isSpace(c) {
			return b.String(), line[i:], nil
		}
		if c != '"' && c != '\'' {
			b.WriteByte(c)
			continue
		}

		n, ok := unquote(&b, line[i:])
		if !ok {
			return "", nil, errUnbalanced
		}
		rest := line[i+n:]
		if len(rest) > 0 && !isSpace(rest[0]) {
			return "", nil, errUnbalanced
		}
		return b.String(), rest, nil
	}
	return b.String(), nil, nil
}

// unquote writes the contents of the quoted string at the start of s to b, and
// returns its length including the quotes.
func unquote(b *strings.Builder, s []byte) (int, bool) {
	quote := s[0]
	for i := 1; i < len(s); i++ {
		c := s[i]
		if c == quote {
			return i + 1, true
		}
		if c != '\\' || i+1 == len(s) {
			b.WriteByte(c)
			continue
		}
		next := s[i+1]
		if quote == '\'' {
			if next == '\'' {
				c = next
				i++
			}
			b.WriteByte(c)
			continue
		}
		if next == 'x' && i+3 < len(s) {
			if v, err := strconv.ParseUint(string(s[i+2:i+4]), 16, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		i++
		switch next {
		case 'n':
			next = '\n'
		case 'r':
			next = '\r'
		case 't':
			next = '\t'
		case 'b':
			next = '\b'
		case 'a':
			next = '\a'
		}
		b.WriteByte(next)
	}
	return 0, false
}

func isSpace(c byte) bool {
	return c == ' ' || c >= '\t' && c <= '\r'
}
