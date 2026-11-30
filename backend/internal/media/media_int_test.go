//go:build int

package media_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/catalogadmin"
	"github.com/dticket/backend/internal/media"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/internal/wr/adapters"
)

var bg = context.Background()

const staff = "00000000-0000-4000-8000-0000000000a1"
const cdn = "http://cdn.test"

type object struct {
	data   []byte
	ct, cc string
}

// harness: the admin routes and the media service on a real Postgres and a store (SeaweedFS, or in memory).
// get / count take a key of either bucket: uploads/… is the upload bucket, media/… the media bucket.
type harness struct {
	h     http.Handler
	pool  *pgxpool.Pool
	svc   *media.Service
	put   func(t *testing.T, url string, headers map[string]string, body []byte) int // the browser's PUT
	get   func(key string) (object, bool)
	count func(prefix string) int
}

func startPG(t *testing.T) *pgxpool.Pool {
	pool, err := platform.NewPGPool(bg, testkit.CatalogURL(t, testkit.StartPG(t)), 6, 3*time.Second) // media is catalog's
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}

func mount(t *testing.T, h *harness, store media.Store) {
	h.svc = media.NewService(h.pool, store, cdn, slog.New(slog.DiscardHandler))
	r := chi.NewRouter()
	catalogadmin.New(catalogadmin.NewRepo(h.pool), adapters.MockStaffAuth{}, slog.New(slog.DiscardHandler)).WithMedia(h.svc).Mount(r)
	h.h = r
}

// bucketOf: the bucket of a key in the real store.
func bucketOf(key string) string {
	if strings.HasPrefix(key, "uploads/") {
		return testkit.S3UploadBucket
	}
	return testkit.S3Bucket
}

// startS3: the real thing (SeaweedFS; presigned URLs signed for the store's own address).
func startS3(t *testing.T) *harness {
	endpoint, ak, sk := testkit.StartS3(t)
	store, err := media.NewS3Store(media.StoreConfig{Endpoint: endpoint, PublicEndpoint: "http://" + endpoint, AccessKey: ak,
		SecretKey: sk, Bucket: testkit.S3Bucket, UploadBucket: testkit.S3UploadBucket})
	require.NoError(t, err)
	cl, err := minio.New(endpoint, &minio.Options{Creds: credentials.NewStaticV4(ak, sk, ""), Region: "us-east-1"})
	require.NoError(t, err)
	h := &harness{pool: startPG(t)}
	mount(t, h, store)
	h.put = func(t *testing.T, url string, headers map[string]string, body []byte) int {
		req, err := http.NewRequest("PUT", url, bytes.NewReader(body))
		require.NoError(t, err)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
		return res.StatusCode
	}
	h.get = func(key string) (object, bool) {
		o, err := cl.GetObject(bg, bucketOf(key), key, minio.GetObjectOptions{})
		if err != nil {
			return object{}, false
		}
		defer o.Close()
		b, err := io.ReadAll(o)
		if err != nil {
			return object{}, false
		}
		st, _ := o.Stat()
		return object{data: b, ct: st.ContentType, cc: st.Metadata.Get("Cache-Control")}, true
	}
	h.count = func(prefix string) int {
		n := 0
		for o := range cl.ListObjects(bg, bucketOf(prefix), minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
			if o.Err == nil {
				n++
			}
		}
		return n
	}
	return h
}

// memStore is an in-memory Store: the PUT of a presigned URL lands directly (no signature to check, so a
// body of another size than the signed one lands too: the job's own size check is what refuses it). objs holds
// both buckets; the keys do not overlap (uploads/… vs media/…), and the methods only touch their own bucket's prefix.
type memStore struct {
	mu   sync.Mutex
	objs map[string]object
}

func upload(key string) bool { return strings.HasPrefix(key, "uploads/") }

