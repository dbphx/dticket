package media

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// testImage is a w×h gradient (some structure, so the encoders have work to do).
func testImage(w, h int) *image.RGBA {
	m := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			m.Set(x, y, color.RGBA{uint8(x), uint8(y), uint8(x + y), 255})
		}
	}
	return m
}

func jpegOf(t testing.TB, w, h int) []byte {
	var b bytes.Buffer
	require.NoError(t, jpeg.Encode(&b, testImage(w, h), &jpeg.Options{Quality: 90}))
	return b.Bytes()
}

func pngOf(t testing.TB, w, h int) []byte {
	var b bytes.Buffer
	require.NoError(t, png.Encode(&b, testImage(w, h)))
	return b.Bytes()
}

// WithExif inserts an APP1 EXIF segment (big-endian TIFF, IFD0 with Orientation and a Make string) after SOI.
func WithExif(j []byte, orientation uint16) []byte {
	tiff := []byte("MM\x00\x2a\x00\x00\x00\x08")
	ifd := make([]byte, 2+12*2+4)
	binary.BigEndian.PutUint16(ifd[0:], 2)
	// 0x0112 Orientation SHORT 1
	binary.BigEndian.PutUint16(ifd[2:], 0x0112)
	binary.BigEndian.PutUint16(ifd[4:], 3)
	binary.BigEndian.PutUint32(ifd[6:], 1)
	binary.BigEndian.PutUint16(ifd[10:], orientation)
	// 0x010F Make ASCII 4 "GPS\0" (inline)
	binary.BigEndian.PutUint16(ifd[14:], 0x010F)
	binary.BigEndian.PutUint16(ifd[16:], 2)
	binary.BigEndian.PutUint32(ifd[18:], 4)
	copy(ifd[22:], "GPS\x00")
	payload := append([]byte("Exif\x00\x00"), append(tiff, ifd...)...)
	seg := []byte{0xFF, 0xE1, 0, 0}
	binary.BigEndian.PutUint16(seg[2:], uint16(len(payload)+2))
	seg = append(seg, payload...)
	out := append([]byte{}, j[:2]...)
	out = append(out, seg...)
	return append(out, j[2:]...)
}

func dims(t testing.TB, b []byte) (int, int) {
	c, _, err := image.DecodeConfig(bytes.NewReader(b))
	require.NoError(t, err)
	return c.Width, c.Height
}

func TestNoUpscale(t *testing.T) {
	out, code := processImage(jpegOf(t, 600, 400), "image/jpeg")
	require.Empty(t, code)
	require.Equal(t, "jpg", out.ext)
	require.Len(t, out.variants, 1, "a 600 px image only gets w480")
	w, h := dims(t, out.variants[480])
	require.Equal(t, 480, w)
	require.Equal(t, 320, h)
	w, h = dims(t, out.orig)
	require.Equal(t, [2]int{600, 400}, [2]int{w, h})

	out, code = processImage(jpegOf(t, 1700, 900), "image/jpeg")
	require.Empty(t, code)
	require.Len(t, out.variants, 3)
	w, _ = dims(t, out.variants[1600])
	require.Equal(t, 1600, w)
}

func TestProcessStripsExifAndOrients(t *testing.T) {
	src := WithExif(jpegOf(t, 500, 340), 6) // 6: rotate 90° clockwise to display
	require.Equal(t, 6, jpegOrientation(src))
	require.Contains(t, string(src), "Exif\x00\x00")
	out, code := processImage(src, "image/jpeg")
	require.Empty(t, code)
	require.NotContains(t, string(out.orig), "Exif")
	require.NotContains(t, string(out.variants[480]), "Exif")
	w, h := dims(t, out.orig)
	require.Equal(t, [2]int{340, 500}, [2]int{w, h}, "orientation applied, then dropped with the EXIF")
	require.Equal(t, 340, out.width)
}

