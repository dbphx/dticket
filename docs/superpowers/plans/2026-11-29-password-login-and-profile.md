# Password Login and One-Time Profile Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A buyer signs in with a username + password or with a phone OTP, and fills in their personal details once (at sign-up, or once after the first sign-in of an older account); the checkout and every later page reuse them.

**Architecture:** `identity` gains a password credential on `customer` (username, argon2id hash) and a login route next to the OTP routes; sessions record `auth_method = 'password'`. Sign-up stays phone-verified (OTP), then one "Thông tin tài khoản" form stores username, password and profile in one call. `GET /v1/me` says whether the profile is complete; the web asks for it once and the checkout reads it instead of asking again.

**Tech Stack:** Go (chi, pgx, golang.org/x/crypto/argon2 — already a dependency), Redis limiter (`identity/ratelimit.go`), TS apps/web.

**Spec:** `docs/superpowers/specs/dticket/04-frontend-apps.md` §1 (buyer web), §4 (identity: §4.2 sessions, §4.3 OTP, §4.6 tables), §7 (identity API). Amended in Task 5.

## Global Constraints

- Username: 3–30 chars, `^[a-z][a-z0-9._]{2,29}$` after lower-casing, unique (citext), not changeable once set. Password: 8–72 chars, at least one letter and one digit, not equal to the username/phone; stored as argon2id (m=19 MiB, t=2, p=1, 16-byte salt, 32-byte key) in PHC string format `$argon2id$v=19$m=19456,t=2,p=1$<salt>$<hash>`; never logged, never returned.
- `POST /v1/auth/password/login {username, password}` → same answer and refresh cookie as OTP verify; any wrong username/password/locked account → `401 INVALID_CREDENTIALS` (one message, same timing: unknown usernames verify against a dummy hash). Limits: 5 failures / 15 min per username and 20 / 15 min per IP → `429 RATE_LIMITED` with `retryAfter`. Same-site JSON (`sameSiteJSON`) like the other cookie-bearing POSTs.
- Phone OTP login stays as today (e-mail OTP still accepted for older accounts). Sign-up = phone OTP, then the profile form.
- Profile ("thông tin cá nhân"): fullName (required, existing rules), email (optional, ASCII printable rule of `orders.NormalizeBuyerEmail`, unverified), dateOfBirth (optional, age 13–120), gender (optional: male/female/other/undisclosed). Complete = fullName + username + password set. `profile_completed_at` set once when it first becomes complete.
- `PUT /v1/me/account {username, password, fullName, email?, dateOfBirth?, gender?}` — one-time completion (409 ACCOUNT_ALREADY_SET if username already set; 409 USERNAME_TAKEN). `PATCH /v1/me` edits fullName/email/dateOfBirth/gender later. `PUT /v1/me/password {currentPassword?, newPassword}` — currentPassword required unless the session was created by OTP in the last 15 min ("Quên mật khẩu" = sign in by phone, then set a new one); revokes the customer's other sessions.
- Copy is Vietnamese first, English in i18n. No third-party services.

## Review Focus

1. Credential stuffing / enumeration: wrong user vs wrong password indistinguishable (code, message, timing); limiter keys on the normalized username; a locked/deleted customer cannot log in by password. (Task 1 tests.)
2. A buyer who signed up before this change (OTP only, no username) is asked once, after sign-in, and is never blocked from paying an order already in progress. (Task 3/4 tests.)
3. Concurrent `PUT /v1/me/account` from two tabs / the same username by two buyers → one wins, the other 409, no half-written account. (Task 2 test.)
4. Password change / reset revokes other sessions but keeps the current one; a refresh token from a revoked session is refused. (Task 2 test.)
5. Checkout with a complete profile asks nothing personal: e-mail prefilled from the profile, buyer card from the profile; an e-mail typed at checkout when the profile has none is saved to the profile. (Task 4 tests.)

---

### Task 1: Password credential and login
Files: migration `backend/migrations/00015_password_login.sql` (customer.username citext UNIQUE, password_hash text, password_set_at, profile_completed_at; session.auth_method CHECK adds 'password'), `backend/internal/identity/password.go` (hash/verify argon2id PHC, dummy hash, policy), `handler.go` (route), `ratelimit.go` (keys), session issuance with auth_method. Tests: unit (PHC round trip, policy, constant dummy path), int (login ok → cookie + token; wrong password / unknown user / locked → identical 401; limiter 429 per username and per IP; session auth_method). Commit `GO-API-64`.

### Task 2: Account completion, profile edits, password change
Files: `backend/internal/identity/profile.go` (GET /v1/me adds username, hasPassword, email, dateOfBirth, gender, profileComplete; PATCH extended; PUT /v1/me/account; PUT /v1/me/password with session revocation). Tests: int (complete once, ACCOUNT_ALREADY_SET, USERNAME_TAKEN incl. case variants and a concurrent race, validation 400s, password change with/without current per the 15-min OTP rule, other sessions revoked, current kept). Commit `GO-API-65`.

### Task 3: Web sign-in, sign-up and account page
Files: `apps/web/login.html` + `src/login.ts` (tabs "Tên đăng nhập" / "Số điện thoại"; sign-up: phone → code → "Thông tin tài khoản" form), `src/account.ts` + `account.html` (edit profile, change password), `src/shell.ts` (nav link "Tài khoản"; after sign-in an incomplete profile goes to `/account?setup=1&next=…` once — never mid-checkout when an order is pending, see Review Focus 2), `i18n.ts`, vite/nginx routes for `/account`. Tests: web unit (tabs, validation, error mapping INVALID_CREDENTIALS/RATE_LIMITED countdown, setup redirect rules), e2e web (sign up → form → signed in; sign out → sign in by username/password; sign in by phone). Commit `GO-API-66`.

### Task 4: Checkout reuses the profile
Files: `apps/web/src/checkout.ts` (buyer card from /v1/me incl. username/email; "Email nhận vé" prefilled from the profile; if the profile has no e-mail, the typed one is saved with PATCH /v1/me after a successful pay request — best effort), tests: web unit + `pnpm e2e:checkout`. Commit `GO-API-67`.

### Task 5: Docs
Spec 04 §1/§4/§7 amendments, `docs/system/*` (data-model, modules, flows, operations). Commit `GO-API-68`.
