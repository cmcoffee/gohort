package media

// A phone photo is stored as the sensor read it and carries an EXIF tag saying
// how to turn it upright. Every viewer and every image backend honours the
// tag (a browser, ComfyUI's LoadImage), so a decoder that ignores it holds a
// different picture from the one everybody else sees: a selfie lying on its
// side, its face missed by a detector that looks for upright faces, and a
// crop or a resize of it re-encoded without the tag, sideways for good.
//
// DecodeImage turns a JPEG upright by its tag, so the pixels here are the
// pixels the person and the backends see.

import (
	"encoding/binary"
	"image"
	"image/draw"
)

// exifOrientation reads the orientation tag (0x0112) from a JPEG's EXIF
// segment: 1 to 8, or 1 when there is no tag or the bytes are not a JPEG.
// It reads only the markers before the image data, bounds-checking every
// offset: the bytes come from outside the process.
func exifOrientation(data []byte) int {
	if len(data) < 4 || data[0] != 0xFF || data[1] != 0xD8 {
		return 1
	}
	i := 2
	for i+4 <= len(data) {
		if data[i] != 0xFF {
			return 1
		}
		marker := data[i+1]
		if marker == 0xD8 || marker == 0x01 || (marker >= 0xD0 && marker <= 0xD7) {
			i += 2 // markers with no length
			continue
		}
		if marker == 0xDA || marker == 0xD9 {
			return 1 // the image data: no EXIF before it
		}
		n := int(binary.BigEndian.Uint16(data[i+2 : i+4]))
		if n < 2 || i+2+n > len(data) {
			return 1
		}
		seg := data[i+4 : i+2+n]
		if marker == 0xE1 && len(seg) >= 6 && string(seg[:6]) == "Exif\x00\x00" {
			return tiffOrientation(seg[6:])
		}
		i += 2 + n
	}
	return 1
}

// tiffOrientation finds the orientation tag in IFD0 of an EXIF TIFF block.
func tiffOrientation(t []byte) int {
	if len(t) < 8 {
		return 1
	}
	var bo binary.ByteOrder
	switch string(t[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return 1
	}
	if bo.Uint16(t[2:4]) != 42 {
		return 1
	}
	ifd := int(bo.Uint32(t[4:8]))
	if ifd < 8 || ifd+2 > len(t) {
		return 1
	}
	count := int(bo.Uint16(t[ifd : ifd+2]))
	for e := 0; e < count; e++ {
		at := ifd + 2 + e*12
		if at+12 > len(t) {
			return 1
		}
		if bo.Uint16(t[at:at+2]) != 0x0112 {
			continue
		}
		// A SHORT, held in the first two bytes of the value field.
		if bo.Uint16(t[at+2:at+4]) != 3 {
			return 1
		}
		if o := int(bo.Uint16(t[at+8 : at+10])); o >= 1 && o <= 8 {
			return o
		}
		return 1
	}
	return 1
}

// orientImage turns img upright by an EXIF orientation. 1 (or anything out of
// range) returns img as it is. 5 to 8 swap width and height.
//
// The picture is drawn into RGBA once (the standard library's fast path for a
// JPEG's YCbCr) and its pixels moved by index, rather than through At on
// every pixel: a phone photo is twenty-odd megapixels.
func orientImage(img image.Image, o int) image.Image {
	if o < 2 || o > 8 {
		return img
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	src := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(src, src.Bounds(), img, b.Min, draw.Src)
	dw, dh := w, h
	if o >= 5 {
		dw, dh = h, w
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < dh; y++ {
		for x := 0; x < dw; x++ {
			// Where the upright pixel (x, y) was stored.
			var sx, sy int
			switch o {
			case 2: // mirrored
				sx, sy = w-1-x, y
			case 3: // upside down
				sx, sy = w-1-x, h-1-y
			case 4: // mirrored upside down
				sx, sy = x, h-1-y
			case 5: // mirrored, on its side
				sx, sy = y, x
			case 6: // on its side, top to the right: turn clockwise
				sx, sy = y, h-1-x
			case 7: // mirrored, on its side the other way
				sx, sy = w-1-y, h-1-x
			case 8: // on its side, top to the left: turn anticlockwise
				sx, sy = w-1-y, x
			}
			copy(dst.Pix[dst.PixOffset(x, y):dst.PixOffset(x, y)+4], src.Pix[src.PixOffset(sx, sy):src.PixOffset(sx, sy)+4])
		}
	}
	return dst
}
