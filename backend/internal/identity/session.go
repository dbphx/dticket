package identity

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Buyer session lifetimes and refresh reuse grace (spec 04 §4.2).
const (
	SessionSliding  = 30 * 24 * time.Hour
	SessionAbsolute = 90 * 24 * time.Hour
	ReuseGrace      = 10 * time.Second
)

var errRefreshInvalid = &apiError{Status: http.StatusUnauthorized, Code: "REFRESH_INVALID", Message: "Sign in again."}

// NewRefreshToken is 256 random bits, base64url (43 chars).
func NewRefreshToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// RefreshHash is what session.refresh_token_hash stores: SHA-256 of the token.
func RefreshHash(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}

type newSession struct {
	customerID string
	familyID   string // "" = a new family (login)
	parentID   string
	method     string
	ip         string
	userAgent  string
	now        time.Time
	absolute   time.Time // zero = now + SessionAbsolute
}

type openedSession struct {
	id        string
	token     string
	expiresAt time.Time // sliding expiry (cookie Max-Age)
}

func createSession(ctx context.Context, tx pgx.Tx, s newSession) (openedSession, error) {
	id, err := uuid.NewV7()
	if err != nil {
		return openedSession{}, err
	}
	if s.familyID == "" {
		s.familyID = id.String()
	}
	if s.absolute.IsZero() {
		s.absolute = s.now.Add(SessionAbsolute)
	}
	exp := s.now.Add(SessionSliding)
	if exp.After(s.absolute) {
		exp = s.absolute
	}
	tok, err := NewRefreshToken()
	if err != nil {
		return openedSession{}, err
	}
	var parent any
	if s.parentID != "" {
		parent = s.parentID
	}
	_, err = tx.Exec(ctx, `INSERT INTO session (id, subject_type, subject_id, family_id, refresh_token_hash, parent_session_id,
		auth_method, user_agent, ip, last_used_at, expires_at, absolute_expires_at, created_at, updated_at)
		VALUES ($1, 'customer', $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $9, $9)`,
		id.String(), s.customerID, s.familyID, RefreshHash(tok), parent, s.method, clip(s.userAgent), inet(s.ip), s.now, exp, s.absolute)
	if err != nil {
		return openedSession{}, fmt.Errorf("insert session: %w", err)
	}
	return openedSession{id: id.String(), token: tok, expiresAt: exp}, nil
}

