package platform

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"os"
	"time"

	"github.com/redis/go-redis/v9"
)

// ParseRedisURL parses a redis:// or rediss:// URL. For rediss:// with a caFile, the server certificate is
// verified against that CA and ServerName is the URL host: the dev CA of cmd/devtls, or in prod Memorystore's
// per-instance server CA (not a public CA: REDIS_CA_FILE must hold every certificate of the instance's
// serverCaCerts, two during a rotation). Without a caFile the system roots apply. redis:// ignores caFile.
func ParseRedisURL(url, caFile string) (*redis.Options, error) {
	opt, err := redis.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("parse redis url: %w", err)
	}
	if opt.TLSConfig == nil || caFile == "" {
		return opt, nil
	}
	pemBytes, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("redis CA file %s: %w", caFile, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemBytes) {
		return nil, fmt.Errorf("redis CA file %s: no PEM certificate found", caFile)
	}
	host := opt.TLSConfig.ServerName
	if host == "" {
		host, _, _ = net.SplitHostPort(opt.Addr)
	}
	opt.TLSConfig = &tls.Config{RootCAs: pool, ServerName: host, MinVersion: tls.VersionTLS12}
	return opt, nil
}

// NewRedis builds a client from a redis:// or rediss:// URL (no connection is made yet), with go-redis
// defaults (5 s read timeout, 3 command retries); only t.CAFile is used. Do not use it for a client that
// runs non-idempotent Lua: see NewRedisNoRetry.
func NewRedis(url string, t RedisTuning) (*redis.Client, error) {
	opt, err := ParseRedisURL(url, t.CAFile)
	if err != nil {
		return nil, err
	}
	return redis.NewClient(opt), nil
}

// RedisTuning sets the timeouts of a NewRedisNoRetry client; zero fields keep the go-redis defaults.
type RedisTuning struct {
	// ReadTimeout also sets WriteTimeout.
	ReadTimeout time.Duration
	DialTimeout time.Duration
	// DialerRetries: dial attempts; 0 = the go-redis default (5). A failed dial never reached Redis, so
	// retrying it is safe.
	DialerRetries int
	// CAFile is REDIS_CA_FILE: the CA that signed the server certificate of a rediss:// URL.
	CAFile string
}

// NewRedisNoRetry builds a client that never re-sends a command (MaxRetries -1). go-redis retries a command
// whose reply timed out or whose connection reset after it was sent; Redis may already have run it, so a
// Lua script (join, leave, redeem, advance, OTP counters) would run twice and the caller would see the
// second, "already done" reply (G6). Without retries the failure surfaces once and the caller answers 503.
func NewRedisNoRetry(url string, t RedisTuning) (*redis.Client, error) {
	opt, err := ParseRedisURL(url, t.CAFile)
	if err != nil {
		return nil, err
	}
	opt.MaxRetries = -1
	if t.ReadTimeout > 0 {
		opt.ReadTimeout = t.ReadTimeout
		opt.WriteTimeout = t.ReadTimeout
	}
	if t.DialTimeout > 0 {
		opt.DialTimeout = t.DialTimeout
	}
	if t.DialerRetries > 0 {
		opt.DialerRetries = t.DialerRetries
	}
	return redis.NewClient(opt), nil
}
