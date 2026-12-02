package checkin

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/dticket/backend/internal/tickets"
)

const (
	// EnrollCodeLen is the length of an enroll code (Crockford base32, 40 bits; one use, EnrollCodeTTL).
	EnrollCodeLen = 8
	// EnrollCodeTTL is how long an enroll code can be used.
	EnrollCodeTTL = 15 * time.Minute
	maxLabel      = 40
	maxReason     = 200
	maxAppVersion = 40
	maxUserAgent  = 300
)

// newEnrollCode returns EnrollCodeLen chars of tickets.Alphabet from crypto/rand.
func newEnrollCode() (string, error) {
	var b [EnrollCodeLen]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	for i := range b {
		b[i] = tickets.Alphabet[b[i]&31]
	}
	return string(b[:]), nil
}

// normalizeEnrollCode reads a typed code the Crockford way: case-insensitive, spaces and hyphens ignored,
// O → 0, I / L → 1. ok is false unless it is then EnrollCodeLen chars of tickets.Alphabet.
func normalizeEnrollCode(s string) (string, bool) {
	var b strings.Builder
	for _, c := range strings.ToUpper(s) {
		switch c {
		case ' ', '-':
			continue
		case 'O':
			c = '0'
		case 'I', 'L':
			c = '1'
		}
		if !strings.ContainsRune(tickets.Alphabet, c) {
			return "", false
		}
		b.WriteRune(c)
	}
	if b.Len() != EnrollCodeLen {
		return "", false
	}
	return b.String(), true
}

// newDeviceToken returns 32 random bytes, base64url (unpadded).
func newDeviceToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// DeviceView is a device as staff see it (never its code, token or key). Status is effective: an ACTIVE
// device past expires_at, or a PENDING one past its code's expiry, reads EXPIRED.
type DeviceView struct {
	ID               string     `json:"id"`
	Label            string     `json:"label"`
	ShowID           string     `json:"showId"`
	GateID           *string    `json:"gateId"`
	GateName         *string    `json:"gateName"`
	Status           string     `json:"status"`
	EnrollExpiresAt  *time.Time `json:"enrollExpiresAt,omitempty"`
	ExpiresAt        *time.Time `json:"expiresAt"`
	EnrolledAt       *time.Time `json:"enrolledAt"`
	RevokedAt        *time.Time `json:"revokedAt"`
	RevokedReason    *string    `json:"revokedReason"`
	LastSeenAt       *time.Time `json:"lastSeenAt"`
	AppVersion       *string    `json:"appVersion"`
	BatteryLevel     *int16     `json:"batteryLevel"`
	PendingScanCount *int32     `json:"pendingScanCount"`
	CreatedAt        time.Time  `json:"createdAt"`
}

const selectDevice = `SELECT d.id::text, d.label, d.show_id::text, d.gate_id::text, g.name,
       CASE WHEN d.status = 'ACTIVE' AND d.expires_at <= now() THEN 'EXPIRED'
            WHEN d.status = 'PENDING' AND d.enroll_expires_at <= now() THEN 'EXPIRED'
            ELSE d.status END,
       CASE WHEN d.status = 'PENDING' THEN d.enroll_expires_at END,
       d.expires_at, d.enrolled_at, d.revoked_at, d.revoked_reason, d.last_seen_at, d.app_version, d.battery_level,
       d.pending_scan_count, d.created_at
  FROM checkin_device d LEFT JOIN checkin_gate g ON g.id = d.gate_id`

func scanDevice(row pgx.Row) (DeviceView, error) {
	var v DeviceView
	err := row.Scan(&v.ID, &v.Label, &v.ShowID, &v.GateID, &v.GateName, &v.Status, &v.EnrollExpiresAt, &v.ExpiresAt, &v.EnrolledAt,
		&v.RevokedAt, &v.RevokedReason, &v.LastSeenAt, &v.AppVersion, &v.BatteryLevel, &v.PendingScanCount, &v.CreatedAt)
	v.EnrollExpiresAt, v.ExpiresAt, v.EnrolledAt = utc(v.EnrollExpiresAt), utc(v.ExpiresAt), utc(v.EnrolledAt)
	v.RevokedAt, v.LastSeenAt, v.CreatedAt = utc(v.RevokedAt), utc(v.LastSeenAt), v.CreatedAt.UTC()
	return v, err
}

func (m *Module) device(ctx context.Context, q pgx.Row) (DeviceView, error) {
	v, err := scanDevice(q)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, errNotFound
	}
	return v, err
}

