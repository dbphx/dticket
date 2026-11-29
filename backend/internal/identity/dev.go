package identity

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"

	"github.com/dticket/backend/internal/api"
)

// mountDev registers the IDENTITY_DEV=1 routes. They mint tokens without authentication: never on in
// production (config refuses IDENTITY_DEV outside APP_ENV=development|test).
func (m *Module) mountDev(r chi.Router) {
	r.Post("/dev/token", m.devToken)
	r.Get("/dev/otp/last", m.devOtpLast)
	r.Get("/dev/login", m.devLogin)
	r.Post("/dev/customers/{id}/status", m.devCustomerStatus)
}

// devCustomerStatus is POST /dev/customers/{id}/status (dev only): body {status: locked | active |
// deletion_pending} → {customerId, status}. The e2e and tools' way to lock or unlock a customer instead of an
// UPDATE on identity's table: it runs the real block / unblock (sessions revoked, the blocklist marker, one
// identity.customer.state event, audited with the system actor), so commerce's projection learns it too.
// Unknown or deleted customer: 404.
func (m *Module) devCustomerStatus(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&in); err != nil {
		api.RenderError(w, http.StatusBadRequest, "VALIDATION_FAILED", "Invalid JSON body.", nil)
		return
	}
	a := &Admin{Pool: m.pool, Log: m.log}
	if m.rdb != nil {
		a.Redis = m.rdb
	}
	st, err := a.SetStatus(r.Context(), chi.URLParam(r, "id"), in.Status)
	switch {
	case errors.Is(err, ErrCustomerNotFound):
		api.RenderError(w, http.StatusNotFound, "NOT_FOUND", "No such customer.", nil)
	case errors.Is(err, ErrInvalidStatus):
		api.RenderError(w, http.StatusBadRequest, "VALIDATION_FAILED", "status must be locked, active or deletion_pending.", nil)
	case err != nil:
		m.fail(w, r, err)
	default:
		writeJSON(w, http.StatusOK, map[string]string{"customerId": strings.ToLower(chi.URLParam(r, "id")), "status": st})
	}
}

// devToken is POST /dev/token (dev only): body {customerId?, phoneVerified?, blocked?,
// accountCreatedAt?} → {accessToken, customerId}. A uuid customerId gets a customer row when it has none
// (devUpsertCustomer), so dev / test buyers can order; no session row is written (sid is random).
func (m *Module) devToken(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		api.RenderError(w, http.StatusBadRequest, "VALIDATION_FAILED", "Invalid body.", nil)
		return
	}
	var b map[string]any
	if len(strings.TrimSpace(string(raw))) > 0 {
		if err := json.Unmarshal(raw, &b); err != nil {
			api.RenderError(w, http.StatusBadRequest, "VALIDATION_FAILED", "Invalid JSON body.", nil)
			return
		}
	}
	customerID, _ := b["customerId"].(string)
	if customerID == "" {
		id, err := uuid.NewV7()
		if err != nil {
			m.fail(w, r, err)
			return
		}
		customerID = id.String()
	}
	c := AccessClaims{Sub: customerID, PhoneVerified: true}
	if v, ok := b["phoneVerified"].(bool); ok {
		c.PhoneVerified = v
	}
	if v, ok := b["blocked"].(bool); ok {
		c.Blocked = v
	}
	if v, ok := b["accountCreatedAt"].(float64); ok && !math.IsInf(v, 0) && !math.IsNaN(v) {
		at := int64(math.Floor(v))
		c.AccountCreatedAt = &at
	}
	sid, err := uuid.NewV7()
	if err != nil {
		m.fail(w, r, err)
		return
	}
	c.Sid = sid.String()
	cv, err := m.devUpsertCustomer(r, customerID, c.PhoneVerified)
	if err != nil {
		m.fail(w, r, err)
		return
	}
	c.CustomerVersion = cv
	tok, err := m.signer.Mint(c, m.now(), AccessTokenTTL)
	if err != nil {
		m.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"accessToken": tok, "customerId": customerID})
}

// DevPhone is the synthetic phone of a dev customer: +849 and 8 digits derived from the id (unique enough
// for dev / test data; NormalizeDestination's +84 form).
func DevPhone(customerID string) string {
	sum := sha256.Sum256([]byte(customerID))
	return fmt.Sprintf("+849%08d", binary.BigEndian.Uint64(sum[:8])%100_000_000)
}

// devUpsertCustomer inserts the customer row of a dev token when it does not exist yet (ON CONFLICT (id)
// DO NOTHING: an existing customer is never changed): phone DevPhone(id), verified now() only when the
// token says phoneVerified. Orders read phone_verified_at from this row. A new row emits its first
// identity.customer.state (version 1) in the same transaction. It returns the customer's state version (the
// token's cv claim). A non-uuid id (or no database, unit tests) writes nothing and returns 0.
func (m *Module) devUpsertCustomer(r *http.Request, customerID string, phoneVerified bool) (int64, error) {
	if m.pool == nil {
		return 0, nil
	}
	if _, err := uuid.Parse(customerID); err != nil {
		return 0, nil
	}
	var version int64
	err := pgx.BeginFunc(r.Context(), m.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(r.Context(), `INSERT INTO customer (id, phone, phone_verified_at, full_name, state_version)
      VALUES ($1, $2, CASE WHEN $3::bool THEN now() END, 'Dev buyer', 0)
      ON CONFLICT (id) DO NOTHING`, customerID, DevPhone(customerID), phoneVerified)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 1 {
			version, err = EmitState(r.Context(), tx, customerID)
			return err
		}
		return tx.QueryRow(r.Context(), `SELECT state_version FROM customer WHERE id = $1`, customerID).Scan(&version)
	})
	return version, err
}

