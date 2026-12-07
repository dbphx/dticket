//go:build int

package checkin_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/checkin"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/internal/tickets"
	tickethttp "github.com/dticket/backend/internal/tickets/http"
	"github.com/dticket/backend/internal/wr/adapters"
)

var bg = context.Background()

type env struct {
	pool  *pgxpool.Pool
	base  string // the owner's URL (DDL a test needs; pool is svc_ticketing)
	h     http.Handler
	c     *tickets.Consumer
	svc   *tickets.Service
	staff string
	seqNo int64
}

func start(t *testing.T) *env {
	t.Helper()
	base := testkit.StartPG(t)
	pool, err := platform.NewPGPool(bg, testkit.ServiceURL(t, base, tickets.Schema), 5, 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	auth := api.NewBuyerAuth(api.BuyerAuthOptions{})
	svc := tickets.NewService(pool, nil)
	svc.Signer = testkit.TicketSigner(t)
	require.NoError(t, tickets.SyncSigningKeys(bg, pool, svc.Signer, true, nil))
	return &env{pool: pool, h: tickethttp.NewRouter(pool, auth, adapters.MockStaffAuth{}, nil), c: tickets.NewConsumer(pool, nil),
		svc: svc, staff: uuid.NewString(), base: base}
}

// buy issues the tickets of a one-item paid order of show starting at startsAt.
func (e *env) buy(t *testing.T, showID string, startsAt time.Time) {
	t.Helper()
	e.buyItems(t, showID, startsAt, &eventsv1.OrderSnapshotItem{OrderItemId: uuid.NewString(), TicketTypeId: uuid.NewString(),
		TicketTypeName: "Vé thường", ZoneCode: "GA", UnitPrice: 375000, TicketTypeNo: 1})
}

// buyItems issues the tickets of a paid order of show with items; returns the order id.
func (e *env) buyItems(t *testing.T, showID string, startsAt time.Time, items ...*eventsv1.OrderSnapshotItem) string {
	t.Helper()
	var total int64
	for _, it := range items {
		total += it.UnitPrice
	}
	s := &eventsv1.OrderSnapshot{OrderId: uuid.NewString(), OrderCode: "DT26120001", CustomerId: uuid.NewString(), EventId: uuid.NewString(),
		ShowId: showID, BuyerEmail: "buyer@example.com", EventTitle: "Đêm nhạc", ShowName: "Suất 1", VenueName: "Nhà hát",
		ShowStartsAt: timestamppb.New(startsAt), Total: total, Items: items}
	b, err := protojson.Marshal(&eventsv1.OrderPaid{OrderId: s.OrderId, CustomerId: s.CustomerId, ShowId: showID, EventId: s.EventId,
		Total: s.Total, PaidAttemptId: uuid.NewString(), Snapshot: s})
	require.NoError(t, err)
	e.seqNo++
	h := map[string]string{kafkax.HeaderEventID: uuid.Must(uuid.NewV7()).String(), kafkax.HeaderEventType: "order.paid",
		"dt-seq": strconv.FormatInt(e.seqNo, 10), "dt-seq-src": "public"}
	require.NoError(t, e.c.Handle(bg, kafkax.Record{Topic: tickets.TopicOrder, Key: s.OrderId, Value: b, Headers: h}))
	require.NoError(t, e.svc.HandleIssue(bg, json.RawMessage(`{"orderId":"`+s.OrderId+`"}`)))
	return s.OrderId
}

type resp struct {
	code int
	body map[string]any
	raw  string
	hdr  http.Header
}

func (r resp) errCode() string {
	e, _ := r.body["error"].(map[string]any)
	s, _ := e["code"].(string)
	return s
}

func (e *env) do(t *testing.T, method, path string, body any, hdr http.Header) resp {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		require.NoError(t, err)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rd)
	for k, v := range hdr {
		req.Header[k] = v
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	out := resp{code: rec.Code, raw: rec.Body.String(), hdr: rec.Header()}
	_ = json.Unmarshal(rec.Body.Bytes(), &out.body)
	return out
}

func (e *env) staffDo(t *testing.T, method, path string, body any) resp {
	t.Helper()
	return e.do(t, method, path, body, http.Header{"X-Dev-Staff": {e.staff}})
}

func (e *env) gate(t *testing.T, show, name string) string {
	t.Helper()
	r := e.staffDo(t, http.MethodPost, "/v1/admin/shows/"+show+"/checkin/gates", map[string]any{"name": name})
	require.Equal(t, http.StatusCreated, r.code, r.raw)
	return r.body["id"].(string)
}

func (e *env) newDevice(t *testing.T, show, gate, label string) (id, code string) {
	t.Helper()
	r := e.staffDo(t, http.MethodPost, "/v1/admin/shows/"+show+"/checkin/devices", map[string]any{"label": label, "gateId": gate})
	require.Equal(t, http.StatusCreated, r.code, r.raw)
	return r.body["deviceId"].(string), r.body["enrollCode"].(string)
}

type device struct {
	key   *ecdsa.PrivateKey
	jwk   map[string]string
	token string
	id    string
}

func newKey(t *testing.T) (*ecdsa.PrivateKey, map[string]string) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	x, y := make([]byte, 32), make([]byte, 32)
	k.X.FillBytes(x)
	k.Y.FillBytes(y)
	return k, map[string]string{"kty": "EC", "crv": "P-256", "x": base64.RawURLEncoding.EncodeToString(x),
		"y": base64.RawURLEncoding.EncodeToString(y)}
}

