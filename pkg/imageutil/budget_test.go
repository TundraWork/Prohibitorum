package imageutil

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"hash/crc32"
	"runtime"
	"testing"
)

// headerOnlyPNG is a PNG whose IHDR declares w×h 8-bit RGBA and whose IDAT
// holds a few bytes of a valid zlib stream: the shape of the ~100-byte
// upload that made the decoder allocate the declared canvas.
func headerOnlyPNG(t *testing.T, w, h uint32) []byte {
	t.Helper()
	var out bytes.Buffer
	out.WriteString("\x89PNG\r\n\x1a\n")
	chunk := func(typ string, data []byte) {
		var n [4]byte
		binary.BigEndian.PutUint32(n[:], uint32(len(data)))
		out.Write(n[:])
		crc := crc32.NewIEEE()
		crc.Write([]byte(typ))
		crc.Write(data)
		out.WriteString(typ)
		out.Write(data)
		binary.BigEndian.PutUint32(n[:], crc.Sum32())
		out.Write(n[:])
	}
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:], w)
	binary.BigEndian.PutUint32(ihdr[4:], h)
	ihdr[8], ihdr[9] = 8, 6 // 8-bit, RGBA
	chunk("IHDR", ihdr)
	var z bytes.Buffer
	zw := zlib.NewWriter(&z)
	_, _ = zw.Write(make([]byte, 64))
	_ = zw.Flush()
	chunk("IDAT", z.Bytes())
	return out.Bytes()
}

// The declared size is checked before decoding: an image over the pixel
// budget is refused without the decoder allocating its pixel buffer.
func TestDecodeCropScale_RefusesPixelBudgetBeforeDecode(t *testing.T) {
	cases := []struct {
		name string
		w, h uint32
	}{
		{"over pixel budget within edge limit", 9000, 9000},
		{"over edge limit", 60000, 60000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := headerOnlyPNG(t, tc.w, tc.h)
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			_, err := DecodeCropScale(raw, Size)
			runtime.ReadMemStats(&after)
			if err != ErrInvalidImage {
				t.Fatalf("err = %v, want ErrInvalidImage", err)
			}
			if grew := after.TotalAlloc - before.TotalAlloc; grew > 1<<20 {
				t.Fatalf("allocated %d bytes before refusing a %d×%d header", grew, tc.w, tc.h)
			}
		})
	}
}

// A photo inside the budget still decodes.
func TestDecodeCropScale_AcceptsWithinBudget(t *testing.T) {
	raw := pngBytes(t, 6000, 4000)
	if _, err := DecodeCropScale(raw, Size); err != nil {
		t.Fatalf("6000×4000: %v", err)
	}
}