func (m *Module) listDevices(ctx context.Context, show uuid.UUID) ([]DeviceView, error) {
	rows, err := m.pool.Query(ctx, selectDevice+` WHERE d.show_id = $1 ORDER BY d.created_at, d.id`, show)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (DeviceView, error) { return scanDevice(r) })
	if out == nil {
		out = []DeviceView{}
	}
	return out, err
}

func checkLabel(s string) (string, bool) {
	s = strings.TrimSpace(s)
	return s, s != "" && utf8.RuneCountInString(s) <= maxLabel
}

// lockGateOf holds gate FOR SHARE (deleteGate waits) and checks it is a gate of show.
func lockGateOf(ctx context.Context, tx pgx.Tx, gate, show uuid.UUID) error {
	var ok bool
	err := tx.QueryRow(ctx, `SELECT true FROM checkin_gate WHERE id = $1 AND show_id = $2 FOR SHARE`, gate, show).Scan(&ok)
	if errors.Is(err, pgx.ErrNoRows) {
		return invalid(map[string]any{"gateId": "not a gate of this show"})
	}
	return err
}

type createdDevice struct {
	DeviceID   string    `json:"deviceId"`
	EnrollCode string    `json:"enrollCode"`
	ExpiresAt  time.Time `json:"expiresAt"`
}

// createDevice registers a PENDING device on gate with a fresh enroll code (returned once, stored hashed).
func (m *Module) createDevice(r *http.Request, staff, show uuid.UUID, label, gateID string) (createdDevice, error) {
	label, ok := checkLabel(label)
	issues := map[string]any{}
	if !ok {
		issues["label"] = "1 to 40 characters"
	}
	gate, err := uuid.Parse(gateID)
	if err != nil {
		issues["gateId"] = "must be a uuid"
	}
	if len(issues) > 0 {
		return createdDevice{}, invalid(issues)
	}
	id := uuid.Must(uuid.NewV7())
	for attempt := 0; ; attempt++ {
		code, err := newEnrollCode()
		if err != nil {
			return createdDevice{}, err
		}
		var exp time.Time
		err = pgx.BeginFunc(r.Context(), m.pool, func(tx pgx.Tx) error {
			if err := lockGateOf(r.Context(), tx, gate, show); err != nil {
				return err
			}
			if err := tx.QueryRow(r.Context(), `INSERT INTO checkin_device (id, label, show_id, gate_id, status, enroll_code_hash,
			    enroll_expires_at, created_by)
			  VALUES ($1, $2, $3, $4, 'PENDING', $5, now() + make_interval(secs => $6), $7) RETURNING enroll_expires_at`,
				id, label, show, gate, HashSecret(code), EnrollCodeTTL.Seconds(), staff).Scan(&exp); err != nil {
				return err
			}
			return audit(r, tx, staff, "checkin.device.create", "checkin_device:"+id.String(),
				map[string]any{"showId": show.String(), "gateId": gate.String(), "label": label})
		})
		if isUnique(err, "checkin_device_enroll_code") && attempt < 3 { // 40 bits: a live duplicate is all but impossible
			continue
		}
		if err != nil {
			return createdDevice{}, err
		}
		return createdDevice{DeviceID: id.String(), EnrollCode: code, ExpiresAt: exp.UTC()}, nil
	}
}

var errDeviceClosed = &apiErr{http.StatusConflict, "DEVICE_NOT_ACTIVE", "This device is revoked or expired.", nil}

// updateDevice moves a PENDING / ACTIVE device to another gate of its show and / or renames it.
func (m *Module) updateDevice(r *http.Request, staff, id uuid.UUID, label, gateID *string) (DeviceView, error) {
	issues := map[string]any{}
	var gate uuid.UUID
	if label != nil {
		l, ok := checkLabel(*label)
		if !ok {
			issues["label"] = "1 to 40 characters"
		}
		label = &l
	}
	if gateID != nil {
		var err error
		if gate, err = uuid.Parse(*gateID); err != nil {
			issues["gateId"] = "must be a uuid"
		}
	}
	if len(issues) > 0 {
		return DeviceView{}, invalid(issues)
	}
	var v DeviceView
	err := pgx.BeginFunc(r.Context(), m.pool, func(tx pgx.Tx) error {
		var show uuid.UUID
		var status string
		var live bool
		err := tx.QueryRow(r.Context(), `SELECT show_id, status,
		    (status = 'ACTIVE' AND expires_at > now()) OR (status = 'PENDING' AND enroll_expires_at > now())
		  FROM checkin_device WHERE id = $1 FOR UPDATE`, id).Scan(&show, &status, &live)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound
		}
		if err != nil {
			return err
		}
		if !live {
			return errDeviceClosed
		}
		var g *uuid.UUID
		if gateID != nil {
			if err := lockGateOf(r.Context(), tx, gate, show); err != nil {
				return err
			}
			g = &gate
		}
		if _, err := tx.Exec(r.Context(), `UPDATE checkin_device SET label = coalesce($2, label), gate_id = coalesce($3, gate_id) WHERE id = $1`,
			id, label, g); err != nil {
			return err
		}
		details := map[string]any{}
		if label != nil {
			details["label"] = *label
		}
		if g != nil {
			details["gateId"] = g.String()
		}
		if err := audit(r, tx, staff, "checkin.device.update", "checkin_device:"+id.String(), details); err != nil {
			return err
		}
		v, err = m.device(r.Context(), tx.QueryRow(r.Context(), selectDevice+` WHERE d.id = $1`, id))
		return err
	})
	return v, err
}

