package identity

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// Redis keys of the identity module (no hash tag: single-key commands or one script per destination).
const keyPrefix = "identity:"

// OTP rate limits (spec 04 §4.3, sliding windows in Redis).
var (
	destWindows = []window{{"d60s", 60 * time.Second, 1}, {"d1h", time.Hour, 5}, {"d1d", 24 * time.Hour, 10}}
	ipWindows   = []window{{"ip1h", time.Hour, 20}}
)

const (
	// FailedChallengesBeforeLock consecutive failed challenges per destination lock it for DestinationLock.
	FailedChallengesBeforeLock = 3
	DestinationLock            = 15 * time.Minute
	// failCountTTL bounds how long a run of failures counts as "consecutive" without a success.
	failCountTTL = 24 * time.Hour
)

type window struct {
	name  string
	size  time.Duration
	limit int
}

// hitScript records one event in every window (sorted set scored by the caller's clock in ms) when all
// of them allow it; otherwise it records nothing and returns the wait in ms until the most constraining
// window has room again.
var hitScript = redis.NewScript(`
local now = tonumber(ARGV[1])
local wait = 0
for i, key in ipairs(KEYS) do
  local size = tonumber(ARGV[1 + 2 * i])
  local limit = tonumber(ARGV[2 + 2 * i])
  redis.call('ZREMRANGEBYSCORE', key, '-inf', now - size)
  local n = redis.call('ZCARD', key)
  if n >= limit then
    local e = redis.call('ZRANGE', key, n - limit, n - limit, 'WITHSCORES')
    local w = tonumber(e[2]) + size - now
    if w > wait then wait = w end
  end
end
if wait > 0 then return wait end
for i, key in ipairs(KEYS) do
  redis.call('ZADD', key, now, ARGV[2])
  redis.call('PEXPIRE', key, tonumber(ARGV[1 + 2 * i]))
end
return 0
`)

// failScript counts one failed challenge for a destination; at the threshold it sets the lock (value =
// locked-until ms on the caller's clock) and resets the count. Returns the locked-until ms or 0.
var failScript = redis.NewScript(`
local n = redis.call('INCR', KEYS[1])
redis.call('PEXPIRE', KEYS[1], tonumber(ARGV[3]))
if n >= tonumber(ARGV[1]) then
  redis.call('SET', KEYS[2], ARGV[2], 'PX', tonumber(ARGV[4]))
  redis.call('DEL', KEYS[1])
  return tonumber(ARGV[2])
end
return 0
`)

type limiter struct {
	rdb *redis.Client
}

func (l *limiter) destKey(kind, destHash string) string {
	return keyPrefix + "otp:" + kind + ":" + destHash
}

// hit applies the destination and IP windows; it returns how long to wait (0 = allowed and recorded).
func (l *limiter) hit(ctx context.Context, now time.Time, destHash, ip string) (time.Duration, error) {
	var keys []string
	args := []any{now.UnixMilli(), member(now)}
	for _, w := range destWindows {
		keys = append(keys, l.destKey("rl:"+w.name, destHash))
		args = append(args, w.size.Milliseconds(), w.limit)
	}
	if k := ipKey(ip); k != "" {
		for _, w := range ipWindows {
			keys = append(keys, keyPrefix+"otp:rl:"+w.name+":"+k)
			args = append(args, w.size.Milliseconds(), w.limit)
		}
	}
	ms, err := hitScript.Run(ctx, l.rdb, keys, args...).Int64()
	if err != nil {
		return 0, fmt.Errorf("otp rate limit: %w", redisDown(err))
	}
	return time.Duration(ms) * time.Millisecond, nil
}

// lockedFor is the remaining destination lock (0 = not locked).
func (l *limiter) lockedFor(ctx context.Context, now time.Time, destHash string) (time.Duration, error) {
	v, err := l.rdb.Get(ctx, l.destKey("lock", destHash)).Result()
	if errors.Is(err, redis.Nil) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("otp lock: %w", redisDown(err))
	}
	until, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, nil
	}
	if d := time.UnixMilli(until).Sub(now); d > 0 {
		return d, nil
	}
	return 0, nil
}

// failed records a failed challenge; it returns the lock duration when this failure locked the destination.
func (l *limiter) failed(ctx context.Context, now time.Time, destHash string) (time.Duration, error) {
	until := now.Add(DestinationLock).UnixMilli()
	got, err := failScript.Run(ctx, l.rdb, []string{l.destKey("fails", destHash), l.destKey("lock", destHash)},
		FailedChallengesBeforeLock, until, failCountTTL.Milliseconds(), DestinationLock.Milliseconds()).Int64()
	if err != nil {
		return 0, fmt.Errorf("otp fail count: %w", redisDown(err))
	}
	if got == 0 {
		return 0, nil
	}
	return DestinationLock, nil
}

// succeeded ends a run of failed challenges.
func (l *limiter) succeeded(ctx context.Context, destHash string) error {
	return redisDown(l.rdb.Del(ctx, l.destKey("fails", destHash)).Err())
}

func member(now time.Time) string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return strconv.FormatInt(now.UnixMilli(), 10) + ":" + hex.EncodeToString(b)
}

