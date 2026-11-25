package media

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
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
