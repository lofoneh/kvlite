// Package wal implements the write-ahead log.
//
// The log is split into numbered segment files. New records go to the last
// one. Compaction starts a new segment, writes a snapshot of everything before
// it, and then removes the older segments.
//
// A segment is a header followed by frames (see package record). The header is
// the magic "KVLWAL" 0x00, a format version byte, and the segment number as a
// little-endian uint64.
package wal

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/lofoneh/kvlite/internal/fsutil"
	"github.com/lofoneh/kvlite/internal/record"
)

const (
	magic      = "KVLWAL\x00\x03"
	headerSize = 16

	// maxRetainedBuffer limits the memory kept after writing a large record
	maxRetainedBuffer = 1 << 20
)

// Options for opening a WAL
type Options struct {
	Dir      string
	FirstSeq uint64 // First segment to read; older ones are already in a snapshot
	SyncMode bool   // Flush to disk after every write (slower but safer)
}

type segment struct {
	seq     uint64
	size    int64
	records int64
}

// WAL is an open write-ahead log. It is safe for concurrent use.
type WAL struct {
	dir      string
	syncMode bool

	// syncMu is held while flushing or replacing the current file. It lets
	// Sync flush without holding mu, so writes can continue meanwhile.
	// Lock order: syncMu, then mu.
	syncMu sync.Mutex

	mu       sync.Mutex
	file     *os.File
	segments []segment // oldest first; the last one is being written to
	buf      []byte
	err      error // set when the log can't be trusted any more
}

// segmentPath returns the path of a segment. Numbers are zero-padded so files
// sort in order.
func segmentPath(dir string, seq uint64) string {
	return filepath.Join(dir, fmt.Sprintf("kvlite-%010d.wal", seq))
}

// listSegments returns the numbers of all segments in dir, in order
func listSegments(dir string) ([]uint64, error) {
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("failed to read WAL directory: %w", err)
	}
	var seqs []uint64
	for _, f := range files {
		var seq uint64
		if _, err := fmt.Sscanf(f.Name(), "kvlite-%d.wal", &seq); err != nil {
			continue
		}
		if f.Name() == filepath.Base(segmentPath(dir, seq)) {
			seqs = append(seqs, seq)
		}
	}
	slices.Sort(seqs)
	return seqs, nil
}

// Exists reports whether dir contains any WAL segments
func Exists(dir string) (bool, error) {
	seqs, err := listSegments(dir)
	return len(seqs) > 0, err
}

// Open reads the log in opts.Dir, passes every operation to apply in order,
// and returns the log ready for writing. If the last record was cut short by a
// crash, it is removed. Any other damage is an error.
func Open(opts Options, apply func(record.Op) error) (*WAL, error) {
	seqs, err := listSegments(opts.Dir)
	if err != nil {
		return nil, err
	}

	// Compaction was interrupted after the snapshot was saved
	for len(seqs) > 0 && seqs[0] < opts.FirstSeq {
		if err := os.Remove(segmentPath(opts.Dir, seqs[0])); err != nil {
			return nil, fmt.Errorf("failed to remove old WAL segment: %w", err)
		}
		seqs = seqs[1:]
	}

	// Only a new log may start empty. Otherwise the segment was created before
	// the snapshot that refers to it.
	if len(seqs) == 0 && opts.FirstSeq == 1 {
		file, err := createSegment(opts.Dir, 1)
		if err != nil {
			return nil, err
		}
		return newWAL(opts, file, []segment{{seq: 1, size: headerSize}}), nil
	}
	for i := range max(len(seqs), 1) {
		want := opts.FirstSeq + uint64(i)
		if i >= len(seqs) || seqs[i] != want {
			return nil, fmt.Errorf("WAL segment %s is missing; starting without it would lose data",
				segmentPath(opts.Dir, want))
		}
	}

	segments := make([]segment, len(seqs))
	for i, seq := range seqs {
		if segments[i], err = readSegment(opts.Dir, seq, i == len(seqs)-1, apply); err != nil {
			return nil, err
		}
	}

	path := segmentPath(opts.Dir, seqs[len(seqs)-1])
	file, err := os.OpenFile(path, os.O_RDWR, 0644)
	if err != nil {
		return nil, fmt.Errorf("failed to open WAL: %w", err)
	}
	return newWAL(opts, file, segments), nil
}

func newWAL(opts Options, file *os.File, segments []segment) *WAL {
	return &WAL{dir: opts.Dir, syncMode: opts.SyncMode, file: file, segments: segments}
}

func encodeHeader(seq uint64) []byte {
	return binary.LittleEndian.AppendUint64([]byte(magic), seq)
}

// createSegment creates a segment, or replaces one that has no header yet, and
// makes sure it survives a power failure.
func createSegment(dir string, seq uint64) (*os.File, error) {
	file, err := os.OpenFile(segmentPath(dir, seq), os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		return nil, fmt.Errorf("failed to create WAL segment: %w", err)
	}
	_, err = file.Write(encodeHeader(seq))
	if err == nil {
		err = file.Sync()
	}
	if err == nil {
		err = fsutil.SyncDir(dir)
	}
	if err != nil {
		file.Close()
		err = errors.Join(err, os.Remove(segmentPath(dir, seq)))
		return nil, fmt.Errorf("failed to create WAL segment: %w", err)
	}
	return file, nil
}

