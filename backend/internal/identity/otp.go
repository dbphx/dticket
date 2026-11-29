package identity

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
)

// OTP rules (spec 04 §4.3).
const (
	OtpTTL         = 5 * time.Minute
	OtpMaxAttempts = 5
	ResendAfter    = 60 * time.Second
)

// NewCode is a uniformly random 6-digit code from crypto/rand.
func NewCode() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

// CodeHash = HMAC-SHA256(pepper, challengeId‖code).
func CodeHash(pepper []byte, challengeID, code string) []byte {
	m := hmac.New(sha256.New, pepper)
	m.Write([]byte(challengeID))
	m.Write([]byte(code))
	return m.Sum(nil)
}

// DestinationHash = HMAC-SHA256(pepper, channel‖0‖destination): rate limits and lookups without plaintext.
func DestinationHash(pepper []byte, channel, dest string) []byte {
	m := hmac.New(sha256.New, pepper)
	m.Write([]byte(channel))
	m.Write([]byte{0})
	m.Write([]byte(dest))
	return m.Sum(nil)
}

// apiError is an error answered with the contract body; RetryAfter > 0 sets Retry-After (seconds, ceil).
type apiError struct {
	Status     int
	Code       string
	Message    string
	Details    map[string]any
	RetryAfter time.Duration
}

func (e *apiError) Error() string { return e.Code + ": " + e.Message }

func validation(field, msg string) *apiError {
	return &apiError{Status: http.StatusBadRequest, Code: "VALIDATION_FAILED", Message: "Invalid request.",
		Details: map[string]any{"fields": map[string]string{field: msg}}}
}

func rateLimited(d time.Duration) *apiError {
	return &apiError{Status: http.StatusTooManyRequests, Code: "RATE_LIMITED", Message: "Too many code requests, try again later.",
		Details: map[string]any{"retryAfter": retrySeconds(d)}, RetryAfter: d}
}

func otpLocked(d time.Duration) *apiError {
	e := &apiError{Status: http.StatusTooManyRequests, Code: "OTP_LOCKED", Message: "Too many wrong codes.", RetryAfter: d}
	if d > 0 {
		e.Details = map[string]any{"retryAfter": retrySeconds(d)}
	}
	return e
}

var (
	errOtpExpired = &apiError{Status: http.StatusBadRequest, Code: "OTP_EXPIRED", Message: "The code has expired, request a new one."}
)

// accountLocked: the code was right but the customer is locked (admin block).
func accountLocked() *apiError {
	return &apiError{Status: http.StatusForbidden, Code: "ACCOUNT_LOCKED", Message: "This account is locked."}
}

func otpInvalid(left int) *apiError {
	e := &apiError{Status: http.StatusBadRequest, Code: "OTP_INVALID", Message: "The code is not valid."}
	if left >= 0 {
		e.Details = map[string]any{"attemptsLeft": left}
	}
	return e
}

func retrySeconds(d time.Duration) int64 {
	s := int64((d + time.Second - 1) / time.Second)
	if s < 1 {
		s = 1
	}
	return s
}

// OtpRequest is the body of POST /v1/auth/otp/request.
type OtpRequest struct {
	Channel     string `json:"channel"`
	Destination string `json:"destination"`
	Purpose     string `json:"purpose"`
}

// OtpChallenge is the answer of POST /v1/auth/otp/request.
type OtpChallenge struct {
	ChallengeID string `json:"challengeId"`
	ExpiresAt   string `json:"expiresAt"`
	ResendAfter int64  `json:"resendAfter"` // seconds
	// DevCode is the code itself, only with IDENTITY_DEV=1 and OTP_MODE=log (both refused outside a dev
	// env): the web login shows it so a tester needs no log access.
	DevCode string `json:"devCode,omitempty"`
}

// pending is what Redis keeps for an open challenge: the plaintext destination, only for the
// challenge's lifetime (the table stores a hash and a mask).
type pending struct {
	Channel     string `json:"ch"`
	Destination string `json:"d"`
}

func (m *Module) pendingKey(id string) string { return keyPrefix + "otp:ch:" + id }
func (m *Module) devLastKey(dest string) string {
	return keyPrefix + "dev:otp:last:" + hex.EncodeToString(DestinationHash(m.pepper, "dev", dest))
}