func (e *env) enroll(t *testing.T, code string) (*device, resp) {
	t.Helper()
	k, jwk := newKey(t)
	r := e.do(t, http.MethodPost, "/v1/checkin/enroll", map[string]any{"enrollCode": code, "publicKey": jwk, "appVersion": "1.0.0"},
		http.Header{"User-Agent": {"test-agent"}})
	d := &device{key: k, jwk: jwk}
	if r.code == http.StatusOK {
		d.token = r.body["deviceToken"].(string)
		d.id = r.body["device"].(map[string]any)["id"].(string)
	}
	return d, r
}

// signed is a device request signed by key (WebCrypto shape: raw r‖s, base64url) at ts.
func (e *env) signed(t *testing.T, d *device, key *ecdsa.PrivateKey, method, path string, body []byte, ts time.Time) resp {
	t.Helper()
	return e.signedH(t, d, key, method, path, body, ts, nil)
}

// signedH is signed with extra request headers (a gzip Accept-Encoding: the body is then decompressed).
func (e *env) signedH(t *testing.T, d *device, key *ecdsa.PrivateKey, method, path string, body []byte, ts time.Time, hdr http.Header) resp {
	t.Helper()
	tsStr := strconv.FormatInt(ts.UnixMilli(), 10)
	sum := sha256.Sum256(body)
	msg := method + "\n" + path + "\n" + tsStr + "\n" + hex.EncodeToString(sum[:])
	dg := sha256.Sum256([]byte(msg))
	r, s, err := ecdsa.Sign(rand.Reader, key, dg[:])
	require.NoError(t, err)
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("Authorization", "Device "+d.token)
	req.Header.Set("X-Device-Ts", tsStr)
	req.Header.Set("X-Device-Sig", base64.RawURLEncoding.EncodeToString(sig))
	for k, v := range hdr {
		req.Header[k] = v
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	raw := rec.Body.Bytes()
	if rec.Header().Get("Content-Encoding") == "gzip" {
		zr, err := gzip.NewReader(bytes.NewReader(raw))
		require.NoError(t, err)
		raw, err = io.ReadAll(zr)
		require.NoError(t, err)
	}
	out := resp{code: rec.Code, raw: string(raw), hdr: rec.Header()}
	_ = json.Unmarshal(raw, &out.body)
	return out
}

func (e *env) heartbeat(t *testing.T, d *device) resp {
	t.Helper()
	return e.signed(t, d, d.key, http.MethodPost, "/v1/checkin/heartbeat", []byte(`{"battery":81,"pendingScans":2,"appVersion":"1.0.1"}`), time.Now())
}

func TestEnrollHappyPath(t *testing.T) {
	e := start(t)
	show := uuid.NewString()
	starts := time.Now().Add(48 * time.Hour).Truncate(time.Second)
	e.buy(t, show, starts.Add(-time.Hour))
	e.buy(t, show, starts)
	gate := e.gate(t, show, "Cổng A")
	r := e.staffDo(t, http.MethodPatch, "/v1/admin/shows/"+show+"/checkin/gates/"+gate,
		map[string]any{"allowedZoneCodes": []string{"GA"}})
	require.Equal(t, http.StatusOK, r.code, r.raw)

	r = e.staffDo(t, http.MethodPost, "/v1/admin/shows/"+show+"/checkin/devices", map[string]any{"label": "A-01", "gateId": gate})
	require.Equal(t, http.StatusCreated, r.code, r.raw)
	code := r.body["enrollCode"].(string)
	require.Regexp(t, `^[0-9A-HJKMNP-TV-Z]{8}$`, code)
	exp, err := time.Parse(time.RFC3339, r.body["expiresAt"].(string))
	require.NoError(t, err)
	require.WithinDuration(t, time.Now().Add(15*time.Minute), exp, 5*time.Second)
	var stored []byte
	require.NoError(t, e.pool.QueryRow(bg, `SELECT enroll_code_hash FROM checkin_device WHERE id = $1`, r.body["deviceId"]).Scan(&stored))
	sum := sha256.Sum256([]byte(code))
	require.Equal(t, sum[:], stored, "the code is stored as its SHA-256 only")

	d, r := e.enroll(t, code[:4]+"-"+code[4:])
	require.Equal(t, http.StatusOK, r.code, r.raw)
	tok, err := base64.RawURLEncoding.DecodeString(d.token)
	require.NoError(t, err)
	require.Len(t, tok, 32)
	require.Equal(t, map[string]any{"id": d.id, "label": "A-01"}, r.body["device"])
	require.Equal(t, map[string]any{"id": show}, r.body["show"])
	g := r.body["gate"].(map[string]any)
	require.Equal(t, gate, g["id"])
	require.Equal(t, "Cổng A", g["name"])
	require.Equal(t, []any{"GA"}, g["allowedZoneCodes"])
	require.Equal(t, []any{}, g["allowedTicketTypeIds"])
	st, err := time.Parse(time.RFC3339Nano, r.body["serverTime"].(string))
	require.NoError(t, err)
	require.WithinDuration(t, time.Now(), st, 5*time.Second)

	var status, appVersion, ua string
	var expiresAt time.Time
	var tokenHash []byte
	var enrolledBy *string
	require.NoError(t, e.pool.QueryRow(bg, `SELECT status, expires_at, token_hash, app_version, user_agent, enrolled_by::text
	  FROM checkin_device WHERE id = $1`, d.id).Scan(&status, &expiresAt, &tokenHash, &appVersion, &ua, &enrolledBy))
	require.Equal(t, "ACTIVE", status)
	require.WithinDuration(t, starts.Add(18*time.Hour), expiresAt, time.Second, "latest show start + 18 h")
	ts := sha256.Sum256([]byte(d.token))
	require.Equal(t, ts[:], tokenHash)
	require.Equal(t, "1.0.0", appVersion)
	require.Equal(t, "test-agent", ua)
	require.NotNil(t, enrolledBy)
	require.Equal(t, e.staff, *enrolledBy, "enrolled_by: the staff who issued the code")

	// the device list shows it ACTIVE, never the code or token
	r = e.staffDo(t, http.MethodGet, "/v1/admin/shows/"+show+"/checkin/devices", nil)
	require.Equal(t, http.StatusOK, r.code, r.raw)
	devs := r.body["devices"].([]any)
	require.Len(t, devs, 1)
	dv := devs[0].(map[string]any)
	require.Equal(t, "ACTIVE", dv["status"])
	require.Equal(t, "A-01", dv["label"])
	require.Equal(t, gate, dv["gateId"])
	require.NotContains(t, r.raw, code)
	require.NotContains(t, r.raw, d.token)
}

func TestEnrollExpiresWithoutTicketsInADay(t *testing.T) {
	e := start(t)
	show := uuid.NewString()
	_, code := e.newDevice(t, show, e.gate(t, show, "Cổng B"), "B-01")
	d, r := e.enroll(t, code)
	require.Equal(t, http.StatusOK, r.code, r.raw)
	var exp time.Time
	require.NoError(t, e.pool.QueryRow(bg, `SELECT expires_at FROM checkin_device WHERE id = $1`, d.id).Scan(&exp))
	require.WithinDuration(t, time.Now().Add(24*time.Hour), exp, 5*time.Second)
}

func TestEnrollCodeSingleUseAndExpiry(t *testing.T) {
	e := start(t)
	show := uuid.NewString()
	gate := e.gate(t, show, "Cổng A")
	_, code := e.newDevice(t, show, gate, "A-01")
	_, r := e.enroll(t, code)
	require.Equal(t, http.StatusOK, r.code, r.raw)
	_, r = e.enroll(t, code)
	require.Equal(t, http.StatusConflict, r.code, r.raw)
	require.Equal(t, "ENROLL_CODE_INVALID", r.errCode())
	require.Equal(t, map[string]any{}, r.body["error"].(map[string]any)["details"], "details is {} (contract), never null")

	id2, code2 := e.newDevice(t, show, gate, "A-02")
	_, err := e.pool.Exec(bg, `UPDATE checkin_device SET enroll_expires_at = now() - interval '1 second' WHERE id = $1`, id2)
	require.NoError(t, err)
	_, r = e.enroll(t, code2)
	require.Equal(t, http.StatusConflict, r.code, r.raw)
	require.Equal(t, "ENROLL_CODE_INVALID", r.errCode())

	_, r = e.enroll(t, "ZZZZZZZZ")
	require.Equal(t, http.StatusConflict, r.code, "unknown code")
	_, r = e.enroll(t, "short")
	require.Equal(t, http.StatusConflict, r.code, "malformed code")

	// bad public key: 400, and the code stays usable
	_, code3 := e.newDevice(t, show, gate, "A-03")
	r = e.do(t, http.MethodPost, "/v1/checkin/enroll", map[string]any{"enrollCode": code3,
		"publicKey": map[string]string{"kty": "EC", "crv": "P-256", "x": "AA", "y": "AA"}}, nil)
	require.Equal(t, http.StatusBadRequest, r.code, r.raw)
	require.Equal(t, "VALIDATION_FAILED", r.errCode())
	_, r = e.enroll(t, code3)
	require.Equal(t, http.StatusOK, r.code, r.raw)
}

func TestSignedDeviceRequests(t *testing.T) {
	e := start(t)
	show := uuid.NewString()
	_, code := e.newDevice(t, show, e.gate(t, show, "Cổng A"), "A-01")
	d, r := e.enroll(t, code)
	require.Equal(t, http.StatusOK, r.code, r.raw)

	r = e.heartbeat(t, d)
	require.Equal(t, http.StatusOK, r.code, r.raw)
	require.Equal(t, false, r.body["deviceRevoked"])
	var battery, pending int
	var seen time.Time
	var app string
	require.NoError(t, e.pool.QueryRow(bg, `SELECT battery_level, pending_scan_count, last_seen_at, app_version FROM checkin_device WHERE id = $1`,
		d.id).Scan(&battery, &pending, &seen, &app))
	require.Equal(t, 81, battery)
	require.Equal(t, 2, pending)
	require.Equal(t, "1.0.1", app)
	require.WithinDuration(t, time.Now(), seen, 5*time.Second)

	invalid := func(r resp, what string) {
		t.Helper()
		require.Equal(t, http.StatusUnauthorized, r.code, what+": "+r.raw)
		require.Equal(t, "DEVICE_SIGNATURE_INVALID", r.errCode(), what)
	}
	// same token, no signature
	r = e.do(t, http.MethodPost, "/v1/checkin/heartbeat", map[string]any{}, http.Header{"Authorization": {"Device " + d.token}})
	invalid(r, "no signature")
	// same token, another key (a copied token)
	other, _ := newKey(t)
	invalid(e.signed(t, d, other, http.MethodPost, "/v1/checkin/heartbeat", []byte(`{}`), time.Now()), "wrong key")
	// clock skew 6 min, either way
	invalid(e.signed(t, d, d.key, http.MethodPost, "/v1/checkin/heartbeat", []byte(`{}`), time.Now().Add(-6*time.Minute)), "ts -6 min")
	invalid(e.signed(t, d, d.key, http.MethodPost, "/v1/checkin/heartbeat", []byte(`{}`), time.Now().Add(6*time.Minute)), "ts +6 min")
	// unknown token, no token
	invalid(e.signed(t, &device{token: "AAAA"}, d.key, http.MethodPost, "/v1/checkin/heartbeat", []byte(`{}`), time.Now()), "unknown token")
	invalid(e.do(t, http.MethodPost, "/v1/checkin/heartbeat", map[string]any{}, nil), "no token")

	// a body other than the one signed
	tsStr := strconv.FormatInt(time.Now().UnixMilli(), 10)
	sum := sha256.Sum256([]byte(`{}`))
	dg := sha256.Sum256([]byte("POST\n/v1/checkin/heartbeat\n" + tsStr + "\n" + hex.EncodeToString(sum[:])))
	rr, ss, err := ecdsa.Sign(rand.Reader, d.key, dg[:])
	require.NoError(t, err)
	sig := make([]byte, 64)
	rr.FillBytes(sig[:32])
	ss.FillBytes(sig[32:])
	hdr := http.Header{"Authorization": {"Device " + d.token}, "X-Device-Ts": {tsStr},
		"X-Device-Sig": {base64.RawURLEncoding.EncodeToString(sig)}}
	invalid(e.do(t, http.MethodPost, "/v1/checkin/heartbeat", map[string]any{"battery": 5}, hdr), "tampered body")
	// the exact signed request replayed: first passes, the replay is refused
	req := func() resp {
		rq := httptest.NewRequest(http.MethodPost, "/v1/checkin/heartbeat", bytes.NewReader([]byte(`{}`)))
		for k, v := range hdr {
			rq.Header[k] = v
		}
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, rq)
		out := resp{code: rec.Code, raw: rec.Body.String()}
		_ = json.Unmarshal(rec.Body.Bytes(), &out.body)
		return out
	}
	require.Equal(t, http.StatusOK, req().code)
	invalid(req(), "replay")
}