// Refresh rotates a refresh token: the presented one is marked rotated and a child session (same family)
// gets a new token. Reusing a rotated token within ReuseGrace (parallel requests) answers an access token
// for the family's current session without a new cookie; after the grace the whole family is revoked.
func (m *Module) Refresh(ctx context.Context, token, ip, userAgent string) (LoginResult, error) {
	if token == "" {
		return LoginResult{}, errRefreshInvalid
	}
	now := m.now()
	tx, err := m.pool.Begin(ctx)
	if err != nil {
		return LoginResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var (
		id, subject, family, method string
		rotated, revoked            *time.Time
		expires, absolute           time.Time
	)
	err = tx.QueryRow(ctx, `SELECT id::text, subject_id::text, family_id::text, auth_method, rotated_at, revoked_at, expires_at, absolute_expires_at
		FROM session WHERE refresh_token_hash = $1 AND subject_type = 'customer' FOR UPDATE`, RefreshHash(token)).
		Scan(&id, &subject, &family, &method, &rotated, &revoked, &expires, &absolute)
	if errors.Is(err, pgx.ErrNoRows) {
		return LoginResult{}, errRefreshInvalid
	}
	if err != nil {
		return LoginResult{}, fmt.Errorf("select session: %w", err)
	}
	if revoked != nil {
		return LoginResult{}, errRefreshInvalid
	}
	if rotated != nil {
		if now.Sub(*rotated) <= ReuseGrace {
			var current string
			err := tx.QueryRow(ctx, `SELECT id::text FROM session WHERE family_id = $1 AND revoked_at IS NULL AND rotated_at IS NULL
				AND expires_at > $2 ORDER BY created_at DESC, id DESC LIMIT 1`, family, now).Scan(&current)
			if errors.Is(err, pgx.ErrNoRows) {
				return LoginResult{}, errRefreshInvalid
			}
			if err != nil {
				return LoginResult{}, fmt.Errorf("select current session: %w", err)
			}
			cust, err := loadCustomer(ctx, tx, subject)
			if err != nil {
				return LoginResult{}, err
			}
			return m.result(cust, current, now)
		}
		n, err := revokeFamily(ctx, tx, family, "reuse_detected", now)
		if err != nil {
			return LoginResult{}, err
		}
		if err := tx.Commit(ctx); err != nil {
			return LoginResult{}, err
		}
		// audit (spec 04 §4.2): reuse of a rotated refresh token = stolen; the whole family is revoked
		m.log.Warn("refresh token reuse: session family revoked", "family_id", family, "customer_id", subject,
			"session_id", id, "revoked", n, "ip", ip)
		return LoginResult{}, errRefreshInvalid
	}
	if !now.Before(expires) || !now.Before(absolute) {
		_, err := tx.Exec(ctx, `UPDATE session SET revoked_at = $2, revoke_reason = 'expired', updated_at = $2 WHERE id = $1`, id, now)
		if err == nil {
			err = tx.Commit(ctx)
		}
		if err != nil { // the answer stays REFRESH_INVALID; the row is only bookkeeping
			m.log.Error("revoke expired session", "session_id", id, "err", err.Error())
		}
		return LoginResult{}, errRefreshInvalid
	}
	cust, err := loadCustomer(ctx, tx, subject)
	if err != nil {
		return LoginResult{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE session SET rotated_at = $2, last_used_at = $2, updated_at = $2 WHERE id = $1`, id, now); err != nil {
		return LoginResult{}, fmt.Errorf("rotate session: %w", err)
	}
	child, err := createSession(ctx, tx, newSession{customerID: subject, familyID: family, parentID: id, method: method,
		ip: ip, userAgent: userAgent, now: now, absolute: absolute})
	if err != nil {
		return LoginResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return LoginResult{}, err
	}
	res, err := m.result(cust, child.id, now)
	if err != nil {
		return LoginResult{}, err
	}
	res.refreshToken, res.refreshUntil = child.token, child.expiresAt
	return res, nil
}

func loadCustomer(ctx context.Context, tx pgx.Tx, id string) (Customer, error) {
	c, err := scanCustomer(tx.QueryRow(ctx, `SELECT `+customerCols+` FROM customer WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && c.status == "deleted") {
		return Customer{}, errRefreshInvalid
	}
	if err != nil {
		return Customer{}, fmt.Errorf("select customer: %w", err)
	}
	// round 5 m1: a locked customer gets no new token, also when its session escaped the block's revoke
	if c.status == "locked" {
		return Customer{}, accountLocked()
	}
	return c, nil
}

func revokeFamily(ctx context.Context, tx pgx.Tx, family, reason string, now time.Time) (int64, error) {
	tag, err := tx.Exec(ctx, `UPDATE session SET revoked_at = $2, revoke_reason = $3, updated_at = $2
		WHERE family_id = $1 AND revoked_at IS NULL`, family, now, reason)
	if err != nil {
		return 0, fmt.Errorf("revoke family: %w", err)
	}
	return tag.RowsAffected(), nil
}

// Logout revokes the session family of the presented refresh token (all = every session of the customer).
// An unknown or missing token is not an error.
func (m *Module) Logout(ctx context.Context, token string, all bool) error {
	if token == "" {
		return nil
	}
	now := m.now()
	tx, err := m.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var subject, family string
	err = tx.QueryRow(ctx, `SELECT subject_id::text, family_id::text FROM session WHERE refresh_token_hash = $1 AND subject_type = 'customer'`,
		RefreshHash(token)).Scan(&subject, &family)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("select session: %w", err)
	}
	if all {
		_, err = tx.Exec(ctx, `UPDATE session SET revoked_at = $2, revoke_reason = 'logout_all', updated_at = $2
			WHERE subject_type = 'customer' AND subject_id = $1 AND revoked_at IS NULL`, subject, now)
	} else {
		_, err = revokeFamily(ctx, tx, family, "logout", now)
	}
	if err != nil {
		return fmt.Errorf("logout: %w", err)
	}
	return tx.Commit(ctx)
}

// inet is the client address for an inet column (nil when it does not parse).
func inet(ip string) any {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return nil
	}
	return a
}
