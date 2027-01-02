package media

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"
	"time"
)

// exifEntry is one entry for exifBlock: a tag, a type, a count and its
// value bytes (in the block's byte order).
type exifEntry struct {
	tag   uint16
	typ   uint16
	count uint32
	val   []byte
}

// exifBlock lays out a TIFF block: IFD0, then the Exif and GPS directories
// when given, pointers to them added to IFD0. Values past four bytes go after
// each directory.
func exifBlock(bo binary.ByteOrder, ifd0, exifDir, gps []exifEntry) []byte {
	var buf bytes.Buffer
	if bo == binary.LittleEndian {
		buf.WriteString("II")
	} else {
		buf.WriteString("MM")
	}
	u16 := func(v uint16) []byte { b := make([]byte, 2); bo.PutUint16(b, v); return b }
	u32 := func(v uint32) []byte { b := make([]byte, 4); bo.PutUint32(b, v); return b }
	buf.Write(u16(42))
	buf.Write(u32(8))
	dirLen := func(n int) int { return 2 + n*12 + 4 }
	extra := func(es []exifEntry) int {
		n := 0
		for _, e := range es {
			if len(e.val) > 4 {
				n += len(e.val)
			}
		}
		return n
	}
	n0 := len(ifd0)
	if exifDir != nil {
		n0++
	}
	if gps != nil {
		n0++
	}
	off0 := 8
	offExif := off0 + dirLen(n0) + extra(ifd0)
	offGPS := offExif
	if exifDir != nil {
		offGPS += dirLen(len(exifDir)) + extra(exifDir)
	}
	if exifDir != nil {
		ifd0 = append(ifd0, exifEntry{0x8769, 4, 1, u32(uint32(offExif))})
	}
	if gps != nil {
		ifd0 = append(ifd0, exifEntry{0x8825, 4, 1, u32(uint32(offGPS))})
	}
	write := func(at int, es []exifEntry) {
		buf.Write(u16(uint16(len(es))))
		data := at + dirLen(len(es))
		var tail bytes.Buffer
		for _, e := range es {
			buf.Write(u16(e.tag))
			buf.Write(u16(e.typ))
			buf.Write(u32(e.count))
			if len(e.val) > 4 {
				buf.Write(u32(uint32(data + tail.Len())))
				tail.Write(e.val)
			} else {
				v := append(append([]byte(nil), e.val...), make([]byte, 4-len(e.val))...)
				buf.Write(v)
			}
		}
		buf.Write(u32(0))
		buf.Write(tail.Bytes())
	}
	write(off0, ifd0)
	if exifDir != nil {
		write(offExif, exifDir)
	}
	if gps != nil {
		write(offGPS, gps)
	}
	return buf.Bytes()
}

// exifJPEG wraps a TIFF block in a JPEG's EXIF segment.
func exifJPEG(tiff []byte) []byte {
	seg := append([]byte("Exif\x00\x00"), tiff...)
	out := []byte{0xFF, 0xD8, 0xFF, 0xE1, byte((len(seg) + 2) >> 8), byte(len(seg) + 2)}
	out = append(out, seg...)
	return append(out, 0xFF, 0xD9)
}

func asciiEntry(tag uint16, s string) exifEntry {
	v := append([]byte(s), 0)
	return exifEntry{tag, 2, uint32(len(v)), v}
}

func ratEntry(bo binary.ByteOrder, tag uint16, pairs ...uint32) exifEntry {
	v := make([]byte, 4*len(pairs))
	for i, p := range pairs {
		bo.PutUint32(v[i*4:], p)
	}
	return exifEntry{tag, 5, uint32(len(pairs) / 2), v}
}

