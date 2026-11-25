package guard

import (
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

// IssuedAt prefers the queue's iatMs claim and falls back to iat (whole or fractional seconds).
func TestAdmissionIssuedAtPrefersIatMs(t *testing.T) {
	base := func() jwt.MapClaims {
		return jwt.MapClaims{"sub": "c", "jti": "j", "ep": float64(7), "exp": float64(2e9), "iat": float64(1_764_000_000)}
	}
	c := base()
	c["iatMs"] = float64(1_764_000_000_750)
	a, err := admissionOf(c)
	require.NoError(t, err)
	require.Equal(t, time.UnixMilli(1_764_000_000_750), a.IssuedAt)

	a, err = admissionOf(base())
	require.NoError(t, err)
	require.Equal(t, time.Unix(1_764_000_000, 0), a.IssuedAt)

	c = base()
	c["iat"] = 1_764_000_000.25
	a, err = admissionOf(c)
	require.NoError(t, err)
	require.Equal(t, time.UnixMilli(1_764_000_000_250), a.IssuedAt)

	c = base()
	delete(c, "iat")
	a, err = admissionOf(c)
	require.NoError(t, err)
	require.True(t, a.IssuedAt.IsZero())
}
