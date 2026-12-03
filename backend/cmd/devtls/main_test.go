package main

import (
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func loadCert(t *testing.T, path string) *x509.Certificate {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	blk, _ := pem.Decode(b)
	require.NotNil(t, blk, path)
	c, err := x509.ParseCertificate(blk.Bytes)
	require.NoError(t, err)
	return c
}

func TestDevTLS_ChainVerifies(t *testing.T) {
	t.Setenv("APP_ENV", "development")
	dir := t.TempDir()
	require.NoError(t, run(dir, false))
	for _, f := range []string{"ca.pem", "ca-key.pem", "server.pem", "server-key.pem", "server-bundle.pem"} {
		require.FileExists(t, filepath.Join(dir, f))
	}
	ca, srv := loadCert(t, filepath.Join(dir, "ca.pem")), loadCert(t, filepath.Join(dir, "server.pem"))
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	for _, name := range []string{"redis", "kafka", "localhost", "pgbouncer", "127.0.0.1"} {
		_, err := srv.Verify(x509.VerifyOptions{Roots: pool, DNSName: name})
		require.NoError(t, err, name)
	}
	before, err := os.ReadFile(filepath.Join(dir, "server.pem"))
	require.NoError(t, err)
	require.NoError(t, run(dir, false))
	after, err := os.ReadFile(filepath.Join(dir, "server.pem"))
	require.NoError(t, err)
	require.Equal(t, before, after, "second run keeps existing files")
	require.NoError(t, run(dir, true))
	forced, _ := os.ReadFile(filepath.Join(dir, "server.pem"))
	require.NotEqual(t, before, forced, "-force regenerates")
}

func TestDevTLS_RefusesProduction(t *testing.T) {
	t.Setenv("APP_ENV", "production")
	require.Error(t, run(t.TempDir(), false))
}