func (s *memStore) PresignUpload(_ context.Context, key, ct string, _ int64, _ time.Duration) (string, map[string]string, error) {
	return "mem://" + key, map[string]string{"Content-Type": ct}, nil
}
func (s *memStore) StatUpload(_ context.Context, key string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.objs[key]
	if !ok || !upload(key) {
		return 0, media.ErrNoObject
	}
	return int64(len(o.data)), nil
}
func (s *memStore) GetUpload(_ context.Context, key string, max int64) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.objs[key]
	if !ok || !upload(key) {
		return nil, media.ErrNoObject
	}
	return o.data, nil
}
func (s *memStore) PutMedia(_ context.Context, key string, data []byte, ct, cc string) error {
	if upload(key) {
		return errors.New("memStore: PutMedia into the upload bucket")
	}
	return s.put(key, data, ct, cc)
}
func (s *memStore) DeleteMedia(_ context.Context, key string) error {
	if upload(key) {
		return errors.New("memStore: DeleteMedia in the upload bucket")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.objs, key)
	return nil
}
func (s *memStore) put(key string, data []byte, ct, cc string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objs[key] = object{data: append([]byte(nil), data...), ct: ct, cc: cc}
	return nil
}
func (s *memStore) DeleteUpload(_ context.Context, key string) error {
	if !upload(key) {
		return errors.New("memStore: DeleteUpload outside the upload bucket")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.objs, key)
	return nil
}

func startMem(t *testing.T) *harness {
	st := &memStore{objs: map[string]object{}}
	h := &harness{pool: startPG(t)}
	mount(t, h, st)
	h.put = func(t *testing.T, url string, headers map[string]string, body []byte) int {
		_ = st.put(strings.TrimPrefix(url, "mem://"), body, headers["Content-Type"], "")
		return 200
	}
	h.get = func(key string) (object, bool) {
		st.mu.Lock()
		defer st.mu.Unlock()
		o, ok := st.objs[key]
		return o, ok
	}
	h.count = func(prefix string) int {
		st.mu.Lock()
		defer st.mu.Unlock()
		n := 0
		for k := range st.objs {
			if strings.HasPrefix(k, prefix) {
				n++
			}
		}
		return n
	}
	return h
}

type resp struct {
	code int
	body map[string]any
	raw  string
}

func (r resp) errCode() string {
	e, _ := r.body["error"].(map[string]any)
	c, _ := e["code"].(string)
	return c
}

func (h *harness) api(method, path string, body any) resp {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-Dev-Staff", staff)
	rec := httptest.NewRecorder()
	h.h.ServeHTTP(rec, req)
	out := resp{code: rec.Code, raw: rec.Body.String()}
	_ = json.Unmarshal(rec.Body.Bytes(), &out.body)
	return out
}

// upload: presign, PUT, complete; returns the id.
func (h *harness) upload(t *testing.T, mime string, data []byte) string {
	t.Helper()
	r := h.api("POST", "/v1/admin/media/presign", map[string]any{"mime": mime, "bytes": len(data)})
	require.Equal(t, 201, r.code, r.raw)
	id := r.body["id"].(string)
	hdr := map[string]string{}
	for k, v := range r.body["headers"].(map[string]any) {
		hdr[k] = v.(string)
	}
	require.Equal(t, mime, hdr["Content-Type"])
	require.Equal(t, 200, h.put(t, r.body["uploadUrl"].(string), hdr, data))
	r = h.api("POST", "/v1/admin/media/"+id+"/complete", nil)
	require.Equal(t, 202, r.code, r.raw)
	require.Equal(t, map[string]any{"id": id, "status": "PENDING"}, r.body)
	return id
}

func (h *harness) process(t *testing.T, id string) {
	t.Helper()
	require.NoError(t, h.svc.Process(bg, json.RawMessage(`{"id":"`+id+`"}`)))
}

func (h *harness) status(t *testing.T, id string) resp {
	t.Helper()
	r := h.api("GET", "/v1/admin/media/"+id, nil)
	require.Equal(t, 200, r.code, r.raw)
	return r
}

func gradient(w, hgt int) *image.RGBA {
	m := image.NewRGBA(image.Rect(0, 0, w, hgt))
	for y := 0; y < hgt; y++ {
		for x := 0; x < w; x++ {
			m.Set(x, y, color.RGBA{uint8(x), uint8(y), 90, 255})
		}
	}
	return m
}

