// internal/record/record_test.go
package record

import (
	"bytes"
	"errors"
	"io"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
)

var sampleFrames = [][]Op{
	{{Kind: Set, Key: "k", Value: "v"}},
	{{Kind: Set, Key: "", Value: ""}},
	{{Kind: Set, Key: "ttl", Value: "v", ExpiresAt: math.MaxInt64}},
	{{Kind: Set, Key: "bin\x00\xff\n|\\", Value: "\xff\xfe\x00\r\n\\n"}},
	{{Kind: Delete, Key: "k"}},
	{{Kind: Clear}},
	{{Kind: Expire, Key: "ttl", ExpiresAt: 0}},
	{{Kind: Set, Key: "a", Value: "1"}, {Kind: Delete, Key: "b"}, {Kind: Expire, Key: "a", ExpiresAt: 42}},
	{{Kind: Set, Key: "long", Value: strings.Repeat("x", 300)}},
}

// encode returns the encoded frames and the end offset of each one
func encode(t testing.TB, frames [][]Op) ([]byte, []int) {
	t.Helper()
	var data []byte
	var ends []int
	for _, ops := range frames {
		var err error
		if data, err = AppendFrame(data, ops...); err != nil {
			t.Fatalf("AppendFrame: %v", err)
		}
		ends = append(ends, len(data))
	}
	return data, ends
}

// readAll returns every frame up to the first error (nil at a clean end)
func readAll(data []byte) ([][]Op, *Reader, error) {
	r := NewReader(bytes.NewReader(data), 0, int64(len(data)))
	var frames [][]Op
	for {
		ops, err := r.Next()
		if err == io.EOF {
			return frames, r, nil
		}
		if err != nil {
			return frames, r, err
		}
		frames = append(frames, append([]Op(nil), ops...))
	}
}

func TestRoundTrip(t *testing.T) {
	data, _ := encode(t, sampleFrames)
	got, r, err := readAll(data)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, sampleFrames) {
		t.Errorf("got  %+v\nwant %+v", got, sampleFrames)
	}
	if r.Offset() != int64(len(data)) {
		t.Errorf("Offset = %d, want %d", r.Offset(), len(data))
	}
}

// Wherever a crash cuts the data off, reading returns exactly the frames that
// were completely written, and never calls it corruption.
func TestTruncationAtEveryByteYieldsAPrefix(t *testing.T) {
	data, ends := encode(t, sampleFrames)
	for cut := 0; cut <= len(data); cut++ {
		for _, zeros := range []int{0, 1, 50} { // unwritten space reads as zeros
			total := cut + zeros

			// Where the real data has zeros too, nothing is missing
			intact := cut
			for intact < min(total, len(data)) && data[intact] == 0 {
				intact++
			}
			whole, lastEnd := 0, 0
			for _, end := range ends {
				if end <= intact {
					whole, lastEnd = whole+1, end
				}
			}

			got, r, err := readAll(append(data[:cut:cut], make([]byte, zeros)...))
			if len(got) != whole || r.Offset() != int64(lastEnd) {
				t.Fatalf("cut %d, %d zeros: got %d frames ending at %d, want %d ending at %d",
					cut, zeros, len(got), r.Offset(), whole, lastEnd)
			}
			if clean := lastEnd == total; clean != (err == nil) {
				t.Fatalf("cut %d, %d zeros: err = %v", cut, zeros, err)
			}
			if err != nil && !errors.Is(err, ErrTorn) {
				t.Fatalf("cut %d, %d zeros: err = %v, want ErrTorn", cut, zeros, err)
			}
		}
	}
}

// Damage must never silently drop intact frames that come after it.
func TestEveryBitFlipIsDetected(t *testing.T) {
	data, ends := encode(t, sampleFrames)
	lastStart := ends[len(ends)-2]
	for i := range data {
		for bit := range 8 {
			damaged := bytes.Clone(data)
			damaged[i] ^= 1 << bit
			got, _, err := readAll(damaged)
			if err == nil {
				t.Fatalf("byte %d bit %d: damage not detected", i, bit)
			}
			if i < lastStart && !errors.Is(err, ErrCorrupt) {
				t.Fatalf("byte %d bit %d: err = %v, want ErrCorrupt", i, bit, err)
			}
			if len(got) > 0 && !reflect.DeepEqual(got, sampleFrames[:len(got)]) {
				t.Fatalf("byte %d bit %d: returned altered data", i, bit)
			}
		}
	}
}

func TestAppendFrame_TooLargeLeavesBufferAlone(t *testing.T) {
	big := Op{Kind: Set, Value: strings.Repeat("x", 1<<20)}
	got, err := AppendFrame([]byte("abc"), slices.Repeat([]Op{big}, MaxPayload>>20)...)
	if !errors.Is(err, ErrTooLarge) || string(got) != "abc" {
		t.Errorf("AppendFrame = %d bytes, %v; want the original 3 bytes and ErrTooLarge", len(got), err)
	}
}

func TestUnknownOperationIsAnError(t *testing.T) {
	data, _ := encode(t, [][]Op{{{Kind: 99}}, {{Kind: Clear}}})
	if _, _, err := readAll(data); !errors.Is(err, ErrCorrupt) {
		t.Errorf("err = %v, want ErrCorrupt", err)
	}
}

func FuzzReader(f *testing.F) {
	data, _ := encode(f, sampleFrames)
	f.Add(data)
	f.Add(data[:len(data)-5])
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		frames, _, _ := readAll(data) // must not panic
		// Whatever was accepted has to survive another round trip
		again, _ := encode(t, frames)
		got, _, err := readAll(again)
		if err != nil || !reflect.DeepEqual(got, frames) {
			t.Errorf("re-encoded frames differ: %v", err)
		}
	})
}
