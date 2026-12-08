package media

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"testing"
)

// withOrientation is a JPEG of img carrying an EXIF orientation tag, written
// in the given byte order, the way a phone writes one.
func withOrientation(t *testing.T, img image.Image, o uint16, bo binary.ByteOrder) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 100}); err != nil {
		t.Fatal(err)
	}
	tiff := make([]byte, 26)
	if bo == binary.LittleEndian {
		copy(tiff, "II")
	} else {
		copy(tiff, "MM")
	}
	bo.PutUint16(tiff[2:], 42)
	bo.PutUint32(tiff[4:], 8)       // IFD0 right after the header
	bo.PutUint16(tiff[8:], 1)       // one entry
	bo.PutUint16(tiff[10:], 0x0112) // orientation
	bo.PutUint16(tiff[12:], 3)      // SHORT
	bo.PutUint32(tiff[14:], 1)      // one of them
	bo.PutUint16(tiff[18:], o)      // the value, first two bytes of the field
	seg := append([]byte("Exif\x00\x00"), tiff...)
	app1 := []byte{0xFF, 0xE1, 0, 0}
	binary.BigEndian.PutUint16(app1[2:], uint16(len(seg)+2))
	j := buf.Bytes()
	out := append([]byte{}, j[:2]...) // SOI
	out = append(out, app1...)
	out = append(out, seg...)
	return append(out, j[2:]...)
}

// marked is a w x h picture, dark everywhere except a bright corner block at
// the top left, so where that corner lands says how the picture was turned.
func marked(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := color.RGBA{20, 20, 20, 255}
			if x < w/4 && y < h/4 {
				c = color.RGBA{250, 250, 250, 255}
			}
			img.SetRGBA(x, y, c)
		}
	}
	return img
}

func bright(img image.Image, x, y int) bool {
	r, _, _, _ := img.At(x, y).RGBA()
	return r>>8 > 128
}

// A phone photo held on its side (orientation 6) decodes upright: taller than
// wide, and the corner stored at the top left lands at the top right, where
// every viewer and ComfyUI show it. Without this a face detector looked for an
// upright face in a sideways selfie, and a crop of it went out sideways.
func TestAPhonePhotoDecodesUpright(t *testing.T) {
	for _, bo := range []binary.ByteOrder{binary.BigEndian, binary.LittleEndian} {
		data := withOrientation(t, marked(80, 40), 6, bo)
		if o := exifOrientation(data); o != 6 {
			t.Fatalf("%v: orientation read as %d", bo, o)
		}
		img, format, err := DecodeImage(data)
		if err != nil || format != "jpeg" {
			t.Fatalf("decode: %v %q", err, format)
		}
		if b := img.Bounds(); b.Dx() != 40 || b.Dy() != 80 {
			t.Fatalf("%v: upright size %v, want 40x80", bo, b)
		}
		if !bright(img, 35, 5) || bright(img, 5, 5) {
			t.Errorf("%v: the stored top-left corner did not land at the top right", bo)
		}
	}
}

// Where the stored top-left corner lands for each orientation, and each
// orientation undone by its inverse gives the picture back.
func TestEveryOrientationTurnsTheRightWay(t *testing.T) {
	w, h := 80, 40
	src := marked(w, h)
	corner := map[int][2]int{ // upright position of the stored top-left corner
		1: {5, 5}, 2: {w - 5, 5}, 3: {w - 5, h - 5}, 4: {5, h - 5},
		5: {5, 5}, 6: {h - 5, 5}, 7: {h - 5, w - 5}, 8: {5, w - 5},
	}
	for o := 1; o <= 8; o++ {
		got := orientImage(src, o)
		p := corner[o]
		if !bright(got, p[0], p[1]) {
			t.Errorf("orientation %d: the corner is not at %v", o, p)
		}
	}
	inverse := map[int]int{2: 2, 3: 3, 4: 4, 5: 5, 6: 8, 7: 7, 8: 6}
	for o, inv := range inverse {
		back := orientImage(orientImage(src, o), inv)
		if back.Bounds().Dx() != w || !bright(back, 5, 5) || bright(back, w-5, h-5) {
			t.Errorf("orientation %d then %d did not give the picture back", o, inv)
		}
	}
}

// No tag, a normal tag, and bytes that are not a well-formed JPEG all decode
// as stored, and a truncated EXIF block never reads past its end.
func TestOrientationDefaultsToAsStored(t *testing.T) {
	var plain bytes.Buffer
	jpeg.Encode(&plain, marked(80, 40), nil)
	if o := exifOrientation(plain.Bytes()); o != 1 {
		t.Errorf("an untagged JPEG read as %d", o)
	}
	if img, _, _ := DecodeImage(withOrientation(t, marked(80, 40), 1, binary.BigEndian)); img.Bounds().Dx() != 80 {
		t.Error("orientation 1 turned the picture")
	}
	tagged := withOrientation(t, marked(80, 40), 6, binary.BigEndian)
	for cut := 0; cut < 60; cut++ {
		exifOrientation(tagged[:cut]) // must not panic
	}
	for _, junk := range [][]byte{nil, []byte("not a picture"), {0xFF, 0xD8, 0xFF, 0xE1, 0xFF, 0xFF}} {
		if o := exifOrientation(junk); o != 1 {
			t.Errorf("%q read as %d", junk, o)
		}
	}
	if o := withOrientation(t, marked(8, 8), 9, binary.BigEndian); exifOrientation(o) != 1 {
		t.Error("an out-of-range orientation was used")
	}
}