func jpegWithExif(t *testing.T, w, hgt int) []byte {
	var b bytes.Buffer
	require.NoError(t, jpeg.Encode(&b, gradient(w, hgt), &jpeg.Options{Quality: 90}))
	j := b.Bytes()
	// APP1 Exif: big-endian TIFF, IFD0 with one ASCII tag (Make "GPS")
	tiff := []byte("MM\x00\x2a\x00\x00\x00\x08")
	ifd := make([]byte, 2+12+4)
	binary.BigEndian.PutUint16(ifd[0:], 1)
	binary.BigEndian.PutUint16(ifd[2:], 0x010F)
	binary.BigEndian.PutUint16(ifd[4:], 2)
	binary.BigEndian.PutUint32(ifd[6:], 4)
	copy(ifd[10:], "GPS\x00")
	payload := append([]byte("Exif\x00\x00"), append(tiff, ifd...)...)
	seg := []byte{0xFF, 0xE1, 0, 0}
	binary.BigEndian.PutUint16(seg[2:], uint16(len(payload)+2))
	out := append(append(append([]byte{}, j[:2]...), append(seg, payload...)...), j[2:]...)
	require.Contains(t, string(out), "Exif\x00\x00")
	return out
}

func pngOf(t *testing.T, w, hgt int) []byte {
	var b bytes.Buffer
	require.NoError(t, png.Encode(&b, gradient(w, hgt)))
	return b.Bytes()
}

// flow: presign → PUT → complete → job → READY with every key stored immutable, no EXIF, upload removed;
// the job is idempotent.
func flow(t *testing.T, h *harness) {
	id := h.upload(t, "image/jpeg", jpegWithExif(t, 1700, 900))
	require.Equal(t, "PENDING", h.status(t, id).body["status"])
	var jobs int
	require.NoError(t, h.pool.QueryRow(bg, `SELECT count(*) FROM job WHERE queue = 'media.process' AND dedupe_key = $1`, "media:"+id).Scan(&jobs))
	require.Equal(t, 1, jobs)
	require.Equal(t, 202, h.api("POST", "/v1/admin/media/"+id+"/complete", nil).code, "a repeat is a no-op")
	require.NoError(t, h.pool.QueryRow(bg, `SELECT count(*) FROM job WHERE queue = 'media.process'`).Scan(&jobs))
	require.Equal(t, 1, jobs)

	h.process(t, id)
	r := h.status(t, id)
	require.Equal(t, "READY", r.body["status"], r.raw)
	var key string
	var created time.Time
	require.NoError(t, h.pool.QueryRow(bg, `SELECT s3_key, created_at FROM media_asset WHERE id = $1`, id).Scan(&key, &created))
	prefix := "media/" + created.UTC().Format("2006/01") + "/" + id
	require.Equal(t, prefix+".jpg", key)
	require.Equal(t, cdn+"/"+prefix+"_w960.jpg", r.body["url"])
	require.EqualValues(t, 1700, r.body["width"])
	require.EqualValues(t, 900, r.body["height"])
	for _, k := range []string{".jpg", "_w480.jpg", "_w960.jpg", "_w1600.jpg"} {
		o, ok := h.get(prefix + k)
		require.True(t, ok, k)
		require.Equal(t, "image/jpeg", o.ct, k)
		require.Equal(t, "public, max-age=31536000, immutable", o.cc, k)
		require.NotContains(t, string(o.data), "Exif", k)
		require.NotContains(t, string(o.data), "GPS", k)
		c, f, err := image.DecodeConfig(bytes.NewReader(o.data))
		require.NoError(t, err, k)
		require.Equal(t, "jpeg", f)
		if k == "_w480.jpg" {
			require.Equal(t, 480, c.Width)
		}
	}
	_, ok := h.get(media.UploadKey(id))
	require.False(t, ok, "the upload is deleted")

	// re-running the job is a no-op
	var updated time.Time
	require.NoError(t, h.pool.QueryRow(bg, `SELECT updated_at FROM media_asset WHERE id = $1`, id).Scan(&updated))
	h.process(t, id)
	var again time.Time
	require.NoError(t, h.pool.QueryRow(bg, `SELECT updated_at FROM media_asset WHERE id = $1`, id).Scan(&again))
	require.True(t, updated.Equal(again))
	require.Equal(t, "READY", h.status(t, id).body["status"])

	// PNG stays PNG; a 600 px image gets w480 only (no upscale)
	id = h.upload(t, "image/png", pngOf(t, 600, 400))
	h.process(t, id)
	r = h.status(t, id)
	require.Equal(t, "READY", r.body["status"], r.raw)
	v := r.body["variants"].(map[string]any)
	require.Len(t, v, 2)
	require.True(t, strings.HasSuffix(v["orig"].(string), id+".png"))
	require.True(t, strings.HasSuffix(v["w480"].(string), id+"_w480.jpg"))
	require.Equal(t, v["orig"], r.body["url"], "no w960: the original")
}