func TestProcessRefuses(t *testing.T) {
	_, code := processImage([]byte("hello, this is not an image at all"), "image/jpeg")
	require.Equal(t, CodeType, code)
	_, code = processImage(pngOf(t, 400, 300), "image/jpeg")
	require.Equal(t, CodeType, code, "the bytes must be what was presigned")
	_, code = processImage(pngOf(t, 100, 100), "image/png")
	require.Equal(t, CodeInvalid, code, "below 320×180")
	j := jpegOf(t, 400, 300)
	_, code = processImage(j[:len(j)/3], "image/jpeg")
	require.Equal(t, CodeInvalid, code, "truncated")
	_, code = processImage(make([]byte, MaxBytes+1), "image/jpeg")
	require.Equal(t, CodeTooLarge, code)

	// a polyglot (a valid JPEG with a script appended) is re-encoded: the payload does not survive
	poly := append(jpegOf(t, 400, 300), []byte("<script>alert(1)</script>")...)
	out, code := processImage(poly, "image/jpeg")
	require.Empty(t, code)
	require.NotContains(t, string(out.orig), "<script>")
}

func TestPNGStaysPNG(t *testing.T) {
	out, code := processImage(pngOf(t, 500, 300), "image/png")
	require.Empty(t, code)
	require.Equal(t, "png", out.ext)
	_, f, err := image.Decode(bytes.NewReader(out.orig))
	require.NoError(t, err)
	require.Equal(t, "png", f)
	_, f, err = image.Decode(bytes.NewReader(out.variants[480]))
	require.NoError(t, err)
	require.Equal(t, "jpeg", f)
}

func TestKeysAndURLs(t *testing.T) {
	k := origKey("0193a1b2-0000-7000-8000-000000000001", mustTime("2026-03-05T10:00:00Z"), "jpg")
	require.Equal(t, "media/2026/03/0193a1b2-0000-7000-8000-000000000001.jpg", k)
	require.Equal(t, "media/2026/03/0193a1b2-0000-7000-8000-000000000001_w480.jpg", variantKey(k, 480))
	require.Equal(t, "media/2026/03/x_w960.jpg", variantKey("media/2026/03/x.png", 960))

	u, s := URLs("http://cdn/", map[string]string{"orig": "media/a.jpg", "w480": "media/a_w480.jpg", "w960": "media/a_w960.jpg"})
	require.Equal(t, "http://cdn/media/a_w960.jpg", *u)
	require.Equal(t, "http://cdn/media/a_w480.jpg 480w, http://cdn/media/a_w960.jpg 960w", *s)
	u, s = URLs("http://cdn", map[string]string{"orig": "media/a.jpg"})
	require.Equal(t, "http://cdn/media/a.jpg", *u)
	require.Nil(t, s)
	u, s = URLs("", map[string]string{"orig": "media/a.jpg"})
	require.Nil(t, u)
	require.Nil(t, s)
}

func mustTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

// withSOFSize rewrites a baseline JPEG's frame header (SOF0) to claim w×h: DecodeConfig reads only that.
func withSOFSize(t *testing.T, j []byte, w, h int) []byte {
	out := append([]byte(nil), j...)
	for i := 2; i+9 < len(out); i++ {
		if out[i] == 0xFF && out[i+1] == 0xC0 {
			binary.BigEndian.PutUint16(out[i+5:], uint16(h))
			binary.BigEndian.PutUint16(out[i+7:], uint16(w))
			return out
		}
	}
	t.Fatal("no SOF0")
	return nil
}

func TestProcessPixelCap(t *testing.T) {
	j := jpegOf(t, 400, 300)
	c, _, err := image.DecodeConfig(bytes.NewReader(withSOFSize(t, j, 7000, 6000)))
	require.NoError(t, err)
	require.Equal(t, 7000, c.Width)
	_, code := processImage(withSOFSize(t, j, 7000, 6000), "image/jpeg") // 42 MP, each side ≤ 8000
	require.Equal(t, CodeInvalid, code, "over 40 MP is refused before the full decode")
	_, code = processImage(withSOFSize(t, j, 8001, 300), "image/jpeg")
	require.Equal(t, CodeInvalid, code)
}

