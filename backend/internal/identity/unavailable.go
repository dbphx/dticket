package identity

import (
	"errors"
	"net/http"
	"time"
)

// redisError marks a failed Redis call (down, slow, refused). The identity module cannot rate-limit or
// check OTP state without Redis, so it answers 503 with Retry-After (I4), not 500 INTERNAL.
type redisError struct{ err error }

func (e *redisError) Error() string { return "redis: " + e.err.Error() }
func (e *redisError) Unwrap() error { return e.err }

// redisDown wraps a Redis error (nil stays nil). Never pass redis.Nil: it is an answer, not an outage.
func redisDown(err error) error {
	if err == nil {
		return nil
	}
	return &redisError{err: err}
}

func isRedisDown(err error) bool {
	var re *redisError
	return errors.As(err, &re)
}

// RedisRetryAfter is the Retry-After of a 503 caused by Redis.
const RedisRetryAfter = 2 * time.Second

var errUnavailable = &apiError{Status: http.StatusServiceUnavailable, Code: "SERVICE_UNAVAILABLE",
	Message: "Sign-in is temporarily unavailable, try again shortly.", RetryAfter: RedisRetryAfter}
