package checkin

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dticket/backend/internal/api"
)

// Device request authentication (spec 03 §4.2 step 3): Authorization: Device <token> (32 random bytes,
// base64url; the server keeps its SHA-256) plus X-Device-Sig, the device's ECDSA P-256 signature (WebCrypto,
// non-extractable key: raw r‖s, base64url) over SigningString, with X-Device-Ts (unix ms) within ±TsWindow
// of the server clock. A token copied off the device is useless without its key.
const (
	// TsWindow is the accepted |server time − X-Device-Ts|.
	TsWindow = 5 * time.Minute
	// maxSignedBody caps the body read for the signature (a scan batch of 200 is far below).
	maxSignedBody = 1 << 20
	// seenEvery: last_seen_at is written at most this often per device (one UPDATE, not one per request).
	seenEvery = 15 * time.Second
)

// Device is the authenticated gate device of a request (DeviceFrom).
type Device struct {
	ID        uuid.UUID
	Label     string
	ShowID    uuid.UUID
	GateID    uuid.UUID
	ExpiresAt time.Time
}

type deviceKey struct{}

// DeviceFrom returns the device Middleware put in ctx.
func DeviceFrom(ctx context.Context) (Device, bool) {
	d, ok := ctx.Value(deviceKey{}).(Device)
	return d, ok
}

// requestTarget is the request-target of the request line exactly as the client sent it: the path, then
// "?" and the raw query when there is one, with no decoding or re-encoding (GET /v1/checkin/sync?since=123
// → "/v1/checkin/sync?since=123"; GET /v1/checkin/lookup?code=ab%2Dcd → "/v1/checkin/lookup?code=ab%2Dcd").
// A device signs `url.pathname + url.search` of the URL it fetches (fetch sends exactly that); the gateways
// proxy_pass without a URI part, so the request line reaches ticketing unchanged.
func requestTarget(r *http.Request) string {
	if r.RequestURI != "" {
		return r.RequestURI
	}
	return r.URL.RequestURI() // a request built in-process (no request line)
}

// SigningString is what the device signs: method \n request-target (requestTarget) \n X-Device-Ts \n
// hex(sha256(body)).
func SigningString(method, requestURI, ts string, body []byte) string {
	sum := sha256.Sum256(body)
	return method + "\n" + requestURI + "\n" + ts + "\n" + hex.EncodeToString(sum[:])
}

// jwk is the public JWK a device sends on enroll (WebCrypto exportKey("jwk") of the public key).
type jwk struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
	D   string `json:"d"`
}

// ParsePublicKey reads a P-256 public JWK {kty:EC, crv:P-256, x, y} (32-byte base64url coordinates) and checks
// the point is on the curve. A JWK carrying a private part (d) is refused.
func ParsePublicKey(raw json.RawMessage) (*ecdsa.PublicKey, error) {
	var k jwk
	if err := json.Unmarshal(raw, &k); err != nil {
		return nil, errors.New("publicKey is not a JWK object")
	}
	if k.Kty != "EC" || k.Crv != "P-256" {
		return nil, errors.New("publicKey must be kty EC, crv P-256")
	}
	if k.D != "" {
		return nil, errors.New("publicKey must not carry a private key")
	}
	x, errX := base64.RawURLEncoding.DecodeString(strings.TrimRight(k.X, "="))
	y, errY := base64.RawURLEncoding.DecodeString(strings.TrimRight(k.Y, "="))
	if errX != nil || errY != nil || len(x) != 32 || len(y) != 32 {
		return nil, errors.New("publicKey x and y must be 32-byte base64url")
	}
	// the uncompressed point 0x04‖x‖y: refused off the curve (and at infinity)
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), append(append([]byte{4}, x...), y...))
	if err != nil {
		return nil, errors.New("publicKey is not a point on P-256")
	}
	return pub, nil
}

// decodeSig reads X-Device-Sig: strict unpadded base64url of raw r‖s (64 bytes), so a signature has exactly
// one accepted spelling.
func decodeSig(sig string) ([]byte, bool) {
	b, err := base64.RawURLEncoding.Strict().DecodeString(sig)
	return b, err == nil && len(b) == 64
}

// VerifySignature checks sig (strict unpadded base64url of raw r‖s, 64 bytes) over msg with SHA-256.
func VerifySignature(pub *ecdsa.PublicKey, msg, sig string) bool {
	b, ok := decodeSig(sig)
	if !ok {
		return false
	}
	d := sha256.Sum256([]byte(msg))
	return ecdsa.Verify(pub, d[:], new(big.Int).SetBytes(b[:32]), new(big.Int).SetBytes(b[32:]))
}

var errTs = errors.New("X-Device-Ts missing or outside the window")

// checkTimestamp parses X-Device-Ts (unix ms) and checks it is within TsWindow of now.
func checkTimestamp(ts string, now time.Time) (time.Time, error) {
	ms, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || len(ts) > 15 {
		return time.Time{}, errTs
	}
	t := time.UnixMilli(ms)
	if d := now.Sub(t); d > TsWindow || d < -TsWindow {
		return time.Time{}, errTs
	}
	return t, nil
}

// replayCache remembers the signatures seen within the window, per process: a captured signed request replayed
// is refused. Keyed on device id + r, not on the header: (r, s) and (r, n−s) both verify (ecdsa.Verify takes
// high S, and WebCrypto does not normalize it), and r alone fixes the signature's random nonce. ECDSA signatures
// are randomized, so a device's own retry signs anew (another r).
// Replicas do not share it: a replay sent to another replica within the window passes (the device endpoints
// are idempotent; the ts window bounds it).
type replayCache struct {
	mu   sync.Mutex
	ttl  time.Duration
	seen map[string]time.Time
	next time.Time // next sweep
}

