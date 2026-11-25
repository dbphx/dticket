package jobs

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBackoff(t *testing.T) {
	require.Equal(t, 2*time.Second, backoff(1))
	require.Equal(t, 4*time.Second, backoff(2))
	require.Equal(t, 8*time.Second, backoff(3))
	require.Equal(t, 512*time.Second, backoff(9))
	require.Equal(t, 10*time.Minute, backoff(10))
	require.Equal(t, 10*time.Minute, backoff(500))
}

func TestRegistrationValidation(t *testing.T) {
	r := NewRunner(nil, nil)
	require.Panics(t, func() { r.Handle("q", nil, 0, 1) })
	require.Panics(t, func() { r.Handle("q", nil, time.Second, 0) })
	require.Panics(t, func() { r.Every("n", 0, nil) })
}