func TestRevokedAndExpiredDevices(t *testing.T) {
	e := start(t)
	show := uuid.NewString()
	gate := e.gate(t, show, "Cổng A")
	_, code := e.newDevice(t, show, gate, "A-01")
	d, r := e.enroll(t, code)
	require.Equal(t, http.StatusOK, r.code, r.raw)

	r = e.staffDo(t, http.MethodPost, "/v1/admin/checkin/devices/"+d.id+"/revoke", map[string]any{"reason": "Mất máy"})
	require.Equal(t, http.StatusOK, r.code, r.raw)
	require.Equal(t, "REVOKED", r.body["status"])
	r = e.heartbeat(t, d)
	require.Equal(t, http.StatusUnauthorized, r.code, r.raw)
	require.Equal(t, "DEVICE_REVOKED", r.errCode())
	var by, reason string
	require.NoError(t, e.pool.QueryRow(bg, `SELECT revoked_by::text, revoked_reason FROM checkin_device WHERE id = $1`, d.id).Scan(&by, &reason))
	require.Equal(t, e.staff, by)
	require.Equal(t, "Mất máy", reason)
	var audits int
	require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*) FROM audit_log WHERE target = $1 AND action = 'checkin.device.revoke'`,
		"checkin_device:"+d.id).Scan(&audits))
	require.Equal(t, 1, audits)
	// a revoked device's copied token signed by another key is still only a bad signature
	other, _ := newKey(t)
	r = e.signed(t, d, other, http.MethodPost, "/v1/checkin/heartbeat", []byte(`{}`), time.Now())
	require.Equal(t, "DEVICE_SIGNATURE_INVALID", r.errCode())

	_, code2 := e.newDevice(t, show, gate, "A-02")
	d2, r := e.enroll(t, code2)
	require.Equal(t, http.StatusOK, r.code, r.raw)
	_, err := e.pool.Exec(bg, `UPDATE checkin_device SET expires_at = now() - interval '1 second' WHERE id = $1`, d2.id)
	require.NoError(t, err)
	r = e.heartbeat(t, d2)
	require.Equal(t, http.StatusUnauthorized, r.code, r.raw)
	require.Equal(t, "DEVICE_REVOKED", r.errCode())
	r = e.staffDo(t, http.MethodGet, "/v1/admin/shows/"+show+"/checkin/devices", nil)
	byLabel := map[string]string{}
	for _, x := range r.body["devices"].([]any) {
		m := x.(map[string]any)
		byLabel[m["label"].(string)] = m["status"].(string)
	}
	require.Equal(t, map[string]string{"A-01": "REVOKED", "A-02": "EXPIRED"}, byLabel)

	// a revoked device's enroll code is dead too
	id3, code3 := e.newDevice(t, show, gate, "A-03")
	r = e.staffDo(t, http.MethodPost, "/v1/admin/checkin/devices/"+id3+"/revoke", map[string]any{"reason": "Nhầm"})
	require.Equal(t, http.StatusOK, r.code, r.raw)
	_, r = e.enroll(t, code3)
	require.Equal(t, "ENROLL_CODE_INVALID", r.errCode())
}

func TestGateCRUD(t *testing.T) {
	e := start(t)
	show := uuid.NewString()
	base := "/v1/admin/shows/" + show + "/checkin/gates"
	tt := uuid.NewString()
	r := e.staffDo(t, http.MethodPost, base, map[string]any{"name": "Cổng A", "allowedTicketTypeIds": []string{tt},
		"allowedZoneCodes": []string{"VIP"}})
	require.Equal(t, http.StatusCreated, r.code, r.raw)
	a := r.body["id"].(string)
	require.Equal(t, show, r.body["showId"])
	require.Equal(t, []any{tt}, r.body["allowedTicketTypeIds"])
	b := e.gate(t, show, "Cổng B")

	r = e.staffDo(t, http.MethodPost, base, map[string]any{"name": "cổng a"})
	require.Equal(t, http.StatusConflict, r.code, "names are unique per show, case-insensitively: "+r.raw)
	require.Equal(t, "GATE_NAME_TAKEN", r.errCode())
	r = e.staffDo(t, http.MethodPost, base, map[string]any{"name": ""})
	require.Equal(t, http.StatusBadRequest, r.code, r.raw)
	require.Equal(t, "VALIDATION_FAILED", r.errCode())
	r = e.staffDo(t, http.MethodPost, base, map[string]any{"name": "C", "allowedTicketTypeIds": []string{"nope"}})
	require.Equal(t, http.StatusBadRequest, r.code, r.raw)
	r = e.staffDo(t, http.MethodPost, "/v1/admin/shows/not-a-uuid/checkin/gates", map[string]any{"name": "C"})
	require.Equal(t, http.StatusBadRequest, r.code, r.raw)

	r = e.staffDo(t, http.MethodGet, base, nil)
	require.Equal(t, http.StatusOK, r.code, r.raw)
	gs := r.body["gates"].([]any)
	require.Len(t, gs, 2)
	require.Equal(t, "Cổng A", gs[0].(map[string]any)["name"])

	r = e.staffDo(t, http.MethodPatch, base+"/"+a, map[string]any{"name": "Cổng A1", "allowedTicketTypeIds": []string{}})
	require.Equal(t, http.StatusOK, r.code, r.raw)
	require.Equal(t, "Cổng A1", r.body["name"])
	require.Equal(t, []any{}, r.body["allowedTicketTypeIds"])
	require.Equal(t, []any{"VIP"}, r.body["allowedZoneCodes"], "untouched")
	r = e.staffDo(t, http.MethodPatch, "/v1/admin/shows/"+uuid.NewString()+"/checkin/gates/"+a, map[string]any{"name": "X"})
	require.Equal(t, http.StatusNotFound, r.code, "a gate of another show")
	r = e.staffDo(t, http.MethodPatch, base+"/"+uuid.NewString(), map[string]any{"name": "X"})
	require.Equal(t, http.StatusNotFound, r.code)

	// a gate with a live device cannot go; once its device is revoked it can
	dev, _ := e.newDevice(t, show, b, "B-01")
	r = e.staffDo(t, http.MethodDelete, base+"/"+b, nil)
	require.Equal(t, http.StatusConflict, r.code, r.raw)
	require.Equal(t, "GATE_IN_USE", r.errCode())
	r = e.staffDo(t, http.MethodPost, "/v1/admin/checkin/devices/"+dev+"/revoke", map[string]any{"reason": "x"})
	require.Equal(t, http.StatusOK, r.code, r.raw)
	r = e.staffDo(t, http.MethodDelete, base+"/"+b, nil)
	require.Equal(t, http.StatusNoContent, r.code, r.raw)
	r = e.staffDo(t, http.MethodDelete, base+"/"+b, nil)
	require.Equal(t, http.StatusNotFound, r.code, r.raw)

	var actions []string
	rows, err := e.pool.Query(bg, `SELECT action FROM audit_log WHERE actor = $1 ORDER BY created_at, action`, e.staff)
	require.NoError(t, err)
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		actions = append(actions, s)
	}
	require.NoError(t, rows.Err())
	require.Subset(t, actions, []string{"checkin.gate.create", "checkin.gate.update", "checkin.gate.delete", "checkin.device.create",
		"checkin.device.revoke"})
}

func TestDevicePatch(t *testing.T) {
	e := start(t)
	show := uuid.NewString()
	a, b := e.gate(t, show, "Cổng A"), e.gate(t, show, "Cổng B")
	id, _ := e.newDevice(t, show, a, "A-01")
	r := e.staffDo(t, http.MethodPatch, "/v1/admin/checkin/devices/"+id, map[string]any{"gateId": b, "label": "B-09"})
	require.Equal(t, http.StatusOK, r.code, r.raw)
	require.Equal(t, b, r.body["gateId"])
	require.Equal(t, "B-09", r.body["label"])

	other := uuid.NewString()
	r = e.staffDo(t, http.MethodPatch, "/v1/admin/checkin/devices/"+id, map[string]any{"gateId": e.gate(t, other, "Cổng X")})
	require.Equal(t, http.StatusBadRequest, r.code, "a gate of another show: "+r.raw)
	r = e.staffDo(t, http.MethodPatch, "/v1/admin/checkin/devices/"+uuid.NewString(), map[string]any{"label": "x"})
	require.Equal(t, http.StatusNotFound, r.code, r.raw)
	r = e.staffDo(t, http.MethodPost, "/v1/admin/checkin/devices/"+uuid.NewString()+"/revoke", map[string]any{"reason": "x"})
	require.Equal(t, http.StatusNotFound, r.code, r.raw)
	r = e.staffDo(t, http.MethodPost, "/v1/admin/shows/"+show+"/checkin/devices", map[string]any{"label": "Z", "gateId": uuid.NewString()})
	require.Equal(t, http.StatusBadRequest, r.code, "unknown gate: "+r.raw)
}

func TestStaffRoutesNeedStaff(t *testing.T) {
	e := start(t)
	show := uuid.NewString()
	id := uuid.NewString()
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/v1/admin/shows/" + show + "/checkin/gates"},
		{http.MethodPost, "/v1/admin/shows/" + show + "/checkin/gates"},
		{http.MethodPatch, "/v1/admin/shows/" + show + "/checkin/gates/" + id},
		{http.MethodDelete, "/v1/admin/shows/" + show + "/checkin/gates/" + id},
		{http.MethodGet, "/v1/admin/shows/" + show + "/checkin/devices"},
		{http.MethodPost, "/v1/admin/shows/" + show + "/checkin/devices"},
		{http.MethodPatch, "/v1/admin/checkin/devices/" + id},
		{http.MethodPost, "/v1/admin/checkin/devices/" + id + "/revoke"},
	} {
		r := e.do(t, c.method, c.path, map[string]any{}, nil)
		require.Equal(t, http.StatusUnauthorized, r.code, c.method+" "+c.path)
		require.Equal(t, "UNAUTHENTICATED", r.errCode())
		r = e.do(t, c.method, c.path, map[string]any{}, http.Header{"X-Dev-Staff": {"not-a-uuid"}})
		require.Equal(t, http.StatusUnauthorized, r.code, c.method+" "+c.path)
	}
	// RealStaffAuth (production until spec 04): always 401
	h := tickethttp.NewRouter(e.pool, api.NewBuyerAuth(api.BuyerAuthOptions{}), adapters.RealStaffAuth{}, nil)
	req := httptest.NewRequest(http.MethodGet, "/v1/admin/shows/"+show+"/checkin/gates", nil)
	req.Header.Set("X-Dev-Staff", e.staff)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
}

// the device in the request context
func TestMiddlewarePutsDeviceInContext(t *testing.T) {
	e := start(t)
	show := uuid.NewString()
	gate := e.gate(t, show, "Cổng A")
	_, code := e.newDevice(t, show, gate, "A-01")
	d, r := e.enroll(t, code)
	require.Equal(t, http.StatusOK, r.code, r.raw)
	var got checkin.Device
	h := checkin.NewDeviceAuth(e.pool, nil).Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = checkin.DeviceFrom(r.Context())
		w.WriteHeader(http.StatusNoContent)
	}))
	e.h = h
	r = e.signed(t, d, d.key, http.MethodGet, "/anything?x=1", nil, time.Now())
	require.Equal(t, http.StatusNoContent, r.code, r.raw)
	require.Equal(t, d.id, got.ID.String())
	require.Equal(t, show, got.ShowID.String())
	require.Equal(t, gate, got.GateID.String())
	require.Equal(t, "A-01", got.Label)
}

// two phones racing with one code: exactly one is enrolled
func TestEnrollCodeRace(t *testing.T) {
	e := start(t)
	show := uuid.NewString()
	_, code := e.newDevice(t, show, e.gate(t, show, "Cổng A"), "A-01")
	const n = 6
	codes := make(chan int, n)
	for range n {
		go func() {
			_, r := e.enroll(t, code)
			codes <- r.code
		}()
	}
	ok := 0
	for range n {
		if <-codes == http.StatusOK {
			ok++
		}
	}
	require.Equal(t, 1, ok)
}

// the replay cache cannot be dodged by re-encoding the same signature: padding, or (r, n−s), the other valid
// ECDSA encoding; a fresh signature of the same request passes
func TestReplayOtherEncodings(t *testing.T) {
	e := start(t)
	show := uuid.NewString()
	_, code := e.newDevice(t, show, e.gate(t, show, "Cổng A"), "A-01")
	d, r := e.enroll(t, code)
	require.Equal(t, http.StatusOK, r.code, r.raw)

	body := []byte(`{}`)
	sign := func(ts string) []byte {
		sum := sha256.Sum256(body)
		dg := sha256.Sum256([]byte("POST\n/v1/checkin/heartbeat\n" + ts + "\n" + hex.EncodeToString(sum[:])))
		rr, ss, err := ecdsa.Sign(rand.Reader, d.key, dg[:])
		require.NoError(t, err)
		sig := make([]byte, 64)
		rr.FillBytes(sig[:32])
		ss.FillBytes(sig[32:])
		return sig
	}
	send := func(ts, sig string) resp {
		return e.do(t, http.MethodPost, "/v1/checkin/heartbeat", map[string]any{}, http.Header{"Authorization": {"Device " + d.token},
			"X-Device-Ts": {ts}, "X-Device-Sig": {sig}})
	}
	ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
	sig := sign(ts)
	enc := base64.RawURLEncoding.EncodeToString(sig)
	require.Equal(t, http.StatusOK, send(ts, enc).code)

	r = send(ts, enc+"=")
	require.Equal(t, http.StatusUnauthorized, r.code, "appended '=': "+r.raw)
	require.Equal(t, "DEVICE_SIGNATURE_INVALID", r.errCode())

	n := elliptic.P256().Params().N
	flipped := make([]byte, 64)
	copy(flipped[:32], sig[:32])
	new(big.Int).Sub(n, new(big.Int).SetBytes(sig[32:])).FillBytes(flipped[32:])
	r = send(ts, base64.RawURLEncoding.EncodeToString(flipped))
	require.Equal(t, http.StatusUnauthorized, r.code, "s → n−s: "+r.raw)
	require.Equal(t, "DEVICE_SIGNATURE_INVALID", r.errCode())

	require.Equal(t, http.StatusOK, send(ts, base64.RawURLEncoding.EncodeToString(sign(ts))).code, "a fresh signature, same ts")
}

// a snapshot with a malformed showStartsAt is ignored when computing the device's expiry, never a 500
func TestEnrollIgnoresMalformedShowStart(t *testing.T) {
	e := start(t)
	show := uuid.NewString()
	starts := time.Now().Add(48 * time.Hour).Truncate(time.Second)
	e.buy(t, show, starts)
	e.buy(t, show, starts.Add(time.Hour))
	_, err := e.pool.Exec(bg, `UPDATE order_snapshot p SET payload = jsonb_set(payload, '{showStartsAt}', '"not-a-time"')
	  WHERE p.order_id = (SELECT t.order_id FROM ticket t JOIN order_snapshot q ON q.order_id = t.order_id
	                      WHERE t.show_id = $1 ORDER BY (q.payload->>'showStartsAt') DESC LIMIT 1)`, show)
	require.NoError(t, err)
	_, code := e.newDevice(t, show, e.gate(t, show, "Cổng A"), "A-01")
	d, r := e.enroll(t, code)
	require.Equal(t, http.StatusOK, r.code, r.raw)
	var exp time.Time
	require.NoError(t, e.pool.QueryRow(bg, `SELECT expires_at FROM checkin_device WHERE id = $1`, d.id).Scan(&exp))
	require.WithinDuration(t, starts.Add(18*time.Hour), exp, time.Second, "the well-formed start counts, the bad one is skipped")
}

// a device enrolled for a show whose start is long past is not born expired: it lives at least a day and
// bootstraps (final review I1)
func TestEnrollForPastShowStillBootstraps(t *testing.T) {
	e := start(t)
	show := uuid.NewString()
	e.buy(t, show, time.Now().Add(-72*time.Hour))
	_, code := e.newDevice(t, show, e.gate(t, show, "Cổng A"), "A-01")
	d, r := e.enroll(t, code)
	require.Equal(t, http.StatusOK, r.code, r.raw)
	var exp time.Time
	require.NoError(t, e.pool.QueryRow(bg, `SELECT expires_at FROM checkin_device WHERE id = $1`, d.id).Scan(&exp))
	require.WithinDuration(t, time.Now().Add(24*time.Hour), exp, 5*time.Second, "floor: now + 24 h")
	b := e.signed(t, d, d.key, http.MethodGet, "/v1/checkin/bootstrap", nil, time.Now())
	require.Equal(t, http.StatusOK, b.code, b.raw)
}

// a postponed show: the device's expiry follows ticketing's show_schedule, not the frozen snapshot (I1 / I3)
func TestEnrollFollowsShowSchedule(t *testing.T) {
	e := start(t)
	show, event := uuid.NewString(), uuid.NewString()
	e.buy(t, show, time.Now().Add(-72*time.Hour))
	newStart := time.Now().Add(72 * time.Hour).Truncate(time.Second)
	st := &eventsv1.EventState{EventId: event, Version: 3, Status: "ON_SALE",
		Shows: []*eventsv1.ShowState{{ShowId: show, Status: "SCHEDULED", StartsAt: timestamppb.New(newStart)}}}
	n, err := tickets.ApplyShowSchedule(bg, e.pool, st, nil)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	_, code := e.newDevice(t, show, e.gate(t, show, "Cổng A"), "A-01")
	d, r := e.enroll(t, code)
	require.Equal(t, http.StatusOK, r.code, r.raw)
	var exp time.Time
	require.NoError(t, e.pool.QueryRow(bg, `SELECT expires_at FROM checkin_device WHERE id = $1`, d.id).Scan(&exp))
	require.WithinDuration(t, newStart.Add(18*time.Hour), exp, time.Second, "scheduled start + 18 h")
}