// ipKey is the per-IP limit key: IPv4 as is (4-in-6 unmapped), IPv6 by its /64 (one subscriber's
// allocation; per /128 would be trivial to rotate). "" = not an IP (no per-IP limit).
func ipKey(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return ""
	}
	a = a.Unmap().WithZone("")
	if a.Is4() {
		return a.String()
	}
	p, _ := a.Prefix(64)
	return p.String()
}

// Password login limits (plan Global Constraints): failures only, sliding 15 min, per username and per IP.
const (
	PasswordFailWindow    = 15 * time.Minute
	PasswordFailsPerUser  = 5
	PasswordFailsPerIP    = 20
	passwordUserKeyPrefix = keyPrefix + "pw:fail:user:"
	passwordIPKeyPrefix   = keyPrefix + "pw:fail:ip:"
)

// pwAttempt is one admitted password attempt: provisionally counted as a failure in both windows (so
// parallel attempts cannot overshoot the limit); a success takes it back.
type pwAttempt struct {
	userKey, ipKey, member string
}

// passwordAttempt admits one login attempt for the username hash and IP, or returns the wait until the
// most constraining window has room again (nothing recorded). Redis down is an error (fail closed).
func (l *limiter) passwordAttempt(ctx context.Context, now time.Time, userHash, ip string) (pwAttempt, time.Duration, error) {
	a := pwAttempt{userKey: passwordUserKeyPrefix + userHash, member: member(now)}
	keys := []string{a.userKey}
	args := []any{now.UnixMilli(), a.member, PasswordFailWindow.Milliseconds(), PasswordFailsPerUser}
	if k := ipKey(ip); k != "" {
		a.ipKey = passwordIPKeyPrefix + k
		keys = append(keys, a.ipKey)
		args = append(args, PasswordFailWindow.Milliseconds(), PasswordFailsPerIP)
	}
	ms, err := hitScript.Run(ctx, l.rdb, keys, args...).Int64()
	if err != nil {
		return pwAttempt{}, 0, fmt.Errorf("password rate limit: %w", redisDown(err))
	}
	return a, time.Duration(ms) * time.Millisecond, nil
}

// passwordSucceeded clears the username's failures and takes the attempt back from the IP window.
func (l *limiter) passwordSucceeded(ctx context.Context, a pwAttempt) error {
	pipe := l.rdb.TxPipeline()
	pipe.Del(ctx, a.userKey)
	if a.ipKey != "" {
		pipe.ZRem(ctx, a.ipKey, a.member)
	}
	_, err := pipe.Exec(ctx)
	return redisDown(err)
}

// passwordRefund takes an admitted attempt back from both windows without clearing earlier failures (the
// attempt ended without a credential check: busy or an internal error).
func (l *limiter) passwordRefund(ctx context.Context, a pwAttempt) error {
	pipe := l.rdb.TxPipeline()
	pipe.ZRem(ctx, a.userKey, a.member)
	if a.ipKey != "" {
		pipe.ZRem(ctx, a.ipKey, a.member)
	}
	_, err := pipe.Exec(ctx)
	return redisDown(err)
}

// USERNAME_TAKEN answers per customer (PUT /v1/me/account): a phone-verified session must not probe names
// at full speed. Only taken answers count: the lookup is refused above the limit, before it is made.
const (
	UsernameTakenWindow      = time.Hour
	UsernameTakenPerCustomer = 30
	usernameTakenKeyPrefix   = keyPrefix + "acct:taken:"
)

// peekScript is the wait in ms until the window has room again (0 = it has room); it records nothing.
var peekScript = redis.NewScript(`
local now = tonumber(ARGV[1])
local size = tonumber(ARGV[2])
local limit = tonumber(ARGV[3])
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', now - size)
local n = redis.call('ZCARD', KEYS[1])
if n < limit then return 0 end
local e = redis.call('ZRANGE', KEYS[1], n - limit, n - limit, 'WITHSCORES')
return tonumber(e[2]) + size - now
`)

// usernameLookupWait is how long the customer must wait before the next username lookup (0 = allowed).
func (l *limiter) usernameLookupWait(ctx context.Context, now time.Time, customerID string) (time.Duration, error) {
	ms, err := peekScript.Run(ctx, l.rdb, []string{usernameTakenKeyPrefix + customerID},
		now.UnixMilli(), UsernameTakenWindow.Milliseconds(), UsernameTakenPerCustomer).Int64()
	if err != nil {
		return 0, fmt.Errorf("username rate limit: %w", redisDown(err))
	}
	return time.Duration(ms) * time.Millisecond, nil
}

// usernameTaken records one USERNAME_TAKEN answer.
func (l *limiter) usernameTaken(ctx context.Context, now time.Time, customerID string) error {
	key := usernameTakenKeyPrefix + customerID
	pipe := l.rdb.TxPipeline()
	pipe.ZAdd(ctx, key, redis.Z{Score: float64(now.UnixMilli()), Member: member(now)})
	pipe.PExpire(ctx, key, UsernameTakenWindow)
	_, err := pipe.Exec(ctx)
	return redisDown(err)
}
