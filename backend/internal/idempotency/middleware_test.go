package idempotency

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHashBodyCanonicalJSON(t *testing.T) {
	a := HashBody([]byte(`{"b":1,"a":{"y":[1,2],"x":"s"}}`))
	b := HashBody([]byte("{\n  \"a\": {\"x\": \"s\", \"y\": [1, 2]},\n  \"b\": 1\n}"))
	require.Equal(t, a, b, "key order and whitespace do not change the hash")
	require.Len(t, a, 64, "hex SHA-256")

	require.NotEqual(t, a, HashBody([]byte(`{"b":2,"a":{"y":[1,2],"x":"s"}}`)))
	require.NotEqual(t, a, HashBody([]byte(`{"b":1,"a":{"y":[2,1],"x":"s"}}`)), "array order matters")
	// numbers are kept as written (UseNumber): no float rounding of big integers
	require.NotEqual(t, HashBody([]byte(`{"n":12345678901234567890}`)), HashBody([]byte(`{"n":12345678901234567891}`)))
}

func TestHashBodyRawFallback(t *testing.T) {
	empty := HashBody(nil)
	require.Equal(t, empty, HashBody([]byte{}))
	require.Equal(t, "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", empty)
	require.NotEqual(t, HashBody([]byte("not json")), HashBody([]byte("not  json")), "non-JSON hashes raw bytes")
	// trailing garbage after a JSON value is not JSON: raw bytes
	require.NotEqual(t, HashBody([]byte(`{"a":1} x`)), HashBody([]byte(`{"a":1}`)))
}

func errCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var b struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &b), rec.Body.String())
	return b.Error.Code
}

func scopeFn(*http.Request) string { return "customer:c1" }

// nil store: header validation answers before any DB access
func serveLookup(t *testing.T, key string, set bool) (*httptest.ResponseRecorder, bool) {
	t.Helper()
	called := false
	h := LookupMiddleware(nil, scopeFn)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true }))
	req := httptest.NewRequest(http.MethodPost, "/v1/me/orders", strings.NewReader(`{}`))
	if set {
		req.Header.Set("Idempotency-Key", key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec, called
}

func TestMissingKey400(t *testing.T) {
	for _, set := range []bool{false, true} {
		rec, called := serveLookup(t, "", set)
		require.False(t, called)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.Equal(t, "IDEMPOTENCY_KEY_REQUIRED", errCode(t, rec))
	}
}

func TestKeyControlChars400(t *testing.T) {
	for _, k := range []string{"abc\x00def", "abc\ndef", "tab\there", "del\x7f", "c1\u0085", strings.Repeat("k", 65), strings.Repeat("é", 65), "\xff\xfe"} {
		rec, called := serveLookup(t, k, true)
		require.False(t, called, "%q", k)
		require.Equal(t, http.StatusBadRequest, rec.Code, "%q", k)
		require.Equal(t, "VALIDATION_FAILED", errCode(t, rec), "%q", k)
	}
}

func TestEmptyScope401(t *testing.T) {
	h := LookupMiddleware(nil, func(*http.Request) string { return "" })(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("next must not run")
	}))
	req := httptest.NewRequest(http.MethodPost, "/v1/me/orders", strings.NewReader(`{}`))
	req.Header.Set("Idempotency-Key", "k")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestBodyTooLarge413(t *testing.T) {
	h := LookupMiddleware(nil, scopeFn)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("next must not run") }))
	req := httptest.NewRequest(http.MethodPost, "/v1/me/orders", strings.NewReader(strings.Repeat("a", MaxBodyBytes+1)))
	req.Header.Set("Idempotency-Key", "k")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	require.Equal(t, "PAYLOAD_TOO_LARGE", errCode(t, rec))
}

func TestOuterBodyLimit413(t *testing.T) {
	h := LookupMiddleware(nil, scopeFn)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("next must not run") }))
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/me/orders", strings.NewReader(strings.Repeat("a", 100)))
	req.Body = http.MaxBytesReader(rec, req.Body, 10) // a tighter limit set by an outer middleware
	req.Header.Set("Idempotency-Key", "k")
	h.ServeHTTP(rec, req)
	require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	require.Equal(t, "PAYLOAD_TOO_LARGE", errCode(t, rec))
	require.Contains(t, rec.Body.String(), `"maxBytes":10`)
}

func TestBeginWithoutEntry500(t *testing.T) {
	h := BeginMiddleware(nil)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("next must not run") }))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/me/orders", nil))
	require.Equal(t, http.StatusInternalServerError, rec.Code)
}

func TestBufferedWriter(t *testing.T) {
	rec := httptest.NewRecorder()
	bw := newBufferedWriter(rec)
	bw.Header().Set(CompletedHeader, "1")
	bw.Header().Set("X-Other", "v")
	bw.Header().Set(skipHeader, "1")
	bw.WriteHeader(http.StatusCreated)
	bw.WriteHeader(http.StatusTeapot) // ignored, like net/http
	_, _ = io.WriteString(bw, `{"ok":true}`)
	require.Equal(t, 200, rec.Code, "nothing reaches the client before flush")
	require.Empty(t, rec.Body.String())
	require.Equal(t, http.StatusCreated, bw.status())
	require.True(t, bw.completed())
	bw.flush()
	require.Equal(t, http.StatusCreated, rec.Code)
	require.Equal(t, `{"ok":true}`, rec.Body.String())
	require.Empty(t, rec.Header().Get(CompletedHeader), "completion marker is stripped")
	require.Empty(t, rec.Header().Get(skipHeader), "skip marker is stripped")
	require.Equal(t, "v", rec.Header().Get("X-Other"))

	// a write without WriteHeader is a 200
	bw2 := newBufferedWriter(httptest.NewRecorder())
	_, _ = bw2.Write([]byte("x"))
	require.Equal(t, http.StatusOK, bw2.status())
	require.Equal(t, http.StatusOK, newBufferedWriter(httptest.NewRecorder()).status())
}

func TestWriteReplay(t *testing.T) {
	rec := httptest.NewRecorder()
	writeReplay(rec, &Replay{Status: 201, Body: []byte(`{"id":"o1"}`)})
	require.Equal(t, 201, rec.Code)
	require.Equal(t, "true", rec.Header().Get("Idempotent-Replayed"))
	require.Equal(t, "application/json; charset=utf-8", rec.Header().Get("Content-Type"))
	require.Equal(t, `{"id":"o1"}`, rec.Body.String())
}

func TestHashBodyIgnoring(t *testing.T) {
	a := []byte(`{"showId":"s","items":[1],"turnstileToken":"t1"}`)
	b := []byte(`{"items":[1],"showId":"s","turnstileToken":"t2"}`)
	c := []byte(`{"showId":"s","items":[1]}`)
	require.NotEqual(t, HashBody(a), HashBody(b))
	require.Equal(t, HashBodyIgnoring(a, "turnstileToken"), HashBodyIgnoring(b, "turnstileToken"))
	require.Equal(t, HashBodyIgnoring(a, "turnstileToken"), HashBody(c))
	// only top-level fields; a real difference still differs
	require.NotEqual(t, HashBodyIgnoring(a, "turnstileToken"), HashBodyIgnoring([]byte(`{"showId":"x","items":[1]}`), "turnstileToken"))
	require.Equal(t, HashBody([]byte("not json")), HashBodyIgnoring([]byte("not json"), "turnstileToken"))
}
