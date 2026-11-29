package identity

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/argon2"

	"github.com/dticket/backend/internal/platform"
)

// Password hashing: argon2id, m=19 MiB, t=2, p=1, 16-byte salt, 32-byte key (OWASP minimum), stored as a
// PHC string. VerifyPassword reads the parameters from the string, so they can be raised later.
const (
	argonMemoryKiB = 19 * 1024
	argonTime      = 2
	argonThreads   = 1
	argonSaltLen   = 16
	argonKeyLen    = 32

	// Bounds on parameters read back from a stored hash: a tampered row must not cost unbounded work.
	maxArgonMemoryKiB = 64 * 1024
	maxArgonTime      = 4
	maxArgonThreads   = 4
)

// Password and username rules (plan Global Constraints).
const (
	MinPasswordRunes = 8
	MaxPasswordRunes = 72
)

var usernameRe = regexp.MustCompile(`^[a-z][a-z0-9._]{2,29}$`)

var b64 = base64.RawStdEncoding

// HashPassword returns the argon2id PHC string of plain with a fresh random salt. It runs under a slot
// of argonSem like a sign-in verify (errUnavailable when none comes free within argonWait).
func HashPassword(ctx context.Context, plain string) (string, error) {
	release, err := acquireArgon(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	return hashPassword(plain)
}

func hashPassword(plain string) (string, error) {
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argonKey([]byte(plain), salt, argonTime, argonMemoryKiB, argonThreads, argonKeyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, argonMemoryKiB, argonTime, argonThreads,
		b64.EncodeToString(salt), b64.EncodeToString(key)), nil
}

var errBadPHC = errors.New("password hash: malformed PHC string")

type phc struct {
	memory  uint32
	time    uint32
	threads uint8
	salt    []byte
	key     []byte
}

// parsePHC reads "$argon2id$v=19$m=<m>,t=<t>,p=<p>$<salt>$<key>" (unpadded standard base64), strictly: no
// other algorithm or version, no missing or extra fields, parameters within bounds.
func parsePHC(s string) (phc, error) {
	parts := strings.Split(s, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" || parts[2] != "v="+strconv.Itoa(argon2.Version) {
		return phc{}, errBadPHC
	}
	params := strings.Split(parts[3], ",")
	if len(params) != 3 {
		return phc{}, errBadPHC
	}
	num := func(p, name string, max uint64) (uint64, error) {
		v, ok := strings.CutPrefix(p, name+"=")
		if !ok || v == "" || (len(v) > 1 && v[0] == '0') {
			return 0, errBadPHC
		}
		n, err := strconv.ParseUint(v, 10, 32)
		if err != nil || n == 0 || n > max {
			return 0, errBadPHC
		}
		return n, nil
	}
	m, err := num(params[0], "m", maxArgonMemoryKiB)
	if err != nil {
		return phc{}, err
	}
	t, err := num(params[1], "t", maxArgonTime)
	if err != nil {
		return phc{}, err
	}
	p, err := num(params[2], "p", maxArgonThreads)
	if err != nil {
		return phc{}, err
	}
	if m < 8*p { // argon2 requires at least 8 KiB per lane
		return phc{}, errBadPHC
	}
	salt, err := b64.Strict().DecodeString(parts[4])
	if err != nil || len(salt) < 8 || len(salt) > 64 {
		return phc{}, errBadPHC
	}
	key, err := b64.Strict().DecodeString(parts[5])
	if err != nil || len(key) < 16 || len(key) > 64 {
		return phc{}, errBadPHC
	}
	return phc{memory: uint32(m), time: uint32(t), threads: uint8(p), salt: salt, key: key}, nil
}

// VerifyPassword reports whether plain matches the PHC string (constant-time compare). A malformed or
// out-of-bounds PHC string is an error.
func VerifyPassword(encoded, plain string) (bool, error) {
	h, err := parsePHC(encoded)
	if err != nil {
		return false, err
	}
	got := argonKey([]byte(plain), h.salt, h.time, h.memory, h.threads, uint32(len(h.key)))
	return subtle.ConstantTimeCompare(got, h.key) == 1, nil
}

var (
	dummyOnce sync.Once
	dummyPHC  string
)

// dummyHash is a PHC string with the current parameters, computed once: a login for an unknown username
// (or one without a password) verifies against it, so it costs one argon2id run like a real one.
func dummyHash() string {
	dummyOnce.Do(func() {
		b := make([]byte, 32)
		_, _ = rand.Read(b)
		h, err := hashPassword(b64.EncodeToString(b)) // once, at New: outside the pool
		if err != nil {
			panic("identity: dummy password hash: " + err.Error())
		}
		dummyPHC = h
	})
	return dummyPHC
}

// NormalizeUsername trims and lower-cases raw, then checks ^[a-z][a-z0-9._]{2,29}$.
func NormalizeUsername(raw string) (string, error) {
	u := strings.ToLower(strings.TrimSpace(raw))
	if !usernameRe.MatchString(u) {
		return "", errors.New("username must be 3-30 characters: a letter, then letters, digits, '.' or '_'")
	}
	return u, nil
}

// Password policy errors (the message is the field message of a 400).
var (
	ErrPasswordLength   = fmt.Errorf("password must be %d-%d characters", MinPasswordRunes, MaxPasswordRunes)
	ErrPasswordChars    = errors.New("password contains invalid characters")
	ErrPasswordWeak     = errors.New("password must contain at least one letter and one digit")
	ErrPasswordIdentity = errors.New("password must not be your username or phone number")
)

// CheckPasswordPolicy: 8-72 characters (runes), no control characters, at least one letter and one digit,
// not the username (any case) nor the phone (E.164, without "+", or the national 0xxxxxxxxx form).
func CheckPasswordPolicy(plain, username, phone string) error {
	if !platform.PlainText(plain) {
		return ErrPasswordChars
	}
	if n := utf8.RuneCountInString(plain); n < MinPasswordRunes || n > MaxPasswordRunes {
		return ErrPasswordLength
	}
	var letter, digit bool
	for _, r := range plain {
		switch {
		case unicode.IsLetter(r):
			letter = true
		case r >= '0' && r <= '9':
			digit = true
		}
	}
	if !letter || !digit {
		return ErrPasswordWeak
	}
	if username != "" && strings.EqualFold(strings.TrimSpace(plain), strings.TrimSpace(username)) {
		return ErrPasswordIdentity
	}
	if phone != "" {
		forms := []string{phone, strings.TrimPrefix(phone, "+")}
		if strings.HasPrefix(phone, "+84") {
			forms = append(forms, "0"+phone[3:])
		}
		for _, f := range forms {
			if plain == f {
				return ErrPasswordIdentity
			}
		}
	}
	return nil
}

// SetPassword hashes plain and stores it on the customer (password_set_at = now). It does not check the
// policy: callers run CheckPasswordPolicy first (they know the username and phone).
func (m *Module) SetPassword(ctx context.Context, customerID, plain string) error {
	h, err := HashPassword(ctx, plain)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, m.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE customer SET password_hash = $2, password_set_at = $3, updated_at = $3 WHERE id = $1`,
			customerID, h, m.now())
		if err != nil {
			return fmt.Errorf("set password: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return errMeNotFound
		}
		_, err = EmitState(ctx, tx, customerID)
		return err
	})
}

// errInvalidCredentials is the one answer to any failed password login: unknown username, malformed
// username, wrong password, no password set, locked or deleted account (no enumeration).
var errInvalidCredentials = &apiError{Status: http.StatusUnauthorized, Code: "INVALID_CREDENTIALS",
	Message: "Wrong username or password."}

func loginRateLimited(d time.Duration) *apiError {
	return &apiError{Status: http.StatusTooManyRequests, Code: "RATE_LIMITED", Message: "Too many sign-in attempts, try again later.",
		Details: map[string]any{"retryAfter": retrySeconds(d)}, RetryAfter: d}
}

// argonKey is argon2.IDKey; tests swap it to count (or break) argon2id runs.
var argonKey = argon2.IDKey

// argonSem bounds the argon2id runs of sign-in in flight (each ~19 MiB and a core for tens of ms): logins
// from many IPs and usernames, each under its limits, must not exhaust memory. A login waits at most
// argonWait for a slot, then answers 503.
var (
	argonSem  = make(chan struct{}, 2*runtime.GOMAXPROCS(0))
	argonWait = 2 * time.Second
)

// acquireArgon takes a slot of argonSem, waiting at most argonWait (or until ctx is done): errUnavailable.
func acquireArgon(ctx context.Context) (release func(), err error) {
	t := time.NewTimer(argonWait)
	defer t.Stop()
	select {
	case argonSem <- struct{}{}:
		return func() { <-argonSem }, nil
	case <-ctx.Done():
		return nil, errUnavailable
	case <-t.C:
		return nil, errUnavailable
	}
}

// verifyLogin runs exactly one argon2id verify under a slot of argonSem: against encoded, or against the
// dummy hash when encoded is unreadable (verr != nil), so that path costs the same. err is errUnavailable
// when no slot came free in time (no hash work done).
func (m *Module) verifyLogin(ctx context.Context, encoded, plain string) (ok bool, verr, err error) {
	release, err := acquireArgon(ctx)
	if err != nil {
		m.log.Warn("password login: no argon2id slot", "slots", cap(argonSem))
		return false, nil, err
	}
	defer release()
	ok, verr = VerifyPassword(encoded, plain)
	if verr != nil {
		_, _ = VerifyPassword(dummyHash(), plain)
		return false, verr, nil
	}
	return ok, nil, nil
}

// maskUsername: "a***" (first rune, for logs).
func maskUsername(u string) string {
	for _, r := range u {
		if r < 0x20 || r == 0x7f {
			break
		}
		return string(r) + "***"
	}
	return "***"
}

// maxLoginPasswordBytes bounds what PasswordLogin hashes (72 characters of up to 4 bytes, and some slack).
const maxLoginPasswordBytes = 256

// PasswordLogin signs a customer in with a username and a password and opens a session (auth_method
// 'password'). Limits are checked before any hash work; every attempt that gets that far runs exactly one
// argon2id verify (against a dummy hash when there is no usable credential), and every failure answers
// the same 401 INVALID_CREDENTIALS.
func (m *Module) PasswordLogin(ctx context.Context, rawUsername, password, ip, userAgent string) (LoginResult, error) {
	now := m.now()
	username, uerr := NormalizeUsername(rawUsername)
	limitKey := username
	if uerr != nil { // still limited (and verified) like a real one: no 400 that would leak the rule
		limitKey = strings.ToLower(strings.TrimSpace(rawUsername))
	}
	att, wait, err := m.lim.passwordAttempt(ctx, now, hex.EncodeToString(DestinationHash(m.pepper, "username", limitKey)), ip)
	if err != nil {
		return LoginResult{}, err
	}
	if wait > 0 {
		m.log.Info("password login rate limited", "username_masked", maskUsername(limitKey), "ip", ip)
		return LoginResult{}, loginRateLimited(wait)
	}
	if len(password) > maxLoginPasswordBytes {
		// no real password is this long (the policy caps it at 72 characters): refused before any hash work,
		// with the one body every failure has; the length of a guess is not a secret
		return LoginResult{}, errInvalidCredentials
	}
	res, err := m.passwordLoginAdmitted(ctx, now, username, uerr, limitKey, password, ip, userAgent, att)
	if err != nil && !errors.Is(err, errInvalidCredentials) {
		// busy (no argon2id slot) or broken (DB): not a failed sign-in, so it must not count toward the
		// limits (else filling the pool + 5 requests naming a victim would lock the victim out)
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		if rerr := m.lim.passwordRefund(rctx, att); rerr != nil {
			m.log.Warn("password attempt refund", "err", rerr.Error())
		}
		cancel()
	}
	return res, err
}

// passwordLoginAdmitted is the part of PasswordLogin after the limiter admitted (and recorded) the attempt.
func (m *Module) passwordLoginAdmitted(ctx context.Context, now time.Time, username string, uerr error, limitKey,
	password, ip, userAgent string, att pwAttempt) (LoginResult, error) {
	var (
		cust Customer
		hash *string
		err  error
	)
	found := false
	if uerr == nil {
		cust, err = scanCustomer(m.pool.QueryRow(ctx, `SELECT `+customerCols+`, password_hash FROM customer WHERE username = $1`, username), &hash)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
		case err != nil:
			return LoginResult{}, fmt.Errorf("select customer: %w", err)
		default:
			found = hash != nil && cust.status == "active"
		}
	}
	encoded := dummyHash()
	if found {
		encoded = *hash
	}
	ok, verr, err := m.verifyLogin(ctx, encoded, password)
	if err != nil {
		return LoginResult{}, err
	}
	if verr != nil {
		m.log.Error("password login: stored hash unreadable", "customer_id", cust.ID, "err", verr.Error())
	}
	if !found || !ok || verr != nil {
		m.log.Info("password login failed", "username_masked", maskUsername(limitKey), "ip", ip)
		return LoginResult{}, errInvalidCredentials
	}

	tx, err := m.pool.Begin(ctx)
	if err != nil {
		return LoginResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// the credential and the status may have changed while the hash ran (password change, admin block)
	var still bool
	err = tx.QueryRow(ctx, `SELECT status = 'active' AND password_hash = $2 FROM customer WHERE id = $1 FOR SHARE`, cust.ID, encoded).Scan(&still)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return LoginResult{}, fmt.Errorf("recheck customer: %w", err)
	}
	if !still {
		m.log.Info("password login failed", "username_masked", maskUsername(limitKey), "ip", ip)
		return LoginResult{}, errInvalidCredentials
	}
	sess, err := createSession(ctx, tx, newSession{customerID: cust.ID, method: "password", ip: ip, userAgent: userAgent, now: now})
	if err != nil {
		return LoginResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return LoginResult{}, err
	}
	if err := m.lim.passwordSucceeded(ctx, att); err != nil {
		m.log.Warn("password fail count reset", "err", err.Error())
	}
	m.log.Info("password login", "customer_id", cust.ID, "ip", ip)
	res, err := m.result(cust, sess.id, now)
	if err != nil {
		return LoginResult{}, err
	}
	isNew := false
	res.IsNewCustomer = &isNew
	res.refreshToken, res.refreshUntil = sess.token, sess.expiresAt
	return res, nil
}
