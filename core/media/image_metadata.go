package media

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"net/http"
	"strings"
	"time"
)

// extractImageMetadata returns a compact `[image_context] ...` text block
// describing what the image is (mime, size, dimensions) and any EXIF tags
// the file carries (date taken, GPS, camera, lens, exposure). Returns the
// empty string if nothing useful can be extracted. The text is meant to be
// prepended to the user's message content so the vision model has ambient
// grounding alongside the pixels.
//
// The EXIF block is best-effort: photos from phones and DSLRs typically
// carry rich metadata; screenshots and rendered images carry none. Missing
// fields are silently omitted rather than reported.
func extractImageMetadata(data []byte) string {
	if len(data) == 0 {
		return ""
	}

	var lines []string

	// File-level properties (cheap, work on every image).
	if mime := http.DetectContentType(data); mime != "" {
		lines = append(lines, "mime: "+mime)
	}
	lines = append(lines, "size: "+humanBytes(int64(len(data))))
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
		lines = append(lines, fmt.Sprintf("dimensions: %dx%d", cfg.Width, cfg.Height))
	}

	// EXIF (silent no-op for images without it: screenshots, rendered art).
	if x, ok := readExif(data); ok {
		if x.taken != "" {
			if t, err := time.ParseInLocation("2006:01:02 15:04:05", x.taken, time.Local); err == nil {
				lines = append(lines, "taken: "+t.Format("2006-01-02 15:04:05 MST"))
			}
		}
		if x.hasGPS {
			lat, lon := x.lat, x.lon
			// Resolve to a place name BEFORE flipping signs: reverseGeocode
			// expects standard signed decimal degrees.
			place := reverseGeocode(lat, lon)

			// Cardinal-direction form ("37.7749° N, 122.4194° W") is unambiguous
			// for LLMs: bare "lat, lon" with negative signs is easy to confuse
			// with GeoJSON's "lon, lat" convention or to misread the hemisphere.
			latDir := "N"
			if lat < 0 {
				latDir = "S"
				lat = -lat
			}
			lonDir := "E"
			if lon < 0 {
				lonDir = "W"
				lon = -lon
			}
			lines = append(lines, fmt.Sprintf("gps: %.4f° %s, %.4f° %s", lat, latDir, lon, lonDir))
			if place != "" {
				// Prepend "location" right after gps so the LLM never has to
				// translate coordinates itself: it confabulates landmarks
				// and country names from raw lat/lon when the location isn't
				// world-famous.
				lines = append(lines, "location: "+place)
			}
		}
		switch {
		case x.make != "" && x.model != "":
			lines = append(lines, "camera: "+x.make+" "+x.model)
		case x.model != "":
			lines = append(lines, "camera: "+x.model)
		}
		if x.lens != "" {
			lines = append(lines, "lens: "+x.lens)
		}
		var exposureBits []string
		if x.shutter != "" {
			exposureBits = append(exposureBits, x.shutter+"s")
		}
		if x.aperture != "" {
			if v := parseRational(x.aperture); v != "" {
				exposureBits = append(exposureBits, "f/"+v)
			}
		}
		if x.iso != "" {
			exposureBits = append(exposureBits, "ISO "+x.iso)
		}
		if len(exposureBits) > 0 {
			lines = append(lines, "exposure: "+strings.Join(exposureBits, ", "))
		}
	}

	if len(lines) == 0 {
		return ""
	}
	return "[image_context]\n" + strings.Join(lines, "\n")
}

// ExtractImagesMetadata builds the metadata block for one or more images.
// When there's exactly one image, the [image_context] header is used; with
// multiple images, each block is labeled [image N] so the model can refer
// to them unambiguously.
func ExtractImagesMetadata(images [][]byte) string {
	if len(images) == 0 {
		return ""
	}
	if len(images) == 1 {
		return extractImageMetadata(images[0])
	}
	var blocks []string
	for i, data := range images {
		body := extractImageMetadata(data)
		if body == "" {
			continue
		}
		// Replace the generic header with a numbered one.
		body = strings.Replace(body, "[image_context]", fmt.Sprintf("[image %d]", i+1), 1)
		blocks = append(blocks, body)
	}
	return strings.Join(blocks, "\n\n")
}

// parseRational converts a rational string like "178/100" into a
// trimmed decimal "1.78". Returns the original input if it isn't a
// rational fraction.
func parseRational(s string) string {
	parts := strings.SplitN(s, "/", 2)
	if len(parts) != 2 {
		return s
	}
	var num, den int
	if _, err := fmt.Sscanf(parts[0], "%d", &num); err != nil {
		return s
	}
	if _, err := fmt.Sscanf(parts[1], "%d", &den); err != nil || den == 0 {
		return s
	}
	v := float64(num) / float64(den)
	// Two-decimal precision is plenty for f-stops, exposure times, etc.
	return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.2f", v), "0"), ".")
}