// revokeDevice revokes a device (any status; a REVOKED one is answered as is): its token and its enroll code
// stop working at once.
func (m *Module) revokeDevice(r *http.Request, staff, id uuid.UUID, reason string) (DeviceView, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" || utf8.RuneCountInString(reason) > maxReason {
		return DeviceView{}, invalid(map[string]any{"reason": "1 to 200 characters"})
	}
	var v DeviceView
	err := pgx.BeginFunc(r.Context(), m.pool, func(tx pgx.Tx) error {
		var status string
		err := tx.QueryRow(r.Context(), `SELECT status FROM checkin_device WHERE id = $1 FOR UPDATE`, id).Scan(&status)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound
		}
		if err != nil {
			return err
		}
		if status != "REVOKED" {
			if _, err := tx.Exec(r.Context(), `UPDATE checkin_device SET status = 'REVOKED', revoked_by = $2, revoked_at = now(),
			    revoked_reason = $3 WHERE id = $1`, id, staff, reason); err != nil {
				return err
			}
			if err := audit(r, tx, staff, "checkin.device.revoke", "checkin_device:"+id.String(),
				map[string]any{"reason": reason, "previousStatus": status}); err != nil {
				return err
			}
		}
		v, err = m.device(r.Context(), tx.QueryRow(r.Context(), selectDevice+` WHERE d.id = $1`, id))
		return err
	})
	return v, err
}

// enrolled is the answer of POST /v1/checkin/enroll.
type enrolled struct {
	DeviceToken string            `json:"deviceToken"`
	Device      map[string]string `json:"device"`
	Show        map[string]string `json:"show"`
	Gate        enrolledGate      `json:"gate"`
	ServerTime  time.Time         `json:"serverTime"`
}

type enrolledGate struct {
	ID                   string   `json:"id"`
	Name                 string   `json:"name"`
	AllowedTicketTypeIDs []string `json:"allowedTicketTypeIds"`
	AllowedZoneCodes     []string `json:"allowedZoneCodes"`
}

var errEnrollCode = &apiErr{http.StatusConflict, "ENROLL_CODE_INVALID", "This enroll code is unknown, used or expired.", nil}

// ExpiryAfterShow / ExpiryWithoutShow: a device's expires_at is the show's start (show_schedule, else the
// latest among its tickets' order snapshots) + ExpiryAfterShow, never before enroll time + ExpiryWithoutShow.
const (
	ExpiryAfterShow   = 18 * time.Hour
	ExpiryWithoutShow = 24 * time.Hour
)

