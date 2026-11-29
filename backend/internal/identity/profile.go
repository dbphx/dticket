package identity

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/pgerr"
	"github.com/dticket/backend/internal/platform"
)

// Profile is the buyer's own account (spec 04 §7.2 GET /v1/me). ProfileComplete = full name, username and
// password all set (plan Global Constraints); the password itself is never returned, only HasPassword.
// Email is the contact e-mail the buyer typed (customer.contact_email, unverified, not unique, never a
// sign-in), else the login e-mail; EmailVerified is true only when that address is the verified login
// e-mail. LoginEmail is customer.email: written only by the e-mail OTP / Google sign-in.
type Profile struct {
	ID              string  `json:"id"`
	Email           *string `json:"email"`
	EmailVerified   bool    `json:"emailVerified"`
	LoginEmail      *string `json:"loginEmail"`
	Phone           *string `json:"phone"`
	PhoneVerified   bool    `json:"phoneVerified"`
	FullName        *string `json:"fullName"`
	Locale          string  `json:"locale"`
	Status          string  `json:"status"`
	Username        *string `json:"username"`
	HasPassword     bool    `json:"hasPassword"`
	DateOfBirth     *string `json:"dateOfBirth"` // YYYY-MM-DD
	Gender          *string `json:"gender"`
	ProfileComplete bool    `json:"profileComplete"`
}

// Full names: 2..100 letters after trimming and folding runs of spaces; no control characters.
const (
	minNameRunes = 2
	maxNameRunes = 100
)

// Age bounds of a date of birth, in whole years on today's date in Vietnam.
const (
	MinAgeYears = 13
	MaxAgeYears = 120
)

// PasswordResetWindow: a session opened by an OTP sign-in at most this long ago may set a new password
// without the current one ("Quên mật khẩu": sign in by phone, then set a new password).
const PasswordResetWindow = 15 * time.Minute

// vnZone is Asia/Ho_Chi_Minh (UTC+7, no DST), fixed so that no tzdata is needed.
var vnZone = time.FixedZone("ICT", 7*3600)

var genders = map[string]bool{"male": true, "female": true, "other": true, "undisclosed": true}

var (
	errMeNotFound        = &apiError{Status: http.StatusNotFound, Code: "NOT_FOUND", Message: "Account not found."}
	errAccountAlreadySet = &apiError{Status: http.StatusConflict, Code: "ACCOUNT_ALREADY_SET",
		Message: "The username and password of this account are already set."}
	errUsernameTaken = &apiError{Status: http.StatusConflict, Code: "USERNAME_TAKEN", Message: "This username is taken."}
	errNoSession     = &apiError{Status: http.StatusUnauthorized, Code: "UNAUTHENTICATED", Message: "Authentication required."}
)

func validations(issues map[string]string) *apiError {
	return &apiError{Status: http.StatusBadRequest, Code: "VALIDATION_FAILED", Message: "Invalid request.",
		Details: map[string]any{"fields": issues}}
}

func passwordChangeLimited(d time.Duration) *apiError {
	return &apiError{Status: http.StatusTooManyRequests, Code: "RATE_LIMITED", Message: "Too many wrong passwords, try again later.",
		Details: map[string]any{"retryAfter": retrySeconds(d)}, RetryAfter: d}
}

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
	r.With(m.auth).Put("/v1/me/account", m.putAccount)
	r.With(m.auth).Put("/v1/me/password", m.putPassword)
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

// sessionAlive answers 401 when the access token's session was revoked (signed out, or a password change
// elsewhere): the token outlives it by up to its TTL, and must not edit the account meanwhile. A sid with
// no session row at all is forgiven only in dev mode (m.dev, which mounts POST /dev/token): only it mints those (random sid, no row; the
// route is mounted only with IDENTITY_DEV=1, which config refuses outside dev/test); every real login,
// OTP and refresh writes the row before it mints the token (TestSessionRowsBehindRealTokens).
func (m *Module) sessionAlive(ctx context.Context, customerID, sid string) error {
	if _, perr := uuid.Parse(sid); perr != nil {
		return errNoSession
	}
	var live bool
	err := m.pool.QueryRow(ctx, `SELECT revoked_at IS NULL FROM session WHERE id = $1 AND subject_type = 'customer' AND subject_id = $2`,
		sid, customerID).Scan(&live)
	if errors.Is(err, pgx.ErrNoRows) {
		if m.dev {
			return nil
		}
		return errNoSession
	}
	if err == nil && !live {
		return errNoSession
	}
	if err != nil {
		return fmt.Errorf("select session: %w", err)
	}
	return nil
}