// rejects: the job refuses content that is not what was presigned, or too small; nothing is stored.
func rejects(t *testing.T, h *harness) {
	r := h.api("POST", "/v1/admin/media/presign", map[string]any{"mime": "image/svg+xml", "bytes": 100})
	require.Equal(t, 415, r.code, r.raw)
	require.Equal(t, "MEDIA_TYPE", r.errCode())
	r = h.api("POST", "/v1/admin/media/presign", map[string]any{"mime": "image/jpeg", "bytes": 11 << 20})
	require.Equal(t, 413, r.code, r.raw)
	require.Equal(t, "MEDIA_TOO_LARGE", r.errCode())
	require.Equal(t, 400, h.api("POST", "/v1/admin/media/presign", map[string]any{"mime": "image/jpeg", "bytes": 0}).code)
	require.Equal(t, 400, h.api("POST", "/v1/admin/media/presign", map[string]any{"mime": "image/jpeg"}).code)

	// complete before the PUT: 409, still PENDING; unknown id 404
	r = h.api("POST", "/v1/admin/media/presign", map[string]any{"mime": "image/jpeg", "bytes": 1000})
	require.Equal(t, 201, r.code, r.raw)
	r = h.api("POST", "/v1/admin/media/"+r.body["id"].(string)+"/complete", nil)
	require.Equal(t, 409, r.code, r.raw)
	require.Equal(t, "MEDIA_NOT_UPLOADED", r.errCode())
	require.Equal(t, 404, h.api("GET", "/v1/admin/media/00000000-0000-4000-8000-000000000999", nil).code)
	require.Equal(t, 404, h.api("POST", "/v1/admin/media/00000000-0000-4000-8000-000000000999/complete", nil).code)

	failed := func(mime string, data []byte, code string) {
		t.Helper()
		id := h.upload(t, mime, data)
		h.process(t, id)
		r := h.status(t, id)
		require.Equal(t, "FAILED", r.body["status"], r.raw)
		require.Equal(t, code, r.body["error"])
		require.Nil(t, r.body["url"])
		_, ok := h.get(media.UploadKey(id))
		require.False(t, ok, "the refused upload is deleted")
		h.process(t, id) // final
		require.Equal(t, "FAILED", h.status(t, id).body["status"])
	}
	failed("image/jpeg", []byte(strings.Repeat("this is a text file, not an image\n", 40)), "MEDIA_TYPE")
	failed("image/png", pngOf(t, 100, 100), "MEDIA_INVALID")
	failed("image/jpeg", pngOf(t, 400, 300), "MEDIA_TYPE")
	require.Equal(t, 0, h.count("media/"), "nothing stored")
}

func TestMediaPresignCompleteProcess(t *testing.T) { flow(t, startS3(t)) }