// humanBytes formats a byte count as "1.2 KB" / "3.4 MB" etc.
func humanBytes(n int64) string {
	const (
		_  = iota
		kb = 1 << (10 * iota)
		mb
		gb
	)
	switch {
	case n >= gb:
		return fmt.Sprintf("%.1f GB", float64(n)/float64(gb))
	case n >= mb:
		return fmt.Sprintf("%.1f MB", float64(n)/float64(mb))
	case n >= kb:
		return fmt.Sprintf("%.1f KB", float64(n)/float64(kb))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// exifFields is what the image context reports from a photo's EXIF block.
type exifFields struct {
	taken             string // "2006:01:02 15:04:05", as stored
	make, model, lens string
	shutter, aperture string // rationals as "num/den"
	iso               string
	lat, lon          float64
	hasGPS            bool
}

// EXIF tags read, by IFD.
const (
	exifTagMake       = 0x010F
	exifTagModel      = 0x0110
	exifTagDateTime   = 0x0132
	exifTagExifIFD    = 0x8769
	exifTagGPSIFD     = 0x8825
	exifTagExposure   = 0x829A
	exifTagFNumber    = 0x829D
	exifTagISO        = 0x8827
	exifTagTakenAt    = 0x9003
	exifTagLensModel  = 0xA434
	exifTagGPSLatRef  = 0x0001
	exifTagGPSLat     = 0x0002
	exifTagGPSLonRef  = 0x0003
	exifTagGPSLon     = 0x0004
	exifMaxEntries    = 512 // entries read from one directory
	exifMaxValueBytes = 256 // a value longer than this is skipped
)

// readExif reads the few EXIF fields the image context reports, from a JPEG's
// EXIF segment or a TIFF file. It reads IFD0 and the Exif and GPS directories
// it points to, and nothing else: no chain of further directories, so a file
// whose directories point at each other cannot loop it. Every offset and size
// is checked against the bytes, sizes are computed wide enough not to wrap,
// and no allocation is sized by a count read from the file. The bytes come
// from outside the process: an attached photo, a channel message.
//
// It replaced an EXIF library whose directory walk looped on two directories
// pointing at each other and whose size arithmetic wrapped into a
// many-gigabyte allocation, either of which a 200-byte image could use to take
// the server down.
func readExif(data []byte) (exifFields, bool) {
	var x exifFields
	t := exifTIFF(data)
	if t == nil {
		if len(data) >= 8 && (string(data[:4]) == "II*\x00" || string(data[:4]) == "MM\x00*") {
			t = data
		} else {
			return x, false
		}
	}
	r, ok := newTIFFReader(t)
	if !ok {
		return x, false
	}
	ifd0 := r.dir(int64(r.bo.Uint32(t[4:8])))
	x.make = r.ascii(ifd0[exifTagMake])
	x.model = r.ascii(ifd0[exifTagModel])
	x.taken = r.ascii(ifd0[exifTagDateTime])
	if e, ok := ifd0[exifTagExifIFD]; ok {
		sub := r.dir(r.long(e))
		if v := r.ascii(sub[exifTagTakenAt]); v != "" {
			x.taken = v
		}
		x.shutter = r.rational(sub[exifTagExposure])
		x.aperture = r.rational(sub[exifTagFNumber])
		x.iso = r.short(sub[exifTagISO])
		x.lens = r.ascii(sub[exifTagLensModel])
	}
	if e, ok := ifd0[exifTagGPSIFD]; ok {
		g := r.dir(r.long(e))
		lat, okLat := r.degrees(g[exifTagGPSLat])
		lon, okLon := r.degrees(g[exifTagGPSLon])
		if okLat && okLon {
			if r.ascii(g[exifTagGPSLatRef]) == "S" {
				lat = -lat
			}
			if r.ascii(g[exifTagGPSLonRef]) == "W" {
				lon = -lon
			}
			x.lat, x.lon, x.hasGPS = lat, lon, true
		}
	}
	return x, true
}

// exifTIFF is the TIFF block of a JPEG's EXIF segment, or nil when the bytes
// are not a JPEG or carry none. Only the markers before the image data are
// read, and every length is checked.
func exifTIFF(data []byte) []byte {
	if len(data) < 4 || data[0] != 0xFF || data[1] != 0xD8 {
		return nil
	}
	i := 2
	for i+4 <= len(data) {
		if data[i] != 0xFF {
			return nil
		}
		marker := data[i+1]
		if marker == 0xD8 || marker == 0x01 || (marker >= 0xD0 && marker <= 0xD7) {
			i += 2 // markers with no length
			continue
		}
		if marker == 0xDA || marker == 0xD9 {
			return nil // the image data: no EXIF before it
		}
		n := int(binary.BigEndian.Uint16(data[i+2 : i+4]))
		if n < 2 || i+2+n > len(data) {
			return nil
		}
		seg := data[i+4 : i+2+n]
		if marker == 0xE1 && len(seg) >= 6 && string(seg[:6]) == "Exif\x00\x00" {
			return seg[6:]
		}
		i += 2 + n
	}
	return nil
}

// tiffReader reads directory entries out of one TIFF block.
type tiffReader struct {
	t  []byte
	bo binary.ByteOrder
}

// tiffEntry is one directory entry: its type, count and the 4-byte value
// field (the value itself when it fits, else its offset).
type tiffEntry struct {
	typ   uint16
	count uint32
	field []byte
}

func newTIFFReader(t []byte) (tiffReader, bool) {
	if len(t) < 8 {
		return tiffReader{}, false
	}
	var bo binary.ByteOrder
	switch string(t[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return tiffReader{}, false
	}
	if bo.Uint16(t[2:4]) != 42 {
		return tiffReader{}, false
	}
	return tiffReader{t: t, bo: bo}, true
}

// dir reads the directory at off into its entries by tag. An offset outside
// the block, or entries past its end, read as fewer entries, never an error.
func (r tiffReader) dir(off int64) map[uint16]tiffEntry {
	out := map[uint16]tiffEntry{}
	if off < 8 || off+2 > int64(len(r.t)) {
		return out
	}
	n := int64(r.bo.Uint16(r.t[off : off+2]))
	if n > exifMaxEntries {
		n = exifMaxEntries
	}
	for e := int64(0); e < n; e++ {
		at := off + 2 + e*12
		if at+12 > int64(len(r.t)) {
			break
		}
		out[r.bo.Uint16(r.t[at:at+2])] = tiffEntry{
			typ:   r.bo.Uint16(r.t[at+2 : at+4]),
			count: r.bo.Uint32(r.t[at+4 : at+8]),
			field: r.t[at+8 : at+12],
		}
	}
	return out
}

// value is an entry's bytes when its type has size unit, or nil: a size past
// exifMaxValueBytes or outside the block is nil, the size computed in 64 bits
// so a huge count cannot wrap it small.
func (r tiffReader) value(e tiffEntry, typ uint16, unit int64) []byte {
	if e.field == nil || e.typ != typ || e.count == 0 {
		return nil
	}
	size := unit * int64(e.count)
	if size > exifMaxValueBytes {
		return nil
	}
	if size <= 4 {
		return e.field[:size]
	}
	off := int64(r.bo.Uint32(e.field))
	if off < 0 || off+size > int64(len(r.t)) {
		return nil
	}
	return r.t[off : off+size]
}

// ascii is an ASCII entry as a trimmed string, "" otherwise.
func (r tiffReader) ascii(e tiffEntry) string {
	v := r.value(e, 2, 1)
	if i := bytes.IndexByte(v, 0); i >= 0 {
		v = v[:i]
	}
	var b strings.Builder
	for _, c := range v {
		if c >= 0x20 && c < 0x7F {
			b.WriteByte(c)
		}
	}
	return strings.TrimSpace(b.String())
}

// long is a LONG entry's first value, the offset a sub-directory pointer
// holds; -1 when the entry is not one.
func (r tiffReader) long(e tiffEntry) int64 {
	v := r.value(e, 4, 4)
	if len(v) < 4 {
		return -1
	}
	return int64(r.bo.Uint32(v))
}

// short is a SHORT entry's first value as text, "" otherwise.
func (r tiffReader) short(e tiffEntry) string {
	v := r.value(e, 3, 2)
	if len(v) < 2 {
		return ""
	}
	return fmt.Sprintf("%d", r.bo.Uint16(v))
}

// rational is a RATIONAL entry's first value as "num/den", "" otherwise.
func (r tiffReader) rational(e tiffEntry) string {
	v := r.value(e, 5, 8)
	if len(v) < 8 {
		return ""
	}
	return fmt.Sprintf("%d/%d", r.bo.Uint32(v[:4]), r.bo.Uint32(v[4:8]))
}

// degrees is a GPS coordinate (three RATIONALs: degrees, minutes, seconds) in
// decimal degrees.
func (r tiffReader) degrees(e tiffEntry) (float64, bool) {
	if e.count != 3 {
		return 0, false
	}
	v := r.value(e, 5, 8)
	if len(v) < 24 {
		return 0, false
	}
	var parts [3]float64
	for i := range parts {
		num, den := r.bo.Uint32(v[i*8:]), r.bo.Uint32(v[i*8+4:])
		if den == 0 {
			return 0, false
		}
		parts[i] = float64(num) / float64(den)
	}
	return parts[0] + parts[1]/60 + parts[2]/3600, true
}