// devOtpLast answers the last code issued to ?destination= (tests): {challengeId, code, expiresAt}.
func (m *Module) devOtpLast(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("destination")
	ch := ChannelSMS
	if strings.Contains(q, "@") {
		ch = ChannelEmail
	}
	dest, err := NormalizeDestination(ch, q)
	if err != nil {
		m.fail(w, r, validation("destination", err.Error()))
		return
	}
	raw, err := m.rdb.Get(r.Context(), m.devLastKey(dest)).Bytes()
	if errors.Is(err, redis.Nil) {
		api.RenderError(w, http.StatusNotFound, "NOT_FOUND", "No code issued for this destination.", nil)
		return
	}
	if err != nil {
		m.fail(w, r, redisDown(err))
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(raw)
}

// devLogin is a dev-only login page (Task 12 ruling 1), kept beside the web app's /login:
// it mints a token through /dev/token and goes back to `return` with #token=<accessToken>. `return`
// must be an http(s) URL on localhost / 127.0.0.1 (checked here, 400 otherwise, and again by the page
// script); it is read client-side and never echoed into the HTML.
func (m *Module) devLogin(w http.ResponseWriter, r *http.Request) {
	if !IsLocalReturn(r.URL.Query().Get("return")) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, "return must be an http(s) URL on localhost or 127.0.0.1")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, devLoginHTML)
}

// IsLocalReturn: /dev/login only returns tokens to the local machine.
func IsLocalReturn(raw string) bool {
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	h := u.Hostname()
	return h == "localhost" || h == "127.0.0.1"
}

const devLoginHTML = `<!doctype html>
<html lang="vi">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex">
<title>Đăng nhập (giả lập) — DTicket</title>
<style>
  body { font: 16px/1.5 system-ui, sans-serif; max-width: 28rem; margin: 3rem auto; padding: 0 1rem; color: #1a1a1a; }
  label { display: block; margin: .75rem 0 .25rem; }
  input[type=text] { width: 100%; padding: .5rem; font: inherit; box-sizing: border-box; }
  button { margin-top: 1rem; padding: .6rem 1.2rem; font: inherit; }
  :focus-visible { outline: 3px solid #0b5fff; outline-offset: 2px; }
  .err { color: #b00020; }
</style>
</head>
<body>
<h1>Đăng nhập (giả lập)</h1>
<p>Chỉ dùng khi phát triển: cấp access token từ identity (IDENTITY_DEV) của api.</p>
<form id="f">
  <label for="customerId">customerId (UUID, để trống để tạo mới)</label>
  <input type="text" id="customerId" name="customerId" autocomplete="off">
  <label><input type="checkbox" id="phoneVerified" name="phoneVerified" checked> Đã xác minh số điện thoại (phoneVerified)</label>
  <label for="accountCreatedAt">accountCreatedAt (giây từ epoch, tuỳ chọn)</label>
  <input type="text" id="accountCreatedAt" name="accountCreatedAt" inputmode="numeric" autocomplete="off">
  <button type="submit" id="submit">Đăng nhập</button>
  <p id="err" class="err" role="alert"></p>
</form>
<script>
(function () {
  var ret = new URLSearchParams(location.search).get('return') || '';
  var target = null;
  try { var u = new URL(ret); if ((u.protocol === 'http:' || u.protocol === 'https:') && (u.hostname === 'localhost' || u.hostname === '127.0.0.1')) target = u; } catch (e) {}
  var err = document.getElementById('err');
  if (!target) err.textContent = 'Thiếu hoặc sai tham số return (phải là URL http/https trên localhost hoặc 127.0.0.1).';
  document.getElementById('f').addEventListener('submit', function (ev) {
    ev.preventDefault();
    if (!target) return;
    var body = { phoneVerified: document.getElementById('phoneVerified').checked };
    var cid = document.getElementById('customerId').value.trim();
    if (cid) body.customerId = cid;
    var at = document.getElementById('accountCreatedAt').value.trim();
    if (at) body.accountCreatedAt = Number(at);
    fetch('/dev/token', { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify(body) })
      .then(function (r) { if (!r.ok) throw new Error('HTTP ' + r.status); return r.json(); })
      .then(function (j) { target.hash = ''; location.assign(target.toString() + '#token=' + encodeURIComponent(j.accessToken)); })
      .catch(function (e) { err.textContent = 'Không lấy được token: ' + e.message; });
  });
})();
</script>
</body>
</html>
`
