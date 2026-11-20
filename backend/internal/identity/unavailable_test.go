package identity

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

// I4: Redis down or slow is an outage of the identity module: 503 with Retry-After, never 500 INTERNAL.
func TestOtpRequestRedisDownAnswers503(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1, DialerRetries: 1, DialTimeout: 100 * time.Millisecond})
	t.Cleanup(func() { _ = rdb.Close() })
	m := New(Options{Signer: mustSigner(t), Redis: rdb, Pepper: "p", Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	r := chi.NewRouter()
	m.Mount(r)
	req := httptest.NewRequest("POST", "/v1/auth/otp/request",
		strings.NewReader(`{"channel":"email","destination":"a@b.test","purpose":"login"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), `"code":"SERVICE_UNAVAILABLE"`)
	require.NotEmpty(t, rec.Header().Get("Retry-After"))
}

func TestFailMapsRedisErrorsTo503(t *testing.T) {
	m := New(Options{Signer: mustSigner(t), Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	for _, err := range []error{
		redisDown(errors.New("dial tcp: connection refused")),
		fmt.Errorf("otp lock: %w", redisDown(errors.New("i/o timeout"))),
	} {
		rec := httptest.NewRecorder()
		m.fail(rec, httptest.NewRequest("POST", "/v1/auth/otp/verify", nil), err)
		require.Equal(t, 503, rec.Code)
		require.Equal(t, "2", rec.Header().Get("Retry-After"))
	}
	rec := httptest.NewRecorder()
	m.fail(rec, httptest.NewRequest("POST", "/", nil), errors.New("boom"))
	require.Equal(t, 500, rec.Code)
}
