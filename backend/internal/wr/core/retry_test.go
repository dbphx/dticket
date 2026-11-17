package core

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func fixed(x float64) func() float64 { return func() float64 { return x } }

func TestRetryAfterMsClamps(t *testing.T) {
	require.Equal(t, 500, RetryAfterMs(0, 100, fixed(0.5)))
	require.Equal(t, 5000, RetryAfterMs(1_000_000, 10, fixed(0.5)))
	require.Equal(t, 3500, RetryAfterMs(1_000_000, 10, fixed(0)))
	require.Equal(t, 6500, RetryAfterMs(1_000_000, 10, fixed(1)))
	require.Equal(t, 350, RetryAfterMs(0, 100, fixed(0)))
	require.Equal(t, 2000, RetryAfterMs(2000, 1000, fixed(0.5)))
}

func TestRetryAfterMsEffRateZero(t *testing.T) {
	require.Equal(t, 3000, RetryAfterMs(3, 0, fixed(0.5)))
	require.Equal(t, 5000, RetryAfterMs(100, 0, fixed(0.5)))
}