func TestMediaUploadRejects(t *testing.T) {
	h := startS3(t)
	rejects(t, h)

	// the signature binds Content-Type and Content-Length: the store refuses anything else
	data := jpegWithExif(t, 400, 300)
	r := h.api("POST", "/v1/admin/media/presign", map[string]any{"mime": "image/jpeg", "bytes": len(data)})
	require.Equal(t, 201, r.code, r.raw)
	url := r.body["uploadUrl"].(string)
	require.Equal(t, 403, h.put(t, url, map[string]string{"Content-Type": "image/jpeg"}, data[:len(data)-10]), "shorter than signed")
	require.Equal(t, 403, h.put(t, url, map[string]string{"Content-Type": "image/jpeg"}, append(data, 0, 0)), "longer than signed")
	require.Equal(t, 403, h.put(t, url, map[string]string{"Content-Type": "text/html"}, data), "another Content-Type")
	require.Equal(t, 0, h.count("uploads/"))
	require.Equal(t, 200, h.put(t, url, map[string]string{"Content-Type": "image/jpeg"}, data))
}

// The same flow on an in-memory store: the job and its database side without the S3 server.
func TestMediaFlowMemStore(t *testing.T) {
	flow(t, startMem(t))
	rejects(t, startMem(t))
}

// An upload of another size than the presigned one is refused by the job (MEDIA_INVALID), whatever the store
// checks: memStore lands any body, like a store that does not enforce the signed Content-Length.
func TestMediaProcessSizeMismatch(t *testing.T) {
	h := startMem(t)
	data := jpegWithExif(t, 400, 300)
	for _, body := range [][]byte{data[:len(data)-10], append(append([]byte(nil), data...), 0, 0)} {
		r := h.api("POST", "/v1/admin/media/presign", map[string]any{"mime": "image/jpeg", "bytes": len(data)})
		require.Equal(t, 201, r.code, r.raw)
		id := r.body["id"].(string)
		require.Equal(t, 200, h.put(t, r.body["uploadUrl"].(string), map[string]string{"Content-Type": "image/jpeg"}, body))
		require.Equal(t, 202, h.api("POST", "/v1/admin/media/"+id+"/complete", nil).code)
		h.process(t, id)
		st := h.status(t, id)
		require.Equal(t, "FAILED", st.body["status"], st.raw)
		require.Equal(t, "MEDIA_INVALID", st.body["error"])
		_, ok := h.get(media.UploadKey(id))
		require.False(t, ok, "the refused upload is deleted")
	}
	require.Equal(t, 0, h.count("media/"), "nothing stored")
}

// hookStore wraps a memStore with test hooks at the steps of the job.
type hookStore struct {
	*memStore
	onGet func(ctx context.Context, data []byte) []byte // may replace the body GetUpload returns
	onPut func()                                        // before each PutMedia
}

func (s *hookStore) GetUpload(ctx context.Context, key string, max int64) ([]byte, error) {
	b, err := s.memStore.GetUpload(ctx, key, max)
	if err == nil && s.onGet != nil {
		b = s.onGet(ctx, b)
	}
	return b, err
}

func (s *hookStore) PutMedia(ctx context.Context, key string, data []byte, ct, cc string) error {
	if s.onPut != nil {
		s.onPut()
	}
	return s.memStore.PutMedia(ctx, key, data, ct, cc)
}

func startHook(t *testing.T) (*harness, *hookStore) {
	st := &hookStore{memStore: &memStore{objs: map[string]object{}}}
	h := &harness{pool: startPG(t)}
	mount(t, h, st)
	h.put = func(t *testing.T, url string, headers map[string]string, body []byte) int {
		_ = st.put(strings.TrimPrefix(url, "mem://"), body, headers["Content-Type"], "")
		return 200
	}
	h.get = func(key string) (object, bool) {
		st.mu.Lock()
		defer st.mu.Unlock()
		o, ok := st.objs[key]
		return o, ok
	}
	h.count = func(prefix string) int {
		st.mu.Lock()
		defer st.mu.Unlock()
		n := 0
		for k := range st.objs {
			if strings.HasPrefix(k, prefix) {
				n++
			}
		}
		return n
	}
	return h, st
}

