package identity

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/dticket/backend/internal/api"
)

// Profile is the buyer's own account (spec 04 §7.2 GET /v1/me; the fields the web uses today).
type Profile struct {
	ID            string  `json:"id"`
	Email         *string `json:"email"`
	EmailVerified bool    `json:"emailVerified"`
	Phone         *string `json:"phone"`
	PhoneVerified bool    `json:"phoneVerified"`
	FullName      *string `json:"fullName"`
	Locale        string  `json:"locale"`
	Status        string  `json:"status"`
}

// Full names: 2..100 letters after trimming and folding runs of spaces; no control characters.
const (
	minNameRunes = 2
	maxNameRunes = 100
)

var errMeNotFound = &apiError{Status: http.StatusNotFound, Code: "NOT_FOUND", Message: "Account not found."}

// WithAuth mounts the signed-in buyer's routes (/v1/me) behind mw (api.BuyerAuth.Middleware). The
// identity module is built before BuyerAuth (which takes its key lookup), so the middleware arrives here.
func (m *Module) WithAuth(mw func(http.Handler) http.Handler) *Module {
	m.auth = mw
	return m
}

func (m *Module) mountMe(r chi.Router) {
	if m.auth == nil {
		return
	}
	r.With(m.auth).Get("/v1/me", m.getMe)
	r.With(m.auth).Patch("/v1/me", m.patchMe)
}

func (m *Module) getMe(w http.ResponseWriter, r *http.Request) {
	p, err := m.Profile(r.Context(), api.CustomerID(r.Context()))
	if err != nil {
		m.fail(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, p)
}

func (m *Module) patchMe(w http.ResponseWriter, r *http.Request) {
	var in struct {
		FullName *string `json:"fullName"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.FullName == nil {
		m.fail(w, r, validation("fullName", "required"))
		return
	}
	p, err := m.SetFullName(r.Context(), api.CustomerID(r.Context()), *in.FullName)
	if err != nil {
		m.fail(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, p)
}

const profileCols = `id::text, email::text, email_verified_at IS NOT NULL, phone, phone_verified_at IS NOT NULL, full_name, locale, status`

func scanProfile(row pgx.Row) (Profile, error) {
	var p Profile
	err := row.Scan(&p.ID, &p.Email, &p.EmailVerified, &p.Phone, &p.PhoneVerified, &p.FullName, &p.Locale, &p.Status)
	if errors.Is(err, pgx.ErrNoRows) {
		return Profile{}, errMeNotFound
	}
	return p, err
}

// Profile reads the buyer's account. A deleted account reads as not found.
func (m *Module) Profile(ctx context.Context, customerID string) (Profile, error) {
	return scanProfile(m.pool.QueryRow(ctx, `SELECT `+profileCols+` FROM customer WHERE id = $1 AND status <> 'deleted'`, customerID))
}

// SetFullName validates and stores the buyer's full name (required before checkout, spec 04 §4.6).
func (m *Module) SetFullName(ctx context.Context, customerID, raw string) (Profile, error) {
	name, err := normalizeName(raw)
	if err != nil {
		return Profile{}, err
	}
	return scanProfile(m.pool.QueryRow(ctx, `UPDATE customer SET full_name = $2, updated_at = now()
		WHERE id = $1 AND status IN ('active', 'locked') RETURNING `+profileCols, customerID, name))
}

// normalizeName trims, folds whitespace runs to one space and checks length and characters.
func normalizeName(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", validation("fullName", "invalid characters")
	}
	for _, r := range raw {
		if unicode.IsControl(r) && !unicode.IsSpace(r) {
			return "", validation("fullName", "invalid characters")
		}
	}
	name := strings.Join(strings.Fields(raw), " ")
	n := utf8.RuneCountInString(name)
	if n < minNameRunes || n > maxNameRunes {
		return "", validation("fullName", "must be 2-100 characters")
	}
	return name, nil
}
