// internal/legacy/wal.go
package legacy

import (
	"bufio"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"log"
	"os"
	"strconv"
	"strings"

	"github.com/lofoneh/kvlite/internal/record"
)

// loadWAL reads a text WAL. Each line is one record:
//
//	timestamp|op|key|value|expires_at|checksum\n
func loadWAL(path string, apply func(record.Op) error) error {
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()

	reader := bufio.NewReaderSize(file, 64*1024)
	for lineNum := 1; ; lineNum++ {
		line, err := reader.ReadString('\n')
		if err == io.EOF {
			// Records end in '\n', so this one was cut short by a crash
			if line != "" {
				log.Printf("Ignoring an incomplete final record in %s", path)
			}
			return nil
		}
		if err != nil {
			return err
		}
		if strings.TrimSpace(line) == "" {
			continue
		}

		op, err := decodeLine(line)
		if err != nil {
			return fmt.Errorf("line %d: %w", lineNum, err)
		}
		if err := apply(op); err != nil {
			return err
		}
	}
}

func decodeLine(line string) (record.Op, error) {
	fields := splitFields(strings.TrimSpace(line))
	if len(fields) == 5 {
		return record.Op{}, errors.New("this WAL was written before kvlite 0.5 and has no expiry field; " +
			"open it with kvlite 0.4 and re-enter the data, or remove it to start fresh")
	}
	if len(fields) != 6 {
		return record.Op{}, fmt.Errorf("invalid record: expected 6 fields, got %d", len(fields))
	}

	timestamp, name := fields[0], fields[1]
	key, value := unescape(fields[2]), unescape(fields[3])
	expiresAt, err := strconv.ParseInt(fields[4], 10, 64)
	if err != nil {
		return record.Op{}, fmt.Errorf("invalid expiry: %w", err)
	}
	want, err := strconv.ParseUint(fields[5], 10, 32)
	if err != nil {
		return record.Op{}, fmt.Errorf("invalid checksum: %w", err)
	}
	if got := checksum(timestamp, name, key, value, fields[4]); uint32(want) != got {
		return record.Op{}, fmt.Errorf("checksum mismatch: expected %d, got %d", want, got)
	}

	op := record.Op{Key: key, Value: value, ExpiresAt: expiresAt}
	switch name {
	case "SET":
		op.Kind = record.Set
	case "DELETE":
		op.Kind = record.Delete
	case "CLEAR":
		op.Kind = record.Clear
	default:
		return record.Op{}, fmt.Errorf("invalid operation: %s", name)
	}
	return op, nil
}

func checksum(timestamp, name, key, value, expiresAt string) uint32 {
	return crc32.ChecksumIEEE([]byte(strings.Join([]string{timestamp, name, key, value, expiresAt}, "|")))
}

// unescape reverses the escaping of `\`, `|` and newlines. It must be a single
// left-to-right pass: replacing one sequence at a time would read the second
// backslash of an escaped `\\` followed by n as a newline.
func unescape(s string) string {
	if !strings.Contains(s, "\\") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 == len(s) {
			b.WriteByte(s[i])
			continue
		}
		i++
		if s[i] == 'n' {
			b.WriteByte('\n')
		} else {
			b.WriteByte(s[i]) // `\\` or `\|`
		}
	}
	return b.String()
}

// splitFields splits a line at every | that isn't escaped
func splitFields(line string) []string {
	var fields []string
	start := 0
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '\\':
			i++ // skip the escaped character
		case '|':
			fields = append(fields, line[start:i])
			start = i + 1
		}
	}
	return append(fields, line[start:])
}