// The body the store hands out must be exactly the presigned size even when stat said so (object replaced
// between stat and get, a store that streams another length).
func TestMediaProcessBodyLengthMismatch(t *testing.T) {
	h, st := startHook(t)
	st.onGet = func(_ context.Context, b []byte) []byte { return append(append([]byte(nil), b...), 0, 0) } // trailing bytes still decode: only the length check refuses
	id := h.upload(t, "image/jpeg", jpegWithExif(t, 400, 300))
	h.process(t, id)
	r := h.status(t, id)
	require.Equal(t, "FAILED", r.body["status"], r.raw)
	require.Equal(t, "MEDIA_INVALID", r.body["error"])
	require.Equal(t, 0, h.count("media/"), "nothing stored")
}

// Process vs ExpireAbandoned: the sweep fails the row while the job is decoding. The job writes nothing.
func TestMediaProcessRowFailedMeanwhile(t *testing.T) {
	h, st := startHook(t)
	id := h.upload(t, "image/jpeg", jpegWithExif(t, 400, 300))
	st.onGet = func(_ context.Context, b []byte) []byte {
		_, err := h.pool.Exec(bg, `UPDATE media_asset SET status = 'FAILED', error = 'MEDIA_ABANDONED' WHERE id = $1`, id)
		require.NoError(t, err)
		return b
	}
	h.process(t, id)
	require.Equal(t, 0, h.count("media/"), "no variant written for a row that is no longer PENDING")
	require.Equal(t, "MEDIA_ABANDONED", h.status(t, id).body["error"])
}

// The sweep wins between the first variant write and the final UPDATE: the variants written are removed.
func TestMediaProcessLostRaceDeletesVariants(t *testing.T) {
	h, st := startHook(t)
	id := h.upload(t, "image/jpeg", jpegWithExif(t, 1000, 600))
	var once sync.Once
	st.onPut = func() {
		once.Do(func() {
			_, err := h.pool.Exec(bg, `UPDATE media_asset SET status = 'FAILED', error = 'MEDIA_ABANDONED' WHERE id = $1`, id)
			require.NoError(t, err)
		})
	}
	h.process(t, id)
	require.Equal(t, 0, h.count("media/"), "variants of the lost race are deleted")
	r := h.status(t, id)
	require.Equal(t, "FAILED", r.body["status"])
	require.Equal(t, "MEDIA_ABANDONED", r.body["error"])
}

// The final UPDATE lost, and reading the row's status fails: unknown state, so the variants (maybe a live
// asset's) are not deleted and the job returns the error to be retried.
func TestMediaProcessLostRaceStatusReadFails(t *testing.T) {
	h, st := startHook(t)
	id := h.upload(t, "image/jpeg", jpegWithExif(t, 1000, 600))
	var fail atomic.Bool
	media.SetStatusReader(h.svc, func(ctx context.Context, id string) (string, error) {
		if fail.Load() {
			return "", errors.New("transient read error")
		}
		var s string
		err := h.pool.QueryRow(ctx, `SELECT status FROM media_asset WHERE id = $1`, id).Scan(&s)
		return s, err
	})
	var once sync.Once
	st.onPut = func() {
		once.Do(func() {
			_, err := h.pool.Exec(bg, `UPDATE media_asset SET status = 'READY' WHERE id = $1`, id) // makes the final UPDATE affect 0 rows
			require.NoError(t, err)
			fail.Store(true)
		})
	}
	err := h.svc.Process(bg, json.RawMessage(`{"id":"`+id+`"}`))
	require.ErrorContains(t, err, "transient read error")
	require.Greater(t, h.count("media/"), 0, "variants are kept when the status is unknown")
}

