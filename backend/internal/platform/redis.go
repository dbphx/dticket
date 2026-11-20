package platform

import (
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// NewRedis builds a client from a redis:// URL (no connection is made yet), with go-redis defaults
// (5 s read timeout, 3 command retries). Do not use it for a client that runs non-idempotent Lua: see
// NewRedisNoRetry.
func NewRedis(url string) (*redis.Client, error) {
	opt, err := redis.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("parse redis url: %w", err)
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
}

// NewRedisNoRetry builds a client that never re-sends a command (MaxRetries -1). go-redis retries a command
// whose reply timed out or whose connection reset after it was sent; Redis may already have run it, so a
// Lua script (join, leave, redeem, advance, OTP counters) would run twice and the caller would see the
// second, "already done" reply (G6). Without retries the failure surfaces once and the caller answers 503.
func NewRedisNoRetry(url string, t RedisTuning) (*redis.Client, error) {
	opt, err := redis.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("parse redis url: %w", err)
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