// enroll spends a PENDING device's code once (the conditional UPDATE: of two concurrent enrolls with the same
// code one wins, the other matches no row), activating it with a new token and the device's public key.
func (m *Module) enroll(r *http.Request, code string, key json.RawMessage, appVersion string) (enrolled, error) {
	pub, err := ParsePublicKey(key)
	if err != nil {
		return enrolled{}, invalid(map[string]any{"publicKey": err.Error()})
	}
	appVersion = strings.TrimSpace(appVersion)
	if utf8.RuneCountInString(appVersion) > maxAppVersion {
		return enrolled{}, invalid(map[string]any{"appVersion": "at most 40 characters"})
	}
	code, ok := normalizeEnrollCode(code)
	if !ok {
		return enrolled{}, errEnrollCode
	}
	token, err := newDeviceToken()
	if err != nil {
		return enrolled{}, err
	}
	pt, err := pub.Bytes() // 0x04‖x‖y
	if err != nil {
		return enrolled{}, invalid(map[string]any{"publicKey": "not a P-256 public key"})
	}
	x, y := pt[1:33], pt[33:]
	stored, _ := json.Marshal(map[string]string{"kty": "EC", "crv": "P-256", "x": base64.RawURLEncoding.EncodeToString(x),
		"y": base64.RawURLEncoding.EncodeToString(y)})
	ua := r.UserAgent()
	if len(ua) > maxUserAgent {
		ua = strings.ToValidUTF8(ua[:maxUserAgent], "")
	}
	out := enrolled{DeviceToken: token}
	err = pgx.BeginFunc(r.Context(), m.pool, func(tx pgx.Tx) error {
		var id, label, show string
		var gate *string
		var createdBy uuid.UUID
		// the device's show, then its expiry from the show's start (deviceExpiry)
		var showID uuid.UUID
		err := tx.QueryRow(r.Context(), `SELECT show_id FROM checkin_device
		  WHERE enroll_code_hash = $1 AND status = 'PENDING' AND enroll_expires_at > now() AND gate_id IS NOT NULL`, HashSecret(code)).Scan(&showID)
		if errors.Is(err, pgx.ErrNoRows) {
			return errEnrollCode
		}
		if err != nil {
			return err
		}
		expires, err := deviceExpiry(r.Context(), tx, showID)
		if err != nil {
			return err
		}
		err = tx.QueryRow(r.Context(), `UPDATE checkin_device d SET status = 'ACTIVE', token_hash = $2, device_public_key = $3,
		    enrolled_at = now(), enrolled_by = d.created_by, app_version = nullif($4, ''), user_agent = nullif($5, ''), last_seen_at = now(),
		    expires_at = $6
		  WHERE enroll_code_hash = $1 AND status = 'PENDING' AND enroll_expires_at > now() AND gate_id IS NOT NULL
		  RETURNING id::text, label, show_id::text, gate_id::text, created_by`,
			HashSecret(code), HashSecret(token), stored, appVersion, ua, expires).
			Scan(&id, &label, &show, &gate, &createdBy)
		if errors.Is(err, pgx.ErrNoRows) {
			return errEnrollCode
		}
		if err != nil {
			return err
		}
		g, err := scanGate(tx.QueryRow(r.Context(), selectGate+` WHERE id = $1`, *gate))
		if err != nil {
			return err
		}
		out.Device = map[string]string{"id": id, "label": label}
		out.Show = map[string]string{"id": show}
		out.Gate = enrolledGate{ID: g.ID, Name: g.Name, AllowedTicketTypeIDs: g.AllowedTicketTypeIDs, AllowedZoneCodes: g.AllowedZoneCodes}
		return audit(r, tx, createdBy, "checkin.device.enroll", "checkin_device:"+id,
			map[string]any{"appVersion": appVersion, "userAgent": ua})
	})
	if err != nil {
		return enrolled{}, err
	}
	out.ServerTime = time.Now().UTC()
	return out, nil
}

// deviceExpiry is a device's expires_at: max(show start + ExpiryAfterShow, now + ExpiryWithoutShow). The show
// start is ticketing's show_schedule (fed by catalog.event.state, so a postponed show counts at its new time),
// else the latest showStartsAt among show's tickets' order snapshots; values that are not RFC 3339 are skipped,
// so one malformed snapshot never fails an enroll. The floor keeps a device enrolled for a show whose start is
// long past (a late audit, a reschedule ticketing has not seen yet) from being born expired.
func deviceExpiry(ctx context.Context, tx pgx.Tx, show uuid.UUID) (time.Time, error) {
	floor := time.Now().Add(ExpiryWithoutShow)
	latest, ok, err := tickets.ScheduledStart(ctx, tx, show)
	if err != nil {
		return time.Time{}, err
	}
	if !ok {
		rows, err := tx.Query(ctx, `SELECT DISTINCT p.payload->>'showStartsAt' FROM ticket t JOIN order_snapshot p ON p.order_id = t.order_id
		  WHERE t.show_id = $1 AND p.payload ? 'showStartsAt'`, show)
		if err != nil {
			return time.Time{}, err
		}
		vals, err := pgx.CollectRows(rows, pgx.RowTo[*string])
		if err != nil {
			return time.Time{}, err
		}
		for _, v := range vals {
			if t := tickets.ParseShowStart(v); t != nil && t.After(latest) {
				latest = *t
			}
		}
	}
	if latest.IsZero() || latest.Add(ExpiryAfterShow).Before(floor) {
		return floor, nil
	}
	return latest.Add(ExpiryAfterShow), nil
}