// A raw upload whose delete failed earlier (row already READY / FAILED) is removed by the hourly task.
func TestMediaSweepRaw(t *testing.T) {
	h := startMem(t)
	ready := h.upload(t, "image/jpeg", jpegWithExif(t, 400, 300))
	h.process(t, ready)
	failed := h.api("POST", "/v1/admin/media/presign", map[string]any{"mime": "image/jpeg", "bytes": 1}).body["id"].(string)
	recent := h.upload(t, "image/jpeg", jpegWithExif(t, 400, 300))
	h.process(t, recent)
	_, err := h.pool.Exec(bg, `UPDATE media_asset SET status = 'FAILED', error = 'MEDIA_INVALID' WHERE id = $1`, failed)
	require.NoError(t, err)
	for _, id := range []string{ready, failed, recent} { // the delete had failed: the raw objects are still there
		require.Equal(t, 200, h.put(t, "mem://"+media.UploadKey(id), map[string]string{"Content-Type": "image/jpeg"}, []byte("raw")))
	}
	_, err = h.pool.Exec(bg, `UPDATE media_asset SET updated_at = now() - interval '1 hour' WHERE id = ANY($1::uuid[])`,
		[]string{ready, failed})
	require.NoError(t, err)
	n, err := h.svc.SweepRaw(bg)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	for _, id := range []string{ready, failed} {
		_, ok := h.get(media.UploadKey(id))
		require.False(t, ok, "raw upload of a settled row is deleted")
	}
	_, ok := h.get(media.UploadKey(recent))
	require.True(t, ok, "a row settled a minute ago is left to its own job")
	n, err = h.svc.SweepRaw(bg)
	require.NoError(t, err)
	require.Equal(t, 0, n, "idempotent")
}

func TestMediaProcessConcurrent(t *testing.T) {
	h := startMem(t)
	id := h.upload(t, "image/jpeg", jpegWithExif(t, 1000, 600))
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() { defer wg.Done(); h.process(t, id) }()
	}
	wg.Wait()
	r := h.status(t, id)
	require.Equal(t, "READY", r.body["status"], r.raw)
	require.Len(t, r.body["variants"], 3) // orig, w480, w960
}

func TestMediaExpireAbandoned(t *testing.T) {
	h := startMem(t)
	old := h.api("POST", "/v1/admin/media/presign", map[string]any{"mime": "image/jpeg", "bytes": 1000}).body["id"].(string)
	fresh := h.api("POST", "/v1/admin/media/presign", map[string]any{"mime": "image/jpeg", "bytes": 1000}).body["id"].(string)
	// the abandoned one did reach the upload bucket (PUT, never completed): the sweep deletes the raw object
	require.Equal(t, 200, h.put(t, "mem://"+media.UploadKey(old), map[string]string{"Content-Type": "image/jpeg"}, []byte("x")))
	ready := h.upload(t, "image/jpeg", jpegWithExif(t, 400, 300))
	h.process(t, ready)
	_, err := h.pool.Exec(bg, `UPDATE media_asset SET created_at = now() - interval '25 hours' WHERE id = ANY($1::uuid[])`,
		[]string{old, ready})
	require.NoError(t, err)
	n, err := h.svc.ExpireAbandoned(bg)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	r := h.status(t, old)
	require.Equal(t, "FAILED", r.body["status"])
	require.Equal(t, "MEDIA_ABANDONED", r.body["error"])
	_, ok := h.get(media.UploadKey(old))
	require.False(t, ok, "the abandoned raw upload is deleted")
	require.Equal(t, "PENDING", h.status(t, fresh).body["status"])
	require.Equal(t, "READY", h.status(t, ready).body["status"])
	n, err = h.svc.ExpireAbandoned(bg)
	require.NoError(t, err)
	require.EqualValues(t, 0, n, "idempotent")
	h.process(t, old) // a late job leaves it FAILED
	require.Equal(t, "FAILED", h.status(t, old).body["status"])
}

func TestMediaUnavailable(t *testing.T) {
	r := chi.NewRouter()
	catalogadmin.New(catalogadmin.NewRepo(startPG(t)), adapters.MockStaffAuth{}, slog.New(slog.DiscardHandler)).Mount(r)
	req := httptest.NewRequest("POST", "/v1/admin/media/presign", strings.NewReader(`{"mime":"image/jpeg","bytes":10}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Dev-Staff", staff)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	require.Equal(t, 503, rec.Code)
	require.Contains(t, rec.Body.String(), "MEDIA_UNAVAILABLE")
}