func isoMs(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// RequestOtp validates, rate-limits, stores a challenge and sends (logs) the code. The answer never
// depends on whether a customer has this destination.
func (m *Module) RequestOtp(ctx context.Context, in OtpRequest, ip, userAgent string) (OtpChallenge, error) {
	if in.Purpose != PurposeLogin {
		return OtpChallenge{}, validation("purpose", "must be login")
	}
	if in.Channel != ChannelEmail && in.Channel != ChannelSMS {
		return OtpChallenge{}, validation("channel", "must be email or sms")
	}
	dest, err := NormalizeDestination(in.Channel, in.Destination)
	if err != nil {
		return OtpChallenge{}, validation("destination", err.Error())
	}
	now := m.now()
	dh := DestinationHash(m.pepper, in.Channel, dest)
	dhx := hex.EncodeToString(dh)
	if d, err := m.lim.lockedFor(ctx, now, dhx); err != nil {
		return OtpChallenge{}, err
	} else if d > 0 {
		return OtpChallenge{}, otpLocked(d)
	}
	if d, err := m.lim.hit(ctx, now, dhx, ip); err != nil {
		return OtpChallenge{}, err
	} else if d > 0 {
		return OtpChallenge{}, rateLimited(d)
	}

	if lock, err := m.countAbandoned(ctx, now, dh, dhx); err != nil {
		return OtpChallenge{}, err
	} else if lock > 0 {
		return OtpChallenge{}, otpLocked(lock)
	}

	uid, err := uuid.NewV7()
	if err != nil {
		return OtpChallenge{}, err
	}
	id := uid.String()
	code, err := NewCode()
	if err != nil {
		return OtpChallenge{}, err
	}
	expires := now.Add(OtpTTL)
	masked := MaskDestination(in.Channel, dest)
	_, err = m.pool.Exec(ctx, `INSERT INTO otp_challenge (id, channel, destination_hash, destination_masked, purpose, code_hash,
		max_attempts, expires_at, ip, user_agent, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $11)`,
		id, in.Channel, dh, masked, in.Purpose, CodeHash(m.pepper, id, code), OtpMaxAttempts, expires, inet(ip), clip(userAgent), now)
	if err != nil {
		return OtpChallenge{}, fmt.Errorf("insert otp_challenge: %w", err)
	}
	p, _ := json.Marshal(pending{Channel: in.Channel, Destination: dest})
	if err := m.rdb.Set(ctx, m.pendingKey(id), p, OtpTTL+time.Minute).Err(); err != nil {
		return OtpChallenge{}, fmt.Errorf("otp pending: %w", redisDown(err))
	}
	if m.dev {
		last, _ := json.Marshal(map[string]string{"challengeId": id, "code": code, "expiresAt": isoMs(expires)})
		if err := m.rdb.Set(ctx, m.devLastKey(dest), last, OtpTTL+time.Minute).Err(); err != nil {
			return OtpChallenge{}, fmt.Errorf("dev otp: %w", redisDown(err))
		}
	}
	if m.otpMode == "log" { // dev only (config refuses OTP_MODE=log outside APP_ENV=development|test)
		m.log.Info("otp issued", "destination_masked", masked, "code", code)
	} else {
		m.log.Info("otp issued", "destination_masked", masked)
	}
	out := OtpChallenge{ChallengeID: id, ExpiresAt: isoMs(expires), ResendAfter: int64(ResendAfter / time.Second)}
	if m.dev && m.otpMode == "log" {
		out.DevCode = code
	}
	return out, nil
}

// countAbandoned: the destination's previous challenge, when it was never consumed and got 1 to
// max-1 wrong codes (expired or superseded), is a failed challenge too; it is counted here, once, when
// the next challenge is requested. Exhausted challenges were already counted at their last wrong code;
// a consumed one ended the run of failures. Returns the lock when this count locked the destination.
func (m *Module) countAbandoned(ctx context.Context, now time.Time, dh []byte, dhx string) (time.Duration, error) {
	var attempts, maxAttempts int
	var consumed *time.Time
	err := m.pool.QueryRow(ctx, `SELECT attempts, max_attempts, consumed_at FROM otp_challenge
		WHERE destination_hash = $1 AND purpose = 'login' ORDER BY created_at DESC, id DESC LIMIT 1`, dh).
		Scan(&attempts, &maxAttempts, &consumed)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("previous otp_challenge: %w", err)
	}
	if consumed != nil || attempts == 0 || attempts >= maxAttempts {
		return 0, nil
	}
	return m.lim.failed(ctx, now, dhx)
}

// LoginResult is the answer of a successful verify / refresh.
type LoginResult struct {
	AccessToken   string   `json:"accessToken"`
	ExpiresIn     int64    `json:"expiresIn"`
	Customer      Customer `json:"customer"`
	IsNewCustomer *bool    `json:"isNewCustomer,omitempty"`

	refreshToken string    // "" = no new cookie
	refreshUntil time.Time // cookie expiry
}