func newReplayCache(ttl time.Duration) *replayCache {
	return &replayCache{ttl: ttl, seen: map[string]time.Time{}}
}

// first records key at now and reports whether it was not seen within the ttl.
func (c *replayCache) first(key string, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if now.After(c.next) {
		for k, at := range c.seen {
			if now.Sub(at) > c.ttl {
				delete(c.seen, k)
			}
		}
		c.next = now.Add(c.ttl / 4)
	}
	if at, ok := c.seen[key]; ok && now.Sub(at) <= c.ttl {
		return false
	}
	c.seen[key] = now
	return true
}

// HashSecret is the stored form of an enroll code or a device token.
func HashSecret(s string) []byte {
	h := sha256.Sum256([]byte(s))
	return h[:]
}

// DeviceAuth authenticates the device routes (Middleware).
type DeviceAuth struct {
	pool   *pgxpool.Pool
	log    *slog.Logger
	replay *replayCache
	now    func() time.Time
}

// NewDeviceAuth: pool is ticketing's (search_path ticketing).
func NewDeviceAuth(pool *pgxpool.Pool, log *slog.Logger) *DeviceAuth {
	if log == nil {
		log = slog.Default()
	}
	return &DeviceAuth{pool: pool, log: log, replay: newReplayCache(2 * TsWindow), now: time.Now}
}

// ErrSignature / ErrRevoked are Authenticate's refusals: 401 DEVICE_SIGNATURE_INVALID / DEVICE_REVOKED.
var (
	ErrSignature = errors.New("device signature invalid")
	ErrRevoked   = errors.New("device revoked or expired")
)

// Authenticate checks the device headers of r and returns its device and the body it read (restored on r).
// Order: token → timestamp → signature → replay → status, so a copied token without the device key learns
// nothing about the device. A REVOKED / EXPIRED device that signs correctly gets ErrRevoked with the device
// (so it can wipe its data, and Task 6 can quarantine its scans).
func (a *DeviceAuth) Authenticate(r *http.Request) (Device, error) {
	var d Device
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Device") || token == "" {
		return d, ErrSignature
	}
	now := a.now()
	ts := r.Header.Get("X-Device-Ts")
	if _, err := checkTimestamp(ts, now); err != nil {
		return d, ErrSignature
	}
	sig := r.Header.Get("X-Device-Sig")
	if sig == "" {
		return d, ErrSignature
	}
	var body []byte
	if r.Body != nil {
		var err error
		if body, err = io.ReadAll(io.LimitReader(r.Body, maxSignedBody+1)); err != nil || len(body) > maxSignedBody {
			return d, ErrSignature
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	var (
		status  string
		keyRaw  []byte
		gate    *uuid.UUID
		expires *time.Time
		seen    *time.Time
	)
	err := a.pool.QueryRow(r.Context(), `SELECT id, label, show_id, gate_id, status, device_public_key, expires_at, last_seen_at
	  FROM checkin_device WHERE token_hash = $1`, HashSecret(token)).
		Scan(&d.ID, &d.Label, &d.ShowID, &gate, &status, &keyRaw, &expires, &seen)
	if errors.Is(err, pgx.ErrNoRows) {
		return Device{}, ErrSignature
	}
	if err != nil {
		return Device{}, err
	}
	pub, err := ParsePublicKey(keyRaw)
	if err != nil || !VerifySignature(pub, SigningString(r.Method, requestTarget(r), ts, body), sig) {
		return Device{}, ErrSignature
	}
	raw, _ := decodeSig(sig) // verified above
	if !a.replay.first(d.ID.String()+":"+hex.EncodeToString(raw[:32]), now) {
		return Device{}, ErrSignature
	}
	if gate != nil {
		d.GateID = *gate
	}
	if expires != nil {
		d.ExpiresAt = *expires
	}
	if status != "ACTIVE" || expires == nil || !now.Before(*expires) {
		if status == "ACTIVE" { // lazily mark it
			_, _ = a.pool.Exec(r.Context(), `UPDATE checkin_device SET status = 'EXPIRED' WHERE id = $1 AND status = 'ACTIVE' AND expires_at <= now()`, d.ID)
		}
		return d, ErrRevoked
	}
	if seen == nil || now.Sub(*seen) >= seenEvery {
		if _, err := a.pool.Exec(r.Context(), `UPDATE checkin_device SET last_seen_at = now() WHERE id = $1`, d.ID); err != nil {
			a.log.Warn("checkin: last_seen_at not updated", "device", d.ID.String(), "err", err.Error())
		}
	}
	return d, nil
}

// Middleware authenticates the request (Authenticate) and puts its Device in the context; else 401
// DEVICE_SIGNATURE_INVALID or DEVICE_REVOKED.
func (a *DeviceAuth) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d, err := a.Authenticate(r)
		if err != nil {
			renderAuthErr(w, a.log, err)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), deviceKey{}, d)))
	})
}

// renderAuthErr answers an Authenticate error: 401 DEVICE_SIGNATURE_INVALID / DEVICE_REVOKED, else 500.
func renderAuthErr(w http.ResponseWriter, log *slog.Logger, err error) {
	switch {
	case errors.Is(err, ErrSignature):
		api.RenderError(w, http.StatusUnauthorized, "DEVICE_SIGNATURE_INVALID", "Device signature invalid.", nil)
	case errors.Is(err, ErrRevoked):
		api.RenderError(w, http.StatusUnauthorized, "DEVICE_REVOKED", "This device is revoked or expired.", nil)
	default:
		log.Error("checkin: device auth failed", "err", err.Error())
		api.RenderError(w, http.StatusInternalServerError, "INTERNAL", "Internal error.", nil)
	}
}