func (m *Module) patchMe(w http.ResponseWriter, r *http.Request) {
	in, ok := decodeFields(w, r)
	if !ok {
		return
	}
	if err := m.sessionAlive(r.Context(), api.CustomerID(r.Context()), api.SessionID(r.Context())); err != nil {
		m.fail(w, r, err)
		return
	}
	p, err := m.EditProfile(r.Context(), api.CustomerID(r.Context()), in)
	if err != nil {
		m.fail(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, p)
}

func (m *Module) putAccount(w http.ResponseWriter, r *http.Request) {
	in, ok := decodeFields(w, r)
	if !ok {
		return
	}
	if err := m.sessionAlive(r.Context(), api.CustomerID(r.Context()), api.SessionID(r.Context())); err != nil {
		m.fail(w, r, err)
		return
	}
	p, err := m.CompleteAccount(r.Context(), api.CustomerID(r.Context()), in)
	if err != nil {
		m.fail(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, p)
}

func (m *Module) putPassword(w http.ResponseWriter, r *http.Request) {
	in, ok := decodeFields(w, r)
	if !ok {
		return
	}
	if err := m.ChangePassword(r.Context(), api.CustomerID(r.Context()), api.SessionID(r.Context()), in, m.clientIP(r)); err != nil {
		m.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Fields is a JSON object body read field by field: an absent key, a null and a value are three cases.
type Fields map[string]json.RawMessage

// decodeFields reads a JSON object body (an empty body is an empty object).
func decodeFields(w http.ResponseWriter, r *http.Request) (Fields, bool) {
	var in Fields
	if !decode(w, r, &in) {
		return nil, false
	}
	if in == nil {
		in = Fields{}
	}
	return in, true
}

// str reads key as a string: present=false when absent, null=true for JSON null; a non-string is an issue.
func (f Fields) str(key string, issues map[string]string) (val string, present, null bool) {
	raw, ok := f[key]
	if !ok {
		return "", false, false
	}
	if string(raw) == "null" {
		return "", true, true
	}
	if err := json.Unmarshal(raw, &val); err != nil {
		issues[key] = "must be a string"
		return "", true, false
	}
	return val, true, false
}

// unknown adds an issue for every key not in allowed (and a specific one for the keys in fixed).
func (f Fields) unknown(issues map[string]string, fixed map[string]string, allowed ...string) {
	for k := range f {
		known := false
		for _, a := range allowed {
			known = known || k == a
		}
		if known {
			continue
		}
		if msg, ok := fixed[k]; ok {
			issues[k] = msg
		} else {
			issues[k] = "unknown field"
		}
	}
}

// edit is a parsed change of the personal details: nil = keep; for email / dateOfBirth / gender a pointer
// to "" = clear.
type edit struct {
	fullName, email, dateOfBirth, gender *string
	// emailIfUnset (PATCH only): the contact e-mail is set only while there is none (atomic in the UPDATE)
	emailIfUnset *string
}

var clearValue = new(string)

func fieldPresent(f Fields, key string) bool { _, ok := f[key]; return ok }

// parseDetails reads fullName, email, dateOfBirth and gender. With account (PUT /v1/me/account) fullName is
// required and a null / "" optional field means "not given"; otherwise (PATCH) a null / "" clears it.
func (m *Module) parseDetails(f Fields, issues map[string]string, account bool) edit {
	var e edit
	if v, present, null := f.str("fullName", issues); present || account {
		if _, bad := issues["fullName"]; !bad {
			if !present || null {
				issues["fullName"] = "required"
			} else if name, err := normalizeName(v); err != nil {
				issues["fullName"] = fieldMessage(err, "fullName")
			} else {
				e.fullName = &name
			}
		}
	}
	if v, present, null := f.str("email", issues); present {
		if _, bad := issues["email"]; !bad {
			switch {
			case null || strings.Trim(v, " ") == "":
				if !account {
					e.email = clearValue
				}
			default:
				if em, ok := platform.NormalizeEmail(v); ok {
					e.email = &em
				} else {
					issues["email"] = "invalid e-mail address"
				}
			}
		}
	}
	if v, present, null := f.str("emailIfUnset", issues); present && !account {
		if _, bad := issues["emailIfUnset"]; !bad {
			em, ok := platform.NormalizeEmail(v)
			switch {
			case null || !ok:
				issues["emailIfUnset"] = "invalid e-mail address"
			case e.email != nil || fieldPresent(f, "email"):
				issues["emailIfUnset"] = "cannot be combined with email"
			default:
				e.emailIfUnset = &em
			}
		}
	}
	if v, present, null := f.str("dateOfBirth", issues); present {
		if _, bad := issues["dateOfBirth"]; !bad {
			switch {
			case null || v == "":
				if !account {
					e.dateOfBirth = clearValue
				}
			default:
				if d, msg := m.parseDOB(v); msg != "" {
					issues["dateOfBirth"] = msg
				} else {
					e.dateOfBirth = &d
				}
			}
		}
	}
	if v, present, null := f.str("gender", issues); present {
		if _, bad := issues["gender"]; !bad {
			switch {
			case null || v == "":
				if !account {
					e.gender = clearValue
				}
			case genders[v]:
				e.gender = &v
			default:
				issues["gender"] = "must be male, female, other or undisclosed"
			}
		}
	}
	return e
}

// parseDOB checks "YYYY-MM-DD" (a real date) and an age of MinAgeYears..MaxAgeYears today in Vietnam.
func (m *Module) parseDOB(s string) (string, string) {
	d, err := time.Parse("2006-01-02", s)
	if err != nil || len(s) != 10 {
		return "", "must be a date YYYY-MM-DD"
	}
	today := m.now().In(vnZone)
	age := today.Year() - d.Year()
	if today.Month() < d.Month() || (today.Month() == d.Month() && today.Day() < d.Day()) {
		age--
	}
	if age < MinAgeYears || age > MaxAgeYears {
		return "", "age must be " + strconv.Itoa(MinAgeYears) + "-" + strconv.Itoa(MaxAgeYears) + " years"
	}
	return s, ""
}

// fieldMessage is the field message of a validation error (or err's text).
func fieldMessage(err error, field string) string {
	var ae *apiError
	if errors.As(err, &ae) {
		if fs, ok := ae.Details["fields"].(map[string]string); ok && fs[field] != "" {
			return fs[field]
		}
	}
	return err.Error()
}

// setClauses appends the UPDATE assignments of e (args continue after the given ones). The e-mail goes to
// contact_email only: customer.email is the verified login identifier and is never written from a profile.
func (e edit) setClauses(sets []string, args []any) ([]string, []any) {
	arg := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}
	orNull := func(p *string) any {
		if *p == "" {
			return nil
		}
		return *p
	}
	if e.fullName != nil {
		sets = append(sets, "full_name = "+arg(*e.fullName))
	}
	if e.email != nil {
		sets = append(sets, "contact_email = "+arg(orNull(e.email))+"::text::citext")
	}
	if e.emailIfUnset != nil {
		// one statement decides: an e-mail set meanwhile (another tab) is never overwritten
		sets = append(sets, "contact_email = COALESCE(contact_email, "+arg(*e.emailIfUnset)+"::text::citext)")
	}
	if e.dateOfBirth != nil {
		sets = append(sets, "date_of_birth = "+arg(orNull(e.dateOfBirth))+"::text::date")
	}
	if e.gender != nil {
		sets = append(sets, "gender = "+arg(orNull(e.gender))+"::text")
	}
	return sets, args
}

// detailsErr maps a constraint violation of a details UPDATE to its answer (nil = not one).
func detailsErr(err error) error {
	if pgerr.Is(err, "23505", "customer_username_key") {
		return errUsernameTaken
	}
	return nil
}

const profileCols = `id::text, COALESCE(contact_email, email)::text,
	(email IS NOT NULL AND email_verified_at IS NOT NULL AND COALESCE(contact_email, email) = email), email::text, phone, phone_verified_at IS NOT NULL, full_name, locale,
	status, username::text, password_hash IS NOT NULL, to_char(date_of_birth, 'YYYY-MM-DD'), gender,
	(full_name IS NOT NULL AND username IS NOT NULL AND password_hash IS NOT NULL)`

func scanProfile(row pgx.Row) (Profile, error) {
	var p Profile
	err := row.Scan(&p.ID, &p.Email, &p.EmailVerified, &p.LoginEmail, &p.Phone, &p.PhoneVerified, &p.FullName, &p.Locale, &p.Status,
		&p.Username, &p.HasPassword, &p.DateOfBirth, &p.Gender, &p.ProfileComplete)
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
	return m.update(ctx, customerID, edit{fullName: &name})
}

// EditProfile is PATCH /v1/me: fullName, email, dateOfBirth, gender (null / "" clears the optional ones).
// The username and the password are not edited here.
func (m *Module) EditProfile(ctx context.Context, customerID string, f Fields) (Profile, error) {
	issues := map[string]string{}
	f.unknown(issues, map[string]string{
		"username": "cannot be changed",
		"password": "use PUT /v1/me/password",
	}, "fullName", "email", "emailIfUnset", "dateOfBirth", "gender")
	e := m.parseDetails(f, issues, false)
	if len(f) == 0 {
		issues["fullName"] = "required"
	}
	if len(issues) > 0 {
		return Profile{}, validations(issues)
	}
	return m.update(ctx, customerID, e)
}

// update writes the edit and the customer's new state (EmitState) in one transaction.
func (m *Module) update(ctx context.Context, customerID string, e edit) (Profile, error) {
	sets, args := e.setClauses([]string{"updated_at = $2"}, []any{customerID, m.now()})
	var p Profile
	err := pgx.BeginFunc(ctx, m.pool, func(tx pgx.Tx) error {
		var err error
		p, err = scanProfile(tx.QueryRow(ctx, `UPDATE customer SET `+strings.Join(sets, ", ")+`
		WHERE id = $1 AND status IN ('active', 'locked') RETURNING `+profileCols, args...))
		if err != nil {
			return err
		}
		_, err = EmitState(ctx, tx, customerID)
		return err
	})
	if mapped := detailsErr(err); mapped != nil {
		return Profile{}, mapped
	}
	if err != nil {
		return Profile{}, err
	}
	return p, nil
}

// CompleteAccount is PUT /v1/me/account: the one-time username + password + personal details. Everything is
// validated first, the password is hashed before the transaction, and the customer row is locked so that two
// tabs cannot both set it (the second answers ACCOUNT_ALREADY_SET); the citext UNIQUE username settles two
// customers racing for one name (USERNAME_TAKEN). profile_completed_at is set the first time.
func (m *Module) CompleteAccount(ctx context.Context, customerID string, f Fields) (Profile, error) {
	var phone, username *string
	err := m.pool.QueryRow(ctx, `SELECT phone, username::text FROM customer WHERE id = $1 AND status IN ('active', 'locked')`,
		customerID).Scan(&phone, &username)
	if errors.Is(err, pgx.ErrNoRows) {
		return Profile{}, errMeNotFound
	}
	if err != nil {
		return Profile{}, fmt.Errorf("select customer: %w", err)
	}

	issues := map[string]string{}
	f.unknown(issues, nil, "username", "password", "fullName", "email", "dateOfBirth", "gender")
	e := m.parseDetails(f, issues, true)
	rawUser, _, _ := f.str("username", issues)
	user, uerr := NormalizeUsername(rawUser)
	if _, bad := issues["username"]; !bad && uerr != nil {
		issues["username"] = uerr.Error()
	}
	pw, present, null := f.str("password", issues)
	if _, bad := issues["password"]; !bad {
		policyUser := user
		if uerr != nil {
			policyUser = strings.TrimSpace(rawUser)
		}
		if !present || null {
			issues["password"] = "required"
		} else if perr := CheckPasswordPolicy(pw, policyUser, deref(phone)); perr != nil {
			issues["password"] = perr.Error()
		}
	}
	if len(issues) > 0 {
		return Profile{}, validations(issues)
	}
	if username != nil {
		return Profile{}, errAccountAlreadySet
	}
	// a name already taken answers before the hash work (the UNIQUE index still decides a race); the
	// customer's USERNAME_TAKEN answers are limited, so the lookup cannot probe names at full speed
	if wait, err := m.lim.usernameLookupWait(ctx, m.now(), customerID); err != nil {
		return Profile{}, err
	} else if wait > 0 {
		return Profile{}, &apiError{Status: http.StatusTooManyRequests, Code: "RATE_LIMITED",
			Message: "Too many taken usernames, try again later.", Details: map[string]any{"retryAfter": retrySeconds(wait)}, RetryAfter: wait}
	}
	var taken bool
	if err := m.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM customer WHERE username = $1)`, user).Scan(&taken); err != nil {
		return Profile{}, fmt.Errorf("username lookup: %w", err)
	}
	if taken {
		if err := m.lim.usernameTaken(ctx, m.now(), customerID); err != nil {
			return Profile{}, err
		}
		return Profile{}, errUsernameTaken
	}
	hash, err := HashPassword(ctx, pw)
	if err != nil {
		return Profile{}, err
	}

	now := m.now()
	tx, err := m.pool.Begin(ctx)
	if err != nil {
		return Profile{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	err = tx.QueryRow(ctx, `SELECT username::text FROM customer WHERE id = $1 AND status IN ('active', 'locked') FOR UPDATE`,
		customerID).Scan(&username)
	if errors.Is(err, pgx.ErrNoRows) {
		return Profile{}, errMeNotFound
	}
	if err != nil {
		return Profile{}, fmt.Errorf("lock customer: %w", err)
	}
	if username != nil {
		return Profile{}, errAccountAlreadySet
	}
	sets, args := e.setClauses([]string{"updated_at = $2", "username = $3", "password_hash = $4", "password_set_at = $2",
		"profile_completed_at = COALESCE(profile_completed_at, $2)"}, []any{customerID, now, user, hash})
	p, err := scanProfile(tx.QueryRow(ctx, `UPDATE customer SET `+strings.Join(sets, ", ")+` WHERE id = $1 RETURNING `+profileCols, args...))
	if mapped := detailsErr(err); mapped != nil {
		return Profile{}, mapped
	}
	if err != nil {
		return Profile{}, fmt.Errorf("complete account: %w", err)
	}
	if _, err := EmitState(ctx, tx, customerID); err != nil {
		return Profile{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		if mapped := detailsErr(err); mapped != nil {
			return Profile{}, mapped
		}
		return Profile{}, err
	}
	m.log.Info("account completed", "customer_id", customerID, "username_masked", maskUsername(user))
	return p, nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// ChangePassword is PUT /v1/me/password {currentPassword?, newPassword}. The current password is required
// when the customer has one, unless the current session family was opened by an OTP sign-in at most
// PasswordResetWindow ago ("Quên mật khẩu"). Wrong current passwords count toward the per-username
// password limiter (as sign-in failures). On success every other session of the customer is revoked; the
// current session family stays signed in.
func (m *Module) ChangePassword(ctx context.Context, customerID, sid string, f Fields, ip string) error {
	issues := map[string]string{}
	f.unknown(issues, nil, "currentPassword", "newPassword")
	current, hasCurrent, _ := f.str("currentPassword", issues)
	newPw, present, null := f.str("newPassword", issues)
	if _, bad := issues["newPassword"]; !bad && (!present || null) {
		issues["newPassword"] = "required"
	}
	if len(issues) > 0 {
		return validations(issues)
	}

	var (
		phone, username, hash *string
		setAt                 *time.Time
		family, method        string
		live                  bool
		root                  time.Time
	)
	err := m.pool.QueryRow(ctx, `SELECT phone, username::text, password_hash, password_set_at FROM customer
		WHERE id = $1 AND status IN ('active', 'locked')`, customerID).Scan(&phone, &username, &hash, &setAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return errMeNotFound
	}
	if err != nil {
		return fmt.Errorf("select customer: %w", err)
	}
	if _, perr := uuid.Parse(sid); perr != nil {
		return errNoSession
	}
	err = m.pool.QueryRow(ctx, `SELECT s.family_id::text, s.auth_method, s.revoked_at IS NULL,
		(SELECT min(f.created_at) FROM session f WHERE f.family_id = s.family_id)
		FROM session s WHERE s.id = $1 AND s.subject_type = 'customer' AND s.subject_id = $2`, sid, customerID).
		Scan(&family, &method, &live, &root)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !live) {
		return errNoSession // the access token outlived its session (signed out, or a password change elsewhere)
	}
	if err != nil {
		return fmt.Errorf("select session: %w", err)
	}
	if perr := CheckPasswordPolicy(newPw, deref(username), deref(phone)); perr != nil {
		return validation("newPassword", perr.Error())
	}

	now := m.now()
	// the family's first session: a refresh rotates into a child session with a new created_at. One reset
	// per OTP sign-in: a password set since that sign-in needs to be given to change it again.
	recentOTP := (method == "otp_sms" || method == "otp_email") && now.Sub(root) <= PasswordResetWindow &&
		(setAt == nil || setAt.Before(root))
	if hash != nil && !recentOTP {
		if !hasCurrent || current == "" {
			return validation("currentPassword", "required")
		}
		if err := m.checkCurrentPassword(ctx, now, customerID, deref(username), *hash, current, ip); err != nil {
			return err
		}
	}
	newHash, err := HashPassword(ctx, newPw)
	if err != nil {
		return err
	}

	tx, err := m.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var stored *string
	err = tx.QueryRow(ctx, `SELECT password_hash FROM customer WHERE id = $1 AND status IN ('active', 'locked') FOR UPDATE`, customerID).Scan(&stored)
	if errors.Is(err, pgx.ErrNoRows) {
		return errMeNotFound
	}
	if err != nil {
		return fmt.Errorf("lock customer: %w", err)
	}
	// under the customer lock: a password change from another session in the meantime revoked this one
	if err := tx.QueryRow(ctx, `SELECT revoked_at IS NULL FROM session WHERE id = $1`, sid).Scan(&live); err != nil {
		return fmt.Errorf("recheck session: %w", err)
	}
	if !live {
		return errNoSession
	}
	// the current password was skipped (none yet, or the OTP reset): a password set meanwhile by a
	// concurrent request needs to be given now
	if (hash == nil || recentOTP) && deref(stored) != deref(hash) {
		return validation("currentPassword", "required")
	}
	if _, err := tx.Exec(ctx, `UPDATE customer SET password_hash = $2, password_set_at = $3, updated_at = $3,
		profile_completed_at = CASE WHEN profile_completed_at IS NULL AND full_name IS NOT NULL AND username IS NOT NULL
			THEN $3 ELSE profile_completed_at END
		WHERE id = $1`, customerID, newHash, now); err != nil {
		return fmt.Errorf("set password: %w", err)
	}
	if _, err := EmitState(ctx, tx, customerID); err != nil {
		return err
	}
	// 'logout_all': the owner ends every other session (the same reason as "sign out everywhere")
	tag, err := tx.Exec(ctx, `UPDATE session SET revoked_at = $3, revoke_reason = 'logout_all', updated_at = $3
		WHERE subject_type = 'customer' AND subject_id = $1 AND family_id <> $2 AND revoked_at IS NULL`, customerID, family, now)
	if err != nil {
		return fmt.Errorf("revoke other sessions: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	m.log.Info("password changed", "customer_id", customerID, "reset", hash != nil && recentOTP, "first", hash == nil,
		"other_sessions_revoked", tag.RowsAffected())
	return nil
}

// checkCurrentPassword verifies the current password through the argon2id pool under the per-username
// password limiter: a wrong one is a 400 on currentPassword (the buyer is signed in) and a counted failure.
func (m *Module) checkCurrentPassword(ctx context.Context, now time.Time, customerID, username, hash, current, ip string) error {
	key := username
	if key == "" { // a password without a username (SetPassword): limit by the customer
		key = "customer:" + customerID
	}
	att, wait, err := m.lim.passwordAttempt(ctx, now, hex.EncodeToString(DestinationHash(m.pepper, "username", key)), ip)
	if err != nil {
		return err
	}
	if wait > 0 {
		return passwordChangeLimited(wait)
	}
	ok, verr, err := m.verifyLogin(ctx, hash, current)
	if err != nil { // busy: not a failure
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		if rerr := m.lim.passwordRefund(rctx, att); rerr != nil {
			m.log.Warn("password attempt refund", "err", rerr.Error())
		}
		cancel()
		return err
	}
	if verr != nil { // not the buyer's mistake, but still no proof of the current password
		m.log.Error("password change: stored hash unreadable, current password cannot be checked", "customer_id", customerID, "err", verr.Error())
		return validation("currentPassword", "wrong password")
	}
	if !ok {
		m.log.Info("password change: wrong current password", "customer_id", customerID, "ip", ip)
		return validation("currentPassword", "wrong password")
	}
	if err := m.lim.passwordSucceeded(ctx, att); err != nil {
		m.log.Warn("password fail count reset", "err", err.Error())
	}
	return nil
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
