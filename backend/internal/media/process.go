package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp" // registers the webp decoder
)

// Image limits (01 §1.6): a cover is at least 320×180, at most 8000 px a side and at most 40 MP in total (the
// memory bound of a decode, see Service.Register).
const (
	MaxBytes  = 10 << 20
	maxPixels = 40_000_000
	// scratchBudget bounds the Catmull-Rom scratch buffer of one variant (see processImage).
	scratchBudget = 128 << 20
	minWidth      = 320
	minHeight     = 180
	maxSide       = 8000
	origQ         = 85
	variantQ      = 82
)

// Widths of the JPEG variants; a variant wider than the image is never made (no upscale).
var variantWidths = []int{480, 960, 1600}

// Failure codes stored in media_asset.error.
const (
	CodeInvalid  = "MEDIA_INVALID"
	CodeTooLarge = "MEDIA_TOO_LARGE"
	CodeType     = "MEDIA_TYPE"
)

var errTooLarge = errors.New("media: object too large")

// processed is a re-encoded upload: the original (JPEG, or PNG for a PNG) and the JPEG width variants.
type processed struct {
	ext           string // "jpg" | "png"
	orig          []byte
	width, height int
	variants      map[int][]byte // width → JPEG
}

// Ext is the stored original's extension for an uploaded mime: a PNG stays PNG, the rest become JPEG.
func Ext(mime string) string {
	if mime == "image/png" {
		return "png"
	}
	return "jpg"
}

// processImage checks and re-encodes an upload (pure; media.process does the I/O). Re-encoding drops every
// metadata block (EXIF, ICC, comments) and anything appended to or smuggled in the file (polyglots); only the
// decoded pixels survive. Returns a failure code instead of an error for content we refuse.
func processImage(data []byte, declared string) (*processed, string) {
	if len(data) > MaxBytes {
		return nil, CodeTooLarge
	}
	if http.DetectContentType(data) != declared {
		return nil, CodeType
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || "image/"+format != declared {
		return nil, CodeInvalid
	}
	// size check before the full decode: nothing above 40 MP is ever allocated
	if cfg.Width > maxSide || cfg.Height > maxSide || cfg.Width < 1 || cfg.Height < 1 || cfg.Width*cfg.Height > maxPixels {
		return nil, CodeInvalid
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, CodeInvalid
	}
	if format == "jpeg" {
		src = orient(src, jpegOrientation(data))
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w < minWidth || h < minHeight {
		return nil, CodeInvalid
	}
	out := &processed{ext: Ext(declared), width: w, height: h, variants: map[int][]byte{}}
	var buf bytes.Buffer
	if out.ext == "png" {
		if err := png.Encode(&buf, src); err != nil {
			return nil, CodeInvalid
		}
	} else if err := jpeg.Encode(&buf, flatten(src), &jpeg.Options{Quality: origQ}); err != nil {
		return nil, CodeInvalid
	}
	out.orig = buf.Bytes()
	// Variants, largest first, each from the previous one (a smaller source). Two memory rules:
	//   - the source is halved (ApproxBiLinear at exactly 1/2 averages 2×2 blocks: a box filter) while it is at
	//     least twice the variant's width, so the last resampling step is always < 2× (no aliasing to fear);
	//     a halving that lands exactly on the variant's size is the variant;
	//   - x/image's Catmull-Rom allocates a float scratch of variant width × source height × 32 B. When that is
	//     over scratchBudget (only very tall images: e.g. 1700×8000 → 410 MB), the < 2× step uses ApproxBiLinear,
	//     which needs no scratch, instead. Halving further would throw away the detail the variant needs.
	// The decoded image is released once the first halving / variant replaces it.
	from, fw := src, w
	src = nil
	for i := len(variantWidths) - 1; i >= 0; i-- {
		vw := variantWidths[i]
		if vw > w {
			continue
		}
		vh := max(1, (h*vw+w/2)/w)
		for fw >= 2*vw {
			from = scale(from, fw/2, max(1, from.Bounds().Dy()/2), draw.ApproxBiLinear)
			fw = fw / 2
		}
		var dst *image.RGBA
		if m, ok := from.(*image.RGBA); ok && fw == vw && absDiff(m.Bounds().Dy(), vh) <= 1 {
			dst = m // the halving produced the variant
		} else {
			var k draw.Scaler = draw.CatmullRom
			if int64(vw)*int64(from.Bounds().Dy())*32 > scratchBudget {
				k = draw.ApproxBiLinear
			}
			dst = scale(from, vw, vh, k)
		}
		var vb bytes.Buffer
		if err := jpeg.Encode(&vb, dst, &jpeg.Options{Quality: variantQ}); err != nil {
			return nil, CodeInvalid
		}
		out.variants[vw] = vb.Bytes()
		from, fw = dst, vw
	}
	return out, ""
}

func absDiff(a, b int) int {
	if a > b {
		return a - b
	}
	return b - a
}

// scale draws src at w×h onto white (variants are JPEG: transparency becomes white) with the given scaler.
func scale(src image.Image, w, h int, s draw.Scaler) *image.RGBA {
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(dst, dst.Bounds(), image.White, image.Point{}, draw.Src)
	s.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Over, nil)
	return dst
}

// flatten puts an image with transparency on white (JPEG has no alpha; it would otherwise turn black). Images
// that are already opaque (a JPEG's YCbCr / Gray / CMYK, an opaque RGBA such as orient's output) pass through:
// no copy.
func flatten(src image.Image) image.Image {
	switch m := src.(type) {
	case *image.YCbCr, *image.Gray, *image.CMYK:
		return src
	case *image.RGBA:
		if m.Opaque() {
			return src
		}
	case *image.NRGBA:
		if m.Opaque() {
			return src
		}
	}
	b := src.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(dst, dst.Bounds(), &image.Uniform{C: color.White}, image.Point{}, draw.Src)
	draw.Draw(dst, dst.Bounds(), src, b.Min, draw.Over)
	return dst
}

// jpegOrientation reads the EXIF Orientation tag (1–8) of a JPEG; 1 when absent or unreadable. Re-encoding
// drops EXIF, so the rotation it asks for is applied to the pixels instead (phone photos).
func jpegOrientation(data []byte) int {
	if len(data) < 4 || data[0] != 0xFF || data[1] != 0xD8 {
		return 1
	}
	for i := 2; i+4 <= len(data); {
		if data[i] != 0xFF {
			return 1
		}
		marker := data[i+1]
		if marker == 0xDA || marker == 0xD9 { // start of scan / end: no EXIF before the image data
			return 1
		}
		n := int(binary.BigEndian.Uint16(data[i+2:]))
		if n < 2 || i+2+n > len(data) {
			return 1
		}
		seg := data[i+4 : i+2+n]
		if marker == 0xE1 && len(seg) > 14 && string(seg[:6]) == "Exif\x00\x00" {
			return tiffOrientation(seg[6:])
		}
		i += 2 + n
	}
	return 1
}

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
	off := int(bo.Uint32(t[4:]))
	if off < 8 || off+2 > len(t) {
		return 1
	}
	count := int(bo.Uint16(t[off:]))
	for k := 0; k < count; k++ {
		e := off + 2 + 12*k
		if e+12 > len(t) {
			return 1
		}
		if bo.Uint16(t[e:]) == 0x0112 {
			if v := int(bo.Uint16(t[e+8:])); v >= 1 && v <= 8 {
				return v
			}
			return 1
		}
	}
	return 1
}