func photoBlock(bo binary.ByteOrder) []byte {
	iso := make([]byte, 2)
	bo.PutUint16(iso, 200)
	return exifBlock(bo,
		[]exifEntry{asciiEntry(0x010F, "Acme"), asciiEntry(0x0110, "Shooter 9"), asciiEntry(0x0132, "2024:05:06 07:08:09")},
		[]exifEntry{
			asciiEntry(0x9003, "2024:05:06 07:00:00"),
			ratEntry(bo, 0x829A, 1, 120),
			ratEntry(bo, 0x829D, 178, 100),
			{0x8827, 3, 1, iso},
			asciiEntry(0xA434, "Wide 24mm"),
		},
		[]exifEntry{
			asciiEntry(0x0001, "S"),
			ratEntry(bo, 0x0002, 33, 1, 52, 1, 1, 1),
			asciiEntry(0x0003, "W"),
			ratEntry(bo, 0x0004, 151, 1, 12, 1, 36, 1),
		})
}

// A photo's context carries the same fields the EXIF library gave: time
// taken (the original, over the file's own), camera, lens, exposure, and the
// GPS position with its hemisphere. In either byte order, from a JPEG or a
// TIFF file.
func TestAPhotosContextReadsItsEXIF(t *testing.T) {
	old := time.Local
	time.Local = time.UTC
	defer func() { time.Local = old }()
	for _, bo := range []binary.ByteOrder{binary.LittleEndian, binary.BigEndian} {
		block := photoBlock(bo)
		for name, data := range map[string][]byte{"jpeg": exifJPEG(block), "tiff": block} {
			got := extractImageMetadata(data)
			for _, want := range []string{
				"taken: 2024-05-06 07:00:00 UTC",
				"gps: 33.8669° S, 151.2100° W",
				"camera: Acme Shooter 9",
				"lens: Wide 24mm",
				"exposure: 1/120s, f/1.78, ISO 200",
			} {
				if !strings.Contains(got, want) {
					t.Errorf("%v %s: missing %q in:\n%s", bo, name, want, got)
				}
			}
		}
	}
}

// A crafted EXIF block reads as little or nothing, fast, and never as a
// loop or a huge allocation: directories pointing at each other, a count
// whose size would wrap 32 bits, offsets past the end, a value thousands of
// bytes long, a directory claiming 65535 entries.
func TestACraftedEXIFBlockCannotHoldTheServer(t *testing.T) {
	bo := binary.LittleEndian
	u32 := func(v uint32) []byte { b := make([]byte, 4); bo.PutUint32(b, v); return b }
	cases := map[string][]byte{}

	// IFD0 at 8 and a second directory at 26, each naming the other as next,
	// and IFD0's Exif pointer at the second.
	loop := []byte("II*\x00\x08\x00\x00\x00")
	loop = append(loop, 1, 0)
	loop = append(loop, 0x69, 0x87, 4, 0, 1, 0, 0, 0)
	loop = append(loop, u32(26)...)
	loop = append(loop, u32(26)...)
	loop = append(loop, 1, 0)
	loop = append(loop, 0x69, 0x87, 4, 0, 1, 0, 0, 0)
	loop = append(loop, u32(8)...)
	loop = append(loop, u32(8)...)
	cases["directories pointing at each other"] = exifJPEG(loop)

	// A LONG with count 0xC0000001: 4 x count wraps to 4 in 32 bits.
	wrap := exifBlock(bo, []exifEntry{{0x010F, 4, 0xC0000001, u32(7)}, {0x0110, 3, 0x80000002, u32(7)}}, nil, nil)
	cases["a size that wraps"] = exifJPEG(wrap)

	past := exifBlock(bo, []exifEntry{{0x010F, 2, 200, u32(1 << 30)}}, nil, nil)
	cases["a value past the end"] = exifJPEG(past)

	// A camera name thousands of characters long, inside the block: text
	// that size is not a camera, and is not carried into the prompt.
	long := exifBlock(bo, []exifEntry{asciiEntry(0x0110, strings.Repeat("A", 4000))}, nil, nil)
	cases["a value too long to be a field"] = exifJPEG(long)

	huge := []byte("II*\x00\x08\x00\x00\x00\xff\xff")
	cases["a directory claiming 65535 entries"] = exifJPEG(huge)

	for name, data := range cases {
		done := make(chan string, 1)
		go func() { done <- extractImageMetadata(data) }()
		select {
		case got := <-done:
			if strings.Contains(got, "camera:") {
				t.Errorf("%s: read a camera out of it:\n%s", name, got)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: still reading after 5s", name)
		}
	}
}
