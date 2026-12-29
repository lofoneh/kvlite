// Package record defines the binary format shared by the WAL and snapshots.
//
// Data is a sequence of frames. A frame holds one or more operations that take
// effect together, or not at all:
//
//	length      uint32  size of the payload in bytes
//	payload CRC uint32  CRC-32C of the payload
//	header CRC  uint32  CRC-32C of the two fields above
//	payload     one or more operations
//
// Each operation is a kind byte followed by its fields. Strings are a uvarint
// length and raw bytes, so keys and values can hold any data:
//
//	Set     key, value, expiry (uvarint, Unix nanoseconds, 0 = none)
//	Delete  key
//	Clear   (nothing)
//	Expire  key, expiry
//
// Fixed-size integers are little-endian.
package record

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
)

// Kind identifies an operation. The values are part of the file format.
type Kind byte

const (
	Set    Kind = 1
	Delete Kind = 2
	Clear  Kind = 3
	Expire Kind = 4
)

// Op is a single change to the store
type Op struct {
	Kind      Kind
	Key       string
	Value     string // Set only
	ExpiresAt int64  // Set and Expire; Unix nanoseconds, 0 means no expiration
}

const (
	headerSize = 12

	// MaxPayload is the largest payload of a single frame
	MaxPayload = 512 << 20
)

var (
	// ErrTooLarge is returned when operations don't fit in one frame
	ErrTooLarge = errors.New("record is too large")

	// ErrTorn means the data ends in a frame that was never completely
	// written, which is what a crash during a write leaves behind.
	ErrTorn = errors.New("incomplete final record")

	// ErrCorrupt means the data is damaged in a way an interrupted write
	// doesn't explain, so skipping it could lose intact records after it.
	ErrCorrupt = errors.New("corrupt record")
)

var crcTable = crc32.MakeTable(crc32.Castagnoli)

// Checksum returns the CRC-32C of b
func Checksum(b []byte) uint32 {
	return crc32.Checksum(b, crcTable)
}

// EncodedSize returns an upper bound for the encoded size of op
func (op Op) EncodedSize() int {
	return 1 + 3*binary.MaxVarintLen64 + len(op.Key) + len(op.Value)
}

// AppendFrame appends one frame holding ops to dst
func AppendFrame(dst []byte, ops ...Op) ([]byte, error) {
	size := 0
	for _, op := range ops {
		size += op.EncodedSize()
	}
	if size > MaxPayload {
		return dst, fmt.Errorf("%w: %d bytes, limit is %d", ErrTooLarge, size, MaxPayload)
	}

	start := len(dst)
	dst = append(dst, make([]byte, headerSize)...)
	for _, op := range ops {
		dst = appendOp(dst, op)
	}

	header, payload := dst[start:start+headerSize], dst[start+headerSize:]
	binary.LittleEndian.PutUint32(header[0:], uint32(len(payload)))
	binary.LittleEndian.PutUint32(header[4:], Checksum(payload))
	binary.LittleEndian.PutUint32(header[8:], Checksum(header[:8]))
	return dst, nil
}

func appendOp(dst []byte, op Op) []byte {
	dst = append(dst, byte(op.Kind))
	switch op.Kind {
	case Set:
		dst = appendString(dst, op.Key)
		dst = appendString(dst, op.Value)
		dst = binary.AppendUvarint(dst, uint64(op.ExpiresAt))
	case Delete:
		dst = appendString(dst, op.Key)
	case Expire:
		dst = appendString(dst, op.Key)
		dst = binary.AppendUvarint(dst, uint64(op.ExpiresAt))
	}
	return dst
}

func appendString(dst []byte, s string) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(s)))
	return append(dst, s...)
}

// decoder reads fields from a payload. After a failure, bad stays set and
// every read returns a zero value.
type decoder struct {
	buf []byte
	bad bool
}

func (d *decoder) uvarint() uint64 {
	v, n := binary.Uvarint(d.buf)
	if n <= 0 {
		d.bad, d.buf = true, nil
		return 0
	}
	d.buf = d.buf[n:]
	return v
}