// An EXIF-rotated 12 MP JPEG: orient makes exactly one RGBA (written through Pix, no per-pixel boxing) and
// flatten passes that opaque RGBA through (no second copy).
func TestOrientOneCopy(t *testing.T) {
	const w, h = 4000, 3000
	src, _, err := image.Decode(bytes.NewReader(jpegOf(t, w, h)))
	require.NoError(t, err)
	_, isYCbCr := src.(*image.YCbCr)
	require.True(t, isYCbCr)
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	allocs := testing.AllocsPerRun(1, func() { _ = flatten(orient(src, 6)) })
	runtime.ReadMemStats(&after)
	rgba := uint64(w * h * 4)
	got := (after.TotalAlloc - before.TotalAlloc) / 2 // AllocsPerRun runs the function twice (warm-up + 1)
	t.Logf("orient+flatten: %.0f allocs, %d MB per run (one RGBA is %d MB)", allocs, got>>20, rgba>>20)
	require.LessOrEqual(t, allocs, 5.0, "no per-pixel allocation")
	require.Less(t, got, rgba+rgba/10, "one RGBA, no second copy")

	// the rotation is right: 6 = 90° clockwise, the bottom-left source pixel lands top-left
	small := testImage(3, 2)
	o := orient(small, 6).(*image.RGBA)
	require.Equal(t, image.Rect(0, 0, 2, 3), o.Bounds())
	require.Equal(t, small.At(0, 1), o.At(0, 0))
	require.Equal(t, small.At(0, 0), o.At(1, 0))
	require.Equal(t, small.At(2, 0), o.At(1, 2))
	for k := 2; k <= 8; k++ { // the typed YCbCr path agrees with the generic one (At) for every orientation
		y, _, err := image.Decode(bytes.NewReader(jpegOf(t, 7, 5)))
		require.NoError(t, err)
		fast := orient(y, k).(*image.RGBA)
		slow := orient(asNRGBA(y), k).(*image.RGBA)
		require.Equal(t, slow.Bounds(), fast.Bounds(), "orientation %d", k)
		for i := range fast.Pix {
			d := int(fast.Pix[i]) - int(slow.Pix[i])
			require.LessOrEqual(t, d*d, 1, "orientation %d byte %d", k, i)
		}
	}
}

// asNRGBA copies to a type orient reads through the generic path.
func asNRGBA(src image.Image) image.Image {
	m := image.NewNRGBA(src.Bounds())
	for y := src.Bounds().Min.Y; y < src.Bounds().Max.Y; y++ {
		for x := src.Bounds().Min.X; x < src.Bounds().Max.X; x++ {
			m.Set(x, y, src.At(x, y))
		}
	}
	return m
}

// The whole job on a rotated 12 MP photo stays within a few RGBA sizes (scratch buffers of the scaler included).
func TestProcessOrientedBounded(t *testing.T) {
	const w, h = 4000, 3000
	src := WithExif(jpegOf(t, w, h), 6)
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	out, code := processImage(src, "image/jpeg")
	runtime.ReadMemStats(&after)
	require.Empty(t, code)
	require.Equal(t, [2]int{h, w}, [2]int{out.width, out.height})
	got := after.TotalAlloc - before.TotalAlloc
	t.Logf("processImage allocated %d MB", got>>20)
	require.Less(t, got, uint64(4*w*h*4), "bounded: was ≈ 10 RGBA sizes before the halving / cascade / scratch budget")
}

// A tall image under the pixel cap (1700×8000, 13.6 MP) must not reach the 1600 variant through a Catmull-Rom
// scratch of 1600 × 8000 × 32 B = 410 MB: the scratch budget switches that step to bilinear.
func TestProcessTallBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("13.6 MP encode/decode")
	}
	const w, h = 1700, 8000
	src := jpegOf(t, w, h)
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	out, code := processImage(src, "image/jpeg")
	runtime.ReadMemStats(&after)
	require.Empty(t, code)
	require.Len(t, out.variants, 3)
	vw, vh := dims(t, out.variants[1600])
	require.Equal(t, [2]int{1600, 7529}, [2]int{vw, vh})
	vw, vh = dims(t, out.variants[480])
	require.Equal(t, [2]int{480, 2259}, [2]int{vw, vh})
	got := after.TotalAlloc - before.TotalAlloc
	t.Logf("processImage allocated %d MB in total", got>>20)
	require.Less(t, got, uint64(256<<20), "no 410 MB scratch: total under 256 MB (was 707 MB)")
}
