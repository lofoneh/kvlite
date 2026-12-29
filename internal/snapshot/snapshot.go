// Package snapshot stores the full contents of the store at one point in time.
//
// A snapshot is a header followed by frames of Set operations (see package
// record). The header, with little-endian integers, is:
//
//	magic     8 bytes  "KVLSNP" 0x00, format version
//	WAL       uint64   first WAL segment with changes made after the snapshot
//	keys      uint64   number of keys that follow
//	created   int64    Unix nanoseconds
//	checksum  uint32   CRC-32C of the fields above
package snapshot

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"os"
	"path/filepath"
	"time"

	"github.com/lofoneh/kvlite/internal/fsutil"
	"github.com/lofoneh/kvlite/internal/record"
)

const (
	fileName = "kvlite.snap"
	tempName = fileName + ".tmp"

	magic      = "KVLSNP\x00\x03"
	headerSize = 36

	// batchSize is roughly how much data goes into one frame. Batching keeps
	// the overhead per key small.
	batchSize = 64 * 1024
)

// Info describes a snapshot
type Info struct {
	WALSeq    uint64 // First WAL segment to replay on top of the snapshot
	Keys      int
	CreatedAt time.Time
}

// Write replaces the snapshot in dir. ops must yield exactly info.Keys Set
// operations. The old snapshot stays in place until the new one is complete
// and on disk, so a crash at any point leaves one of the two.
func Write(dir string, info Info, ops iter.Seq[record.Op]) (err error) {
	temp := filepath.Join(dir, tempName)
	file, err := os.OpenFile(temp, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return fmt.Errorf("failed to create snapshot: %w", err)
	}
	defer func() {
		if err != nil {
			file.Close()
			os.Remove(temp)
			err = fmt.Errorf("failed to write snapshot: %w", err)
		}
	}()

	w := bufio.NewWriterSize(file, 256*1024)
	if _, err := w.Write(encodeHeader(info)); err != nil {
		return err
	}

	var (
		keys, size int
		batch      []record.Op
		buf        []byte
	)
	flush := func() error {
		var err error
		if buf, err = record.AppendFrame(buf[:0], batch...); err != nil {
			return err
		}
		batch, size = batch[:0], 0
		_, err = w.Write(buf)
		return err
	}
	for op := range ops {
		keys++
		// Flush first if op doesn't fit, so large values get their own frame
		if n := op.EncodedSize(); size > 0 && size+n > batchSize {
			if err := flush(); err != nil {
				return err
			}
		}
		batch = append(batch, op)
		size += op.EncodedSize()
	}
	if len(batch) > 0 {
		if err := flush(); err != nil {
			return err
		}
	}
	if keys != info.Keys {
		return fmt.Errorf("got %d keys, expected %d", keys, info.Keys)
	}

	if err := w.Flush(); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(temp, filepath.Join(dir, fileName)); err != nil {
		return err
	}
	return fsutil.SyncDir(dir)
}

// Load passes every key in the snapshot to apply as a Set operation, expired
// or not. It returns nil if there is no snapshot. Snapshots are only put in
// place once complete, so any damage is an error.
func Load(dir string, apply func(record.Op) error) (*Info, error) {
	// Left behind if a crash interrupted Write
	if err := os.Remove(filepath.Join(dir, tempName)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("failed to remove unfinished snapshot: %w", err)
	}

	path := filepath.Join(dir, fileName)
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to open snapshot: %w", err)
	}
	defer file.Close()

	info, err := load(file, apply)
	if err != nil {
		return nil, fmt.Errorf("failed to load snapshot %s: %w", path, err)
	}
	return info, nil
}

func load(file *os.File, apply func(record.Op) error) (*Info, error) {
	stat, err := file.Stat()
	if err != nil {
		return nil, err
	}
	header := make([]byte, headerSize)
	if _, err := io.ReadFull(file, header); err != nil {
		return nil, fmt.Errorf("reading header: %w", err)
	}
	info, err := decodeHeader(header)
	if err != nil {
		return nil, err
	}

	keys := 0
	r := record.NewReader(file, headerSize, stat.Size())
	for {
		ops, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		for _, op := range ops {
			if err := apply(op); err != nil {
				return nil, err
			}
		}
		keys += len(ops)
	}
	if keys != info.Keys {
		return nil, fmt.Errorf("found %d keys, expected %d", keys, info.Keys)
	}
	return info, nil
}

func encodeHeader(info Info) []byte {
	b := append(make([]byte, 0, headerSize), magic...)
	b = binary.LittleEndian.AppendUint64(b, info.WALSeq)
	b = binary.LittleEndian.AppendUint64(b, uint64(info.Keys))
	b = binary.LittleEndian.AppendUint64(b, uint64(info.CreatedAt.UnixNano()))
	return binary.LittleEndian.AppendUint32(b, record.Checksum(b))
}

func decodeHeader(b []byte) (*Info, error) {
	if string(b[:7]) != magic[:7] {
		return nil, errors.New("not a kvlite snapshot")
	}
	if b[7] != magic[7] {
		return nil, fmt.Errorf("unsupported format version %d (this version reads %d)", b[7], magic[7])
	}
	if binary.LittleEndian.Uint32(b[32:]) != record.Checksum(b[:32]) {
		return nil, errors.New("bad header checksum")
	}
	return &Info{
		WALSeq:    binary.LittleEndian.Uint64(b[8:]),
		Keys:      int(binary.LittleEndian.Uint64(b[16:])),
		CreatedAt: time.Unix(0, int64(binary.LittleEndian.Uint64(b[24:]))),
	}, nil
}