func (d *decoder) string() string {
	n := d.uvarint()
	if n > uint64(len(d.buf)) {
		d.bad, d.buf = true, nil
		return ""
	}
	s := string(d.buf[:n])
	d.buf = d.buf[n:]
	return s
}

func decodeOps(ops []Op, payload []byte) ([]Op, error) {
	d := decoder{buf: payload}
	for len(d.buf) > 0 {
		op := Op{Kind: Kind(d.buf[0])}
		d.buf = d.buf[1:]
		switch op.Kind {
		case Set:
			op.Key = d.string()
			op.Value = d.string()
			op.ExpiresAt = int64(d.uvarint())
		case Delete:
			op.Key = d.string()
		case Clear:
		case Expire:
			op.Key = d.string()
			op.ExpiresAt = int64(d.uvarint())
		default:
			return nil, fmt.Errorf("unknown operation %d, possibly written by a newer version", op.Kind)
		}
		if d.bad {
			return nil, errors.New("malformed operation")
		}
		ops = append(ops, op)
	}
	return ops, nil
}

// Reader reads frames
type Reader struct {
	r      *bufio.Reader
	offset int64 // end of the last frame returned
	size   int64 // end of the data
	buf    []byte
	ops    []Op
}

// NewReader returns a Reader for data that starts at offset within a file of
// the given size. r must be positioned at offset.
func NewReader(r io.Reader, offset, size int64) *Reader {
	return &Reader{r: bufio.NewReaderSize(r, 256*1024), offset: offset, size: size}
}

// Offset returns the position after the last frame returned by Next
func (r *Reader) Offset() int64 {
	return r.offset
}

// Next returns the operations in the next frame. The slice is only valid until
// the following call. At the end of the data it returns io.EOF, or an error
// wrapping ErrTorn or ErrCorrupt. Reading can't continue after an error.
func (r *Reader) Next() ([]Op, error) {
	remaining := r.size - r.offset
	if remaining == 0 {
		return nil, io.EOF
	}
	if remaining < headerSize {
		return nil, r.fail(ErrTorn, "record header is cut off")
	}

	var header [headerSize]byte
	if _, err := io.ReadFull(r.r, header[:]); err != nil {
		return nil, fmt.Errorf("reading record at offset %d: %w", r.offset, err)
	}
	if binary.LittleEndian.Uint32(header[8:]) != Checksum(header[:8]) {
		return nil, r.failUnlessOnlyZerosFollow("bad header checksum")
	}

	// The header is intact, so a length past the end means a missing tail
	length := int64(binary.LittleEndian.Uint32(header[0:]))
	if length > MaxPayload {
		return nil, r.fail(ErrCorrupt, "record is too large")
	}
	if length > remaining-headerSize {
		return nil, r.fail(ErrTorn, "record is cut off")
	}

	if int64(cap(r.buf)) < length {
		r.buf = make([]byte, length)
	}
	payload := r.buf[:length]
	if _, err := io.ReadFull(r.r, payload); err != nil {
		return nil, fmt.Errorf("reading record at offset %d: %w", r.offset, err)
	}
	if binary.LittleEndian.Uint32(header[4:]) != Checksum(payload) {
		return nil, r.failUnlessOnlyZerosFollow("bad checksum")
	}

	ops, err := decodeOps(r.ops[:0], payload)
	if err != nil {
		return nil, r.fail(ErrCorrupt, err.Error())
	}
	r.ops = ops
	r.offset += headerSize + length
	return ops, nil
}

func (r *Reader) fail(kind error, reason string) error {
	return fmt.Errorf("%w at offset %d: %s", kind, r.offset, reason)
}

// failUnlessOnlyZerosFollow reports a damaged frame as torn if nothing was
// written after it, and as corrupt otherwise. Zeros count as nothing: after a
// power failure, a file can be longer than the data that reached the disk, and
// the missing part reads as zeros.
func (r *Reader) failUnlessOnlyZerosFollow(reason string) error {
	for {
		b, err := r.r.ReadByte()
		if err == io.EOF {
			return r.fail(ErrTorn, reason)
		}
		if err != nil {
			return fmt.Errorf("reading after offset %d: %w", r.offset, err)
		}
		if b != 0 {
			return r.fail(ErrCorrupt, reason+", with more data after it")
		}
	}
}
