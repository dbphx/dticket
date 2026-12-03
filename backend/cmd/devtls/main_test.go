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
	for _, name := range []string{"redis", "kafka", "localhost", "pgbouncer", "127.0.0.1",
		"redis.dticket-full.orb.local", "kafka.dticket-full.orb.local", "pgbouncer.dticket-full.orb.local"} {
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

func TestDevTLS_KeepsExistingCA(t *testing.T) {
	t.Setenv("APP_ENV", "development")
	dir := t.TempDir()
	require.NoError(t, run(dir, false))
	caBefore, err := os.ReadFile(filepath.Join(dir, "ca.pem"))
	require.NoError(t, err)
	keyBefore, err := os.ReadFile(filepath.Join(dir, "ca-key.pem"))
	require.NoError(t, err)
	srvBefore, err := os.ReadFile(filepath.Join(dir, "server.pem"))
	require.NoError(t, err)
	require.NoError(t, os.Remove(filepath.Join(dir, "server.pem")))

	require.NoError(t, run(dir, false))
	caAfter, _ := os.ReadFile(filepath.Join(dir, "ca.pem"))
	keyAfter, _ := os.ReadFile(filepath.Join(dir, "ca-key.pem"))
	require.Equal(t, caBefore, caAfter, "the CA is not rotated")
	require.Equal(t, keyBefore, keyAfter)
	srvAfter, err := os.ReadFile(filepath.Join(dir, "server.pem"))
	require.NoError(t, err)
	require.NotEqual(t, srvBefore, srvAfter, "server cert re-issued")
	pool := x509.NewCertPool()
	pool.AddCert(loadCert(t, filepath.Join(dir, "ca.pem")))
	_, err = loadCert(t, filepath.Join(dir, "server.pem")).Verify(x509.VerifyOptions{Roots: pool, DNSName: "redis"})
	require.NoError(t, err)
}

// A server certificate from an older devtls (fewer SANs) is re-issued on a plain run; the CA stays.
func TestDevTLS_ReissuesServerCertMissingSANs(t *testing.T) {
	t.Setenv("APP_ENV", "development")
	dir := t.TempDir()
	saved := serverDNS
	serverDNS = []string{"localhost", "redis", "kafka", "pgbouncer"} // the SANs before dev-hpa
	require.NoError(t, run(dir, false))
	serverDNS = saved
	caBefore, _ := os.ReadFile(filepath.Join(dir, "ca.pem"))
	srvBefore, _ := os.ReadFile(filepath.Join(dir, "server.pem"))

	require.NoError(t, run(dir, false))
	caAfter, _ := os.ReadFile(filepath.Join(dir, "ca.pem"))
	srvAfter, _ := os.ReadFile(filepath.Join(dir, "server.pem"))
	require.Equal(t, caBefore, caAfter, "the CA is not rotated")
	require.NotEqual(t, srvBefore, srvAfter, "server cert re-issued")
	pool := x509.NewCertPool()
	pool.AddCert(loadCert(t, filepath.Join(dir, "ca.pem")))
	_, err := loadCert(t, filepath.Join(dir, "server.pem")).Verify(x509.VerifyOptions{Roots: pool, DNSName: "kafka.dticket-full.orb.local"})
	require.NoError(t, err)
	require.NoError(t, run(dir, false))
	again, _ := os.ReadFile(filepath.Join(dir, "server.pem"))
	require.Equal(t, srvAfter, again, "a current certificate is kept")
}