// readSegment replays one segment. Only the last one can end in an incomplete
// record, because earlier ones were flushed before the next was created.
func readSegment(dir string, seq uint64, last bool, apply func(record.Op) error) (segment, error) {
	path := segmentPath(dir, seq)
	seg := segment{seq: seq, size: headerSize}

	file, err := os.OpenFile(path, os.O_RDWR, 0644)
	if err != nil {
		return seg, fmt.Errorf("failed to open WAL: %w", err)
	}
	defer file.Close()
	stat, err := file.Stat()
	if err != nil {
		return seg, fmt.Errorf("failed to open WAL: %w", err)
	}

	header := make([]byte, headerSize)
	n, err := io.ReadFull(file, header)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return seg, fmt.Errorf("failed to read %s: %w", path, err)
	}
	if string(header) != string(encodeHeader(seq)) {
		switch {
		case last && (n < headerSize || string(header) == string(make([]byte, headerSize))):
			// The crash happened while creating this segment
			f, err := createSegment(dir, seq)
			if err != nil {
				return seg, err
			}
			return seg, f.Close()
		case string(header[:7]) == magic[:7] && header[7] != magic[7]:
			return seg, fmt.Errorf("%s has unsupported format version %d (this version reads %d)", path, header[7], magic[7])
		default:
			return seg, fmt.Errorf("%s is not a valid WAL segment", path)
		}
	}

	r := record.NewReader(file, headerSize, stat.Size())
	for {
		ops, err := r.Next()
		if err == io.EOF {
			break
		}
		if errors.Is(err, record.ErrTorn) && last {
			log.Printf("Removing %d bytes from the end of %s: %v", stat.Size()-r.Offset(), path, err)
			if err := file.Truncate(r.Offset()); err != nil {
				return seg, fmt.Errorf("failed to remove incomplete WAL record: %w", err)
			}
			if err := file.Sync(); err != nil {
				return seg, fmt.Errorf("failed to remove incomplete WAL record: %w", err)
			}
			break
		}
		if err != nil {
			return seg, fmt.Errorf("failed to read %s: %w (truncating the file to %d bytes would drop this and everything after it)",
				path, err, r.Offset())
		}
		for _, op := range ops {
			if err := apply(op); err != nil {
				return seg, fmt.Errorf("failed to apply WAL record: %w", err)
			}
		}
		seg.records++
	}
	seg.size = r.Offset()
	return seg, nil
}

// fail marks the log as unusable. The caller must hold mu.
func (w *WAL) fail(err error) error {
	if w.err == nil {
		w.err = fmt.Errorf("WAL is disabled until restart: %w", err)
	}
	return w.err
}

// Append writes ops as a single record: after a crash, either all of them are
// recovered or none.
func (w *WAL) Append(ops ...record.Op) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return w.err
	}

	frame, err := record.AppendFrame(w.buf[:0], ops...)
	if err != nil {
		return err
	}
	if cap(frame) <= maxRetainedBuffer {
		w.buf = frame
	}

	seg := &w.segments[len(w.segments)-1]
	if _, err := w.file.WriteAt(frame, seg.size); err != nil {
		// Don't leave half a record for later ones to be written after
		if terr := w.file.Truncate(seg.size); terr != nil {
			return w.fail(errors.Join(err, terr))
		}
		return fmt.Errorf("failed to write to WAL: %w", err)
	}
	if w.syncMode {
		// After a failed flush the system may have dropped the data while
		// reporting success for the next flush, so there is no safe retry.
		if err := w.file.Sync(); err != nil {
			return w.fail(err)
		}
	}
	seg.size += int64(len(frame))
	seg.records++
	return nil
}

// Sync flushes everything written so far to disk. Writes can continue
// while it runs.
func (w *WAL) Sync() error {
	w.syncMu.Lock()
	defer w.syncMu.Unlock()

	w.mu.Lock()
	file, err := w.file, w.err
	w.mu.Unlock()
	if err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.fail(err)
	}
	return nil
}

// Rotate starts a new segment and returns its number. Everything written
// before is in older segments, which are flushed to disk first.
func (w *WAL) Rotate() (uint64, error) {
	w.syncMu.Lock()
	defer w.syncMu.Unlock()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return 0, w.err
	}

	if err := w.file.Sync(); err != nil {
		return 0, w.fail(err)
	}
	seq := w.segments[len(w.segments)-1].seq + 1
	file, err := createSegment(w.dir, seq)
	if err != nil {
		// Keep using the current segment, unless the new one couldn't be
		// removed. Then recovery would expect the current one to be complete.
		if _, serr := os.Lstat(segmentPath(w.dir, seq)); !errors.Is(serr, fs.ErrNotExist) {
			return 0, w.fail(err)
		}
		return 0, err
	}
	w.file.Close() // already flushed
	w.file = file
	w.segments = append(w.segments, segment{seq: seq, size: headerSize})
	return seq, nil
}

// RemoveBefore deletes all segments older than seq
func (w *WAL) RemoveBefore(seq uint64) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	for len(w.segments) > 1 && w.segments[0].seq < seq {
		err := os.Remove(segmentPath(w.dir, w.segments[0].seq))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("failed to remove old WAL segment: %w", err)
		}
		w.segments = w.segments[1:]
	}
	return nil
}

// Close flushes the log to disk and closes it
func (w *WAL) Close() error {
	w.syncMu.Lock()
	defer w.syncMu.Unlock()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err == nil {
		if err := w.file.Sync(); err != nil {
			_ = w.fail(err)
		}
	}
	err := errors.Join(w.err, w.file.Close())
	w.err = errors.New("WAL is closed")
	return err
}

// Size returns the total size of the log in bytes
func (w *WAL) Size() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	var total int64
	for _, s := range w.segments {
		total += s.size
	}
	return total
}

// Records returns the number of records in the log
func (w *WAL) Records() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	var total int64
	for _, s := range w.segments {
		total += s.records
	}
	return total
}

// Err returns the reason the log stopped accepting writes, if it has
func (w *WAL) Err() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}