// orient applies an EXIF orientation (2–8) to the pixels: one new opaque *image.RGBA (the decoded image can be
// collected afterwards), written through its Pix slice. A JPEG decodes to YCbCr or Gray, both read by index;
// anything else (CMYK) goes through the generic color path.
func orient(src image.Image, o int) image.Image {
	if o <= 1 || o > 8 {
		return src
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	dw, dh := w, h
	if o >= 5 {
		dw, dh = h, w
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	pix, stride := dst.Pix, dst.Stride
	// dest maps a source pixel (x, y) to its destination offset in pix
	dest := func(x, y int) int {
		var dx, dy int
		switch o {
		case 2:
			dx, dy = w-1-x, y
		case 3:
			dx, dy = w-1-x, h-1-y
		case 4:
			dx, dy = x, h-1-y
		case 5:
			dx, dy = y, x
		case 6:
			dx, dy = h-1-y, x
		case 7:
			dx, dy = h-1-y, w-1-x
		default: // 8
			dx, dy = y, w-1-x
		}
		return dy*stride + dx*4
	}
	switch m := src.(type) {
	case *image.YCbCr:
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				yi := m.YOffset(b.Min.X+x, b.Min.Y+y)
				ci := m.COffset(b.Min.X+x, b.Min.Y+y)
				r, g, bb := color.YCbCrToRGB(m.Y[yi], m.Cb[ci], m.Cr[ci])
				d := dest(x, y)
				pix[d], pix[d+1], pix[d+2], pix[d+3] = r, g, bb, 0xff
			}
		}
	case *image.Gray:
		for y := 0; y < h; y++ {
			row := m.Pix[y*m.Stride : y*m.Stride+w]
			for x, v := range row {
				d := dest(x, y)
				pix[d], pix[d+1], pix[d+2], pix[d+3] = v, v, v, 0xff
			}
		}
	default:
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				r, g, bb, _ := src.At(b.Min.X+x, b.Min.Y+y).RGBA()
				d := dest(x, y)
				pix[d], pix[d+1], pix[d+2], pix[d+3] = uint8(r>>8), uint8(g>>8), uint8(bb>>8), 0xff
			}
		}
	}
	return dst
}