// Customer is the public customer shape of the auth answers.
type Customer struct {
	ID       string  `json:"id"`
	Email    *string `json:"email"`
	Phone    *string `json:"phone"`
	FullName *string `json:"fullName"`

	phoneVerified bool
	blocked       bool
	createdAt     time.Time
	status        string
	version       int64 // customer.state_version: the token's cv claim
}

// VerifyOtp checks the code (constant time) and, when right, finds or creates the customer and opens a
// session. Wrong codes are counted on the challenge; a challenge that runs out of attempts counts as a
// failed challenge for its destination.
func (m *Module) VerifyOtp(ctx context.Context, challengeID, code, ip, userAgent string) (LoginResult, error) {
	if _, err := uuid.Parse(challengeID); err != nil {
		return LoginResult{}, otpInvalid(-1)
	}
	now := m.now()
	// I4: every Redis read happens here, before the transaction: a slow Redis must never hold a PG
	// connection and the challenge's row lock (the pool is shared with catalog and the guard's fallbacks).
	var preDestHash []byte
	err := m.pool.QueryRow(ctx, `SELECT destination_hash FROM otp_challenge WHERE id = $1 AND purpose = 'login'`, challengeID).
		Scan(&preDestHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return LoginResult{}, otpInvalid(-1)
	}
	if err != nil {
		return LoginResult{}, fmt.Errorf("select otp_challenge: %w", err)
	}
	dhx := hex.EncodeToString(preDestHash) // destination_hash never changes
	if d, err := m.lim.lockedFor(ctx, now, dhx); err != nil {
		return LoginResult{}, err
	} else if d > 0 {
		return LoginResult{}, otpLocked(d)
	}
	rawPending, err := m.rdb.Get(ctx, m.pendingKey(challengeID)).Bytes()
	pendingGone := errors.Is(err, redis.Nil)
	if err != nil && !pendingGone {
		return LoginResult{}, fmt.Errorf("otp pending: %w", redisDown(err))
	}

	tx, err := m.pool.Begin(ctx)
	if err != nil {
		return LoginResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var (
		channel               string
		destHash, hash        []byte
		attempts, maxAttempts int
		expires               time.Time
		consumed              *time.Time
	)
	err = tx.QueryRow(ctx, `SELECT channel, destination_hash, code_hash, attempts, max_attempts, expires_at, consumed_at
		FROM otp_challenge WHERE id = $1 AND purpose = 'login' FOR UPDATE`, challengeID).
		Scan(&channel, &destHash, &hash, &attempts, &maxAttempts, &expires, &consumed)
	if errors.Is(err, pgx.ErrNoRows) {
		return LoginResult{}, otpInvalid(-1)
	}
	if err != nil {
		return LoginResult{}, fmt.Errorf("select otp_challenge: %w", err)
	}
	if consumed != nil || !now.Before(expires) {
		return LoginResult{}, errOtpExpired
	}
	if attempts >= maxAttempts {
		return LoginResult{}, otpLocked(0)
	}
	if !hmac.Equal(CodeHash(m.pepper, challengeID, code), hash) {
		attempts++
		if _, err := tx.Exec(ctx, `UPDATE otp_challenge SET attempts = $2, updated_at = $3 WHERE id = $1`, challengeID, attempts, now); err != nil {
			return LoginResult{}, fmt.Errorf("count attempt: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return LoginResult{}, err
		}
		if attempts < maxAttempts {
			return LoginResult{}, otpInvalid(maxAttempts - attempts)
		}
		lock, err := m.lim.failed(ctx, now, dhx)
		if err != nil {
			m.log.Error("otp fail count", "err", err.Error())
		}
		return LoginResult{}, otpLocked(lock)
	}

	if pendingGone {
		return LoginResult{}, errOtpExpired
	}
	var p pending
	if err := json.Unmarshal(rawPending, &p); err != nil || p.Channel != channel || !hmac.Equal(DestinationHash(m.pepper, p.Channel, p.Destination), destHash) {
		return LoginResult{}, errOtpExpired
	}
	if _, err := tx.Exec(ctx, `UPDATE otp_challenge SET consumed_at = $2, updated_at = $2 WHERE id = $1`, challengeID, now); err != nil {
		return LoginResult{}, fmt.Errorf("consume otp: %w", err)
	}
	cust, isNew, err := upsertCustomer(ctx, tx, p.Channel, p.Destination, now)
	if err != nil {
		return LoginResult{}, err
	}
	// round 4 I2: a locked customer gets no session and no token (the transaction rolls back)
	if cust.status == "locked" {
		return LoginResult{}, accountLocked()
	}
	method := "otp_email"
	if p.Channel == ChannelSMS {
		method = "otp_sms"
	}
	sess, err := createSession(ctx, tx, newSession{customerID: cust.ID, method: method, ip: ip, userAgent: userAgent, now: now})
	if err != nil {
		return LoginResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return LoginResult{}, err
	}
	_ = m.rdb.Del(ctx, m.pendingKey(challengeID)).Err()
	if err := m.lim.succeeded(ctx, dhx); err != nil {
		m.log.Warn("otp fail count reset", "err", err.Error())
	}
	res, err := m.result(cust, sess.id, now)
	if err != nil {
		return LoginResult{}, err
	}
	res.IsNewCustomer = &isNew
	res.refreshToken, res.refreshUntil = sess.token, sess.expiresAt
	return res, nil
}

func (m *Module) result(c Customer, sid string, now time.Time) (LoginResult, error) {
	at := c.createdAt.Unix()
	tok, err := m.signer.Mint(AccessClaims{Sub: c.ID, Sid: sid, PhoneVerified: c.phoneVerified, Blocked: c.blocked, AccountCreatedAt: &at,
		CustomerVersion: c.version}, now, AccessTokenTTL)
	if err != nil {
		return LoginResult{}, err
	}
	return LoginResult{AccessToken: tok, ExpiresIn: int64(AccessTokenTTL / time.Second), Customer: c}, nil
}

const customerCols = `id::text, email::text, phone, full_name, phone_verified_at IS NOT NULL, status, created_at, state_version`

func scanCustomer(row pgx.Row, extra ...any) (Customer, error) {
	var c Customer
	err := row.Scan(append([]any{&c.ID, &c.Email, &c.Phone, &c.FullName, &c.phoneVerified, &c.status, &c.createdAt, &c.version}, extra...)...)
	c.blocked = c.status == "locked"
	return c, err
}

// upsertCustomer finds the customer by the verified destination or creates it (UUIDv7), marking the
// destination verified. isNew is true when the row was inserted. A new customer, or one whose phone is
// verified only now, changed its state: identity.customer.state goes out with it (EmitState, after the
// upsert's row lock), and c.version is the new version. A login that changes nothing of the state (an
// address verified before, or an e-mail verification: the ticket address stays COALESCE(contact_email,
// email)) writes no event. Freeing an unverified address on another row (below) does not change that row's
// ticket address either (it moves to its contact_email), so it emits nothing.
func upsertCustomer(ctx context.Context, tx pgx.Tx, channel, dest string, now time.Time) (Customer, bool, error) {
	id, err := uuid.NewV7()
	if err != nil {
		return Customer{}, false, err
	}
	col, verified := "email", "email_verified_at"
	if channel == ChannelSMS {
		col, verified = "phone", "phone_verified_at"
	}
	if channel == ChannelEmail {
		// never adopt a row that holds this address unverified (written before contact_email existed): nobody
		// proved it there, so it moves to that row's contact_email and the verifier gets their own account. A
		// row whose only identifier is the address keeps it: its first verifier is its owner.
		if _, err := tx.Exec(ctx, `UPDATE customer SET contact_email = COALESCE(contact_email, email), email = NULL, updated_at = $2
			WHERE email = $1 AND email_verified_at IS NULL AND (phone IS NOT NULL OR google_sub IS NOT NULL)`, dest, now); err != nil {
			return Customer{}, false, fmt.Errorf("free unverified email: %w", err)
		}
	}
	// state_version 0: EmitState makes a new customer's first state version 1
	q := `INSERT INTO customer (id, ` + col + `, ` + verified + `, created_at, updated_at, state_version) VALUES ($1, $2, $3, $3, $3, 0)
		ON CONFLICT (` + col + `) DO UPDATE SET ` + verified + ` = COALESCE(customer.` + verified + `, EXCLUDED.` + verified + `)
		RETURNING ` + customerCols + `, (xmax = 0), ` + verified + ` = $3`
	var isNew, verifiedNow bool
	c, err := scanCustomer(tx.QueryRow(ctx, q, id, dest, now), &isNew, &verifiedNow)
	if err != nil {
		return Customer{}, false, fmt.Errorf("upsert customer: %w", err)
	}
	if isNew || (channel == ChannelSMS && verifiedNow) {
		if c.version, err = EmitState(ctx, tx, c.ID); err != nil {
			return Customer{}, false, err
		}
	}
	return c, isNew, nil
}

// clip keeps at most 512 bytes of valid UTF-8 (user_agent columns): invalid sequences are dropped and the
// cut falls on a rune boundary (a byte cut mid-rune failed the INSERT with 22021 → 500, round 4 I3).
func clip(s string) string {
	s = strings.ToValidUTF8(s, "")
	if len(s) <= 512 {
		return s
	}
	n := 512
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
