package platform

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// G6: go-redis re-sends a command whose reply timed out (MaxRetries 3 by default), which re-runs a
// non-idempotent Lua script. A no-retry client fails once instead; dial retries are kept (a refused dial
// never reached Redis, so retrying it is safe) unless the tuning asks otherwise.
func TestNewRedisNoRetry(t *testing.T) {
	rdb, err := NewRedisNoRetry("redis://127.0.0.1:6379/0", RedisTuning{ReadTimeout: 2 * time.Second})
	require.NoError(t, err)
	defer rdb.Close()
	o := rdb.Options()
	require.Equal(t, 0, o.MaxRetries, "-1 is stored as 0: no command retry")
	require.Equal(t, 2*time.Second, o.ReadTimeout)
	require.Equal(t, 2*time.Second, o.WriteTimeout)
	require.Equal(t, 5, o.DialerRetries, "go-redis default dial retries kept")

	rdb2, err := NewRedisNoRetry("redis://127.0.0.1:6379/0", RedisTuning{
		ReadTimeout: 300 * time.Millisecond, DialTimeout: 200 * time.Millisecond, DialerRetries: 1,
	})
	require.NoError(t, err)
	defer rdb2.Close()
	o = rdb2.Options()
	require.Equal(t, 0, o.MaxRetries)
	require.Equal(t, 1, o.DialerRetries)
	require.Equal(t, 200*time.Millisecond, o.DialTimeout)
	require.Equal(t, 300*time.Millisecond, o.ReadTimeout)

	_, err = NewRedisNoRetry("nope://", RedisTuning{})
	require.Error(t, err)
}

func TestNewRedisKeepsDefaults(t *testing.T) {
	rdb, err := NewRedis("redis://127.0.0.1:6379/0", RedisTuning{})
	require.NoError(t, err)
	defer rdb.Close()
	require.Equal(t, 3, rdb.Options().MaxRetries)
}

// testCAFile writes a throwaway self-signed CA certificate and returns its path.
func testCAFile(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	require.NoError(t, err)
	p := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644))
	return p
}

func TestParseRedisURL_TLSWithCA(t *testing.T) {
	opt, err := ParseRedisURL("rediss://:pw@redis:6379/0", testCAFile(t))
	require.NoError(t, err)
	require.NotNil(t, opt.TLSConfig)
	require.NotNil(t, opt.TLSConfig.RootCAs)
	require.Equal(t, "redis", opt.TLSConfig.ServerName)
	require.Equal(t, "pw", opt.Password)
}

func TestParseRedisURL_PlainIgnoresCA(t *testing.T) {
	opt, err := ParseRedisURL("redis://localhost:6379", testCAFile(t))
	require.NoError(t, err)
	require.Nil(t, opt.TLSConfig)
}

func TestParseRedisURL_MissingCAFile(t *testing.T) {
	_, err := ParseRedisURL("rediss://redis:6379", "/nonexistent/ca.pem")
	require.Error(t, err)
	require.Contains(t, err.Error(), "/nonexistent/ca.pem")
}

func TestNewRedis_CAFileFromTuning(t *testing.T) {
	rdb, err := NewRedis("rediss://:pw@redis:6379/0", RedisTuning{CAFile: testCAFile(t)})
	require.NoError(t, err)
	defer rdb.Close()
	require.NotNil(t, rdb.Options().TLSConfig.RootCAs)
}
