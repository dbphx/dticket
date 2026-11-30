//go:build int

package catalogadmin

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	commercev1 "github.com/dticket/backend/gen/dticket/commerce/v1"
	"github.com/dticket/backend/internal/catalog"
	invadmin "github.com/dticket/backend/internal/inventory/admin"
	"github.com/dticket/backend/internal/orders/saleproj"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/platform/grpcx"
	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/internal/wr/adapters"
)

var bg = context.Background()

const staff = "00000000-0000-4000-8000-0000000000a1"

type resp struct {
	code int
	body map[string]any
	raw  string
	hdr  http.Header
}

func (r resp) errCode() string {
	e, _ := r.body["error"].(map[string]any)
	c, _ := e["code"].(string)
	return c
}

type env struct {
	h          http.Handler
	categoryID string
	venueID    string
	exec       func(sql string, args ...any)
	scalar     func(sql string, args ...any) any
	// pool is catalog's (search_path catalog first: its ticket_type definitions, outbox, audit_log); commerce
	// is commerce's (StartPG's URL), where the in-process / loopback commerce of the tests runs.
	pool     *pgxpool.Pool
	commerce *pgxpool.Pool
	poolURL  string // pool's URL
}

func startEnv(t *testing.T) *env {
	base := testkit.StartPG(t)
	pool, err := platform.NewPGPool(bg, testkit.CatalogURL(t, base), 12, 3*time.Second)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	cpool, err := platform.NewPGPool(bg, base, 12, 3*time.Second)
	require.NoError(t, err)
	t.Cleanup(cpool.Close)
	r := chi.NewRouter()
	newAdmin(t, cpool, NewRepo(pool)).Mount(r)
	e := &env{pool: pool, commerce: cpool, poolURL: testkit.CatalogURL(t, base), h: r, categoryID: uuid.NewString(), venueID: uuid.NewString()}
	e.exec = func(sql string, args ...any) {
		_, err := pool.Exec(bg, sql, args...)
		require.NoError(t, err)
	}
	e.scalar = func(sql string, args ...any) any {
		var v any
		require.NoError(t, pool.QueryRow(bg, sql, args...).Scan(&v))
		return v
	}
	e.exec(`INSERT INTO category (id, name) VALUES ($1, 'Âm nhạc')`, e.categoryID)
	e.exec(`INSERT INTO venue (id, name, province_code) VALUES ($1, 'Nhà thi đấu', '79')`, e.venueID)
	return e
}

// testInventory is commerce's inventory as the tests reach it: INVENTORY_ADMIN=inprocess calls the server
// in-process, anything else (the default, grpc) goes through a real commerce gRPC server on loopback
// (testkit.StartCommerceGRPC: the grpcx chain and allowlist, caller catalog).
func testInventory(t *testing.T, pool *pgxpool.Pool) InventoryAdmin {
	svc := &invadmin.Service{Pool: pool, Log: slog.New(slog.DiscardHandler)}
	if os.Getenv("INVENTORY_ADMIN") == "inprocess" {
		return invadmin.NewLocal(svc)
	}
	return GRPCInventory(testkit.StartCommerceGRPC(t, func(s grpc.ServiceRegistrar) { invadmin.Register(s, svc) },
		grpcx.ReadMethods(commercev1.InventoryAdminService_ServiceDesc, commercev1.ReportService_ServiceDesc)...))
}

// newAdmin is the module as cmd/catalog builds it: commerce's sale state commands, the snapshot push, and the
// inventory (testInventory), commerce on pool (its search_path); repo on catalog's.
func newAdmin(t *testing.T, pool *pgxpool.Pool, repo *Repo) *Module {
	return New(repo, adapters.MockStaffAuth{}, slog.New(slog.DiscardHandler)).
		WithSaleState(saleproj.LocalSaleState(pool, slog.New(slog.DiscardHandler))).WithSaleControl(saleproj.LocalSaleControl(pool)).
		WithInventory(testInventory(t, pool))
}

// project applies the event's current snapshot to commerce's sale projection (what the admin routes' push does),
// for events seeded by SQL.
func (e *env) project(t *testing.T, eventID string) {
	t.Helper()
	tx, err := e.pool.Begin(bg)
	require.NoError(t, err)
	st, err := catalog.BuildEventState(bg, tx, eventID)
	require.NoError(t, err)
	require.NoError(t, tx.Rollback(bg))
	_, err = saleproj.ApplyEventState(bg, e.commerce, st)
	require.NoError(t, err)
}

// call sends JSON (body any) or a raw string with content type ct; staff "" = no X-Dev-Staff.
func (e *env) call(method, path string, body any, staffID, ct string) resp {
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	default:
		j, _ := json.Marshal(b)
		rd = strings.NewReader(string(j))
		if ct == "" {
			ct = "application/json"
		}
	}
	req := httptest.NewRequest(method, path, rd)
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	if staffID != "" {
		req.Header.Set("X-Dev-Staff", staffID)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	out := resp{code: rec.Code, raw: rec.Body.String(), hdr: rec.Header()}
	_ = json.Unmarshal(rec.Body.Bytes(), &out.body)
	return out
}

func (e *env) api(method, path string, body any) resp { return e.call(method, path, body, staff, "") }

func iso(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func TestAdminEventLifecycle(t *testing.T) {
	e := startEnv(t)
	now := time.Now()
	ev := map[string]any{"slug": "dem-nhac-thu", "title": "Đêm nhạc mùa thu", "categoryId": e.categoryID,
		"organizerName": "dticket", "summary": "Một đêm nhạc", "saleOpensAt": iso(now.Add(24 * time.Hour))}

	// auth, media type, input hygiene
	require.Equal(t, 401, e.call("GET", "/v1/admin/events", nil, "", "").code)
	require.Equal(t, 401, e.call("POST", "/v1/admin/events", ev, "nope", "").code)
	r := e.call("POST", "/v1/admin/events", `{"slug":"x"}`, staff, "text/plain")
	require.Equal(t, 415, r.code, r.raw)
	r = e.api("POST", "/v1/admin/events", merge(ev, map[string]any{"title": "a\u0000bcd"}))
	require.Equal(t, 400, r.code, r.raw)
	require.Equal(t, "VALIDATION_FAILED", r.errCode())
	r = e.api("POST", "/v1/admin/events", merge(ev, map[string]any{"slug": "Bad Slug"}))
	require.Equal(t, 400, r.code, r.raw)

	// create: DRAFT
	r = e.api("POST", "/v1/admin/events", ev)
	require.Equal(t, 201, r.code, r.raw)
	id := r.body["id"].(string)
	require.Equal(t, "DRAFT", r.body["status"])
	require.Equal(t, 409, e.api("POST", "/v1/admin/events", ev).code, "slug taken")

	// publish needs a show and a ticket type
	r = e.api("POST", "/v1/admin/events/"+id+"/publish", nil)
	require.Equal(t, 409, r.code, r.raw)
	require.Equal(t, "PUBLISH_PRECONDITION", r.errCode())

	r = e.api("POST", "/v1/admin/events/"+id+"/shows", map[string]any{"venueId": e.venueID, "name": "Suất tối",
		"startsAt": iso(now.Add(72 * time.Hour)), "endsAt": iso(now.Add(75 * time.Hour))})
	require.Equal(t, 201, r.code, r.raw)
	showID := r.body["id"].(string)
	require.Equal(t, 400, e.api("POST", "/v1/admin/events/"+id+"/shows", map[string]any{"venueId": e.venueID,
		"startsAt": iso(now.Add(75 * time.Hour)), "endsAt": iso(now.Add(72 * time.Hour))}).code, "ends before it starts")

	tt := map[string]any{"code": "VIP", "name": "Vé VIP", "price": 1_500_000, "capacity": 100, "minPerOrder": 1,
		"maxPerOrder": 4, "saleStartsAt": iso(now), "saleEndsAt": iso(now.Add(70 * time.Hour))}
	r = e.api("POST", "/v1/admin/shows/"+showID+"/ticket-types", tt)
	require.Equal(t, 201, r.code, r.raw)
	ttID := r.body["id"].(string)
	require.Equal(t, 409, e.api("POST", "/v1/admin/shows/"+showID+"/ticket-types", tt).code, "code taken in the show")

	// detail: event, show, ticket type with stock
	r = e.api("GET", "/v1/admin/events/"+id, nil)
	require.Equal(t, 200, r.code, r.raw)
	shows := r.body["shows"].([]any)
	require.Len(t, shows, 1)
	tts := shows[0].(map[string]any)["ticketTypes"].([]any)
	require.Len(t, tts, 1)
	require.EqualValues(t, 100, tts[0].(map[string]any)["available"])
	require.NotNil(t, r.body["firstShowAt"], "event dates follow its shows")

	// publish needs a cover (01 §1.3)
	r = e.api("POST", "/v1/admin/events/"+id+"/publish", nil)
	require.Equal(t, 409, r.code, r.raw)
	require.Equal(t, []any{"COVER"}, r.body["error"].(map[string]any)["details"].(map[string]any)["missing"])
	require.Equal(t, 200, e.api("PATCH", "/v1/admin/events/"+id, map[string]any{"coverMediaId": e.readyMedia()}).code)

	// publish, then open the sale now
	r = e.api("POST", "/v1/admin/events/"+id+"/publish", nil)
	require.Equal(t, 200, r.code, r.raw)
	require.Equal(t, "PUBLISHED", r.body["status"])
	require.Equal(t, 409, e.api("POST", "/v1/admin/events/"+id+"/publish", nil).code)
	r = e.api("POST", "/v1/admin/events/"+id+"/start-sale", nil)
	require.Equal(t, 200, r.code, r.raw)
	require.Equal(t, "ON_SALE", r.body["status"])

	// capacity never below held + sold (the same rule as the oversell CHECK)
	e.exec(`UPDATE commerce.ticket_type SET held_count = 30, sold_count = 20 WHERE id = $1`, ttID)
	r = e.api("PATCH", "/v1/admin/ticket-types/"+ttID, map[string]any{"capacity": 40})
	require.Equal(t, 409, r.code, r.raw)
	require.Equal(t, "CAPACITY_BELOW_COMMITTED", r.errCode())
	r = e.api("PATCH", "/v1/admin/ticket-types/"+ttID, map[string]any{"capacity": 60, "price": 1_200_000, "status": "PAUSED"})
	require.Equal(t, 200, r.code, r.raw)
	require.EqualValues(t, 60, r.body["capacity"])
	require.EqualValues(t, 10, r.body["available"])
	require.Equal(t, 409, e.api("DELETE", "/v1/admin/ticket-types/"+ttID, nil).code, "has held / sold")

	// content edits; once published the slug changes with a redirect from the old one (TestSlugRenameRedirect)
	r = e.api("PATCH", "/v1/admin/events/"+id, map[string]any{"title": "Đêm nhạc mùa thu 2026"})
	require.Equal(t, 200, r.code, r.raw)
	require.Equal(t, "Đêm nhạc mùa thu 2026", r.body["title"])
	r = e.api("PATCH", "/v1/admin/events/"+id, map[string]any{"slug": "khac"})
	require.Equal(t, 200, r.code, r.raw)
	require.EqualValues(t, 1, e.scalar(`SELECT count(*) FROM event_slug_history WHERE old_slug = 'dem-nhac-thu' AND event_id = $1`, id))
	require.Equal(t, 400, e.api("PATCH", "/v1/admin/events/"+id, map[string]any{"nope": 1}).code, "unknown field")

	// list
	r = e.api("GET", "/v1/admin/events", nil)
	require.Equal(t, 200, r.code)
	require.Len(t, r.body["items"].([]any), 1)

	// cancel: final
	require.Equal(t, 400, e.api("POST", "/v1/admin/events/"+id+"/cancel", map[string]any{}).code, "reason required")
	r = e.api("POST", "/v1/admin/events/"+id+"/cancel", map[string]any{"reason": "nghệ sĩ ốm"})
	require.Equal(t, 200, r.code, r.raw)
	require.Equal(t, "CANCELLED", r.body["status"])
	require.Equal(t, 409, e.api("PATCH", "/v1/admin/events/"+id, map[string]any{"title": "x y z"}).code)

	// every write is audited with the staff id
	n := e.scalar(`SELECT count(*) FROM audit_log WHERE actor = $1 AND action LIKE 'CATALOG_%'`, staff)
	require.GreaterOrEqual(t, n.(int64), int64(8))
	require.Equal(t, 404, e.api("GET", "/v1/admin/events/"+uuid.NewString(), nil).code)
	require.Equal(t, 404, e.api("GET", "/v1/admin/events/not-a-uuid", nil).code)
}

func TestAdminDraftShowAndTicketTypeEdits(t *testing.T) {
	e := startEnv(t)
	now := time.Now()
	r := e.api("POST", "/v1/admin/events", map[string]any{"slug": "kich-moi", "title": "Kịch mới", "categoryId": e.categoryID,
		"organizerName": "Nhà hát"})
	require.Equal(t, 201, r.code, r.raw)
	id := r.body["id"].(string)
	r = e.api("POST", "/v1/admin/events/"+id+"/shows", map[string]any{"venueId": e.venueID,
		"startsAt": iso(now.Add(48 * time.Hour)), "endsAt": iso(now.Add(50 * time.Hour))})
	require.Equal(t, 201, r.code, r.raw)
	showID := r.body["id"].(string)

	// reschedule records the previous start
	r = e.api("PATCH", "/v1/admin/shows/"+showID, map[string]any{"startsAt": iso(now.Add(49 * time.Hour)), "endsAt": iso(now.Add(51 * time.Hour))})
	require.Equal(t, 200, r.code, r.raw)
	require.NotNil(t, r.body["rescheduledFrom"])

	r = e.api("POST", "/v1/admin/shows/"+showID+"/ticket-types", map[string]any{"code": "STD", "name": "Thường", "price": 300_000,
		"capacity": 10, "saleStartsAt": iso(now), "saleEndsAt": iso(now.Add(40 * time.Hour))})
	require.Equal(t, 201, r.code, r.raw)
	ttID := r.body["id"].(string)
	require.Equal(t, 204, e.api("DELETE", "/v1/admin/ticket-types/"+ttID, nil).code, "nothing held or sold yet")

	// slug can change while DRAFT
	r = e.api("PATCH", "/v1/admin/events/"+id, map[string]any{"slug": "kich-moi-2026", "saleOpensAt": iso(now.Add(time.Hour))})
	require.Equal(t, 200, r.code, r.raw)
	require.Equal(t, "kich-moi-2026", r.body["slug"])

	// a cancelled show leaves the event without a schedulable show: publish refused
	require.Equal(t, 200, e.api("POST", "/v1/admin/shows/"+showID+"/cancel", nil).code)
	require.Equal(t, 409, e.api("POST", "/v1/admin/events/"+id+"/publish", nil).code)

	r = e.api("GET", "/v1/admin/catalog/options", nil)
	require.Equal(t, 200, r.code, r.raw)
	require.Len(t, r.body["categories"].([]any), 1)
	require.Len(t, r.body["venues"].([]any), 1)
}

// Round 5 / I2: description_html is sanitised before it is stored (spec 01 §1.2).
func TestAdminStoresSanitisedDescription(t *testing.T) {
	e := startEnv(t)
	r := e.api("POST", "/v1/admin/events", map[string]any{"slug": "mo-ta", "title": "Mô tả", "categoryId": e.categoryID,
		"organizerName": "x", "descriptionHtml": `<p onclick="x()">Hi<script>alert(1)</script><img src=x onerror=alert(1)>` +
			`<a href="javascript:alert(1)">a</a><a href="https://ok.vn">b</a></p>`})
	require.Equal(t, 201, r.code, r.raw)
	id := r.body["id"].(string)
	stored := e.scalar(`SELECT description_html FROM event WHERE id = $1`, id).(string)
	for _, bad := range []string{"<script", "onerror", "onclick", "javascript:", "<img"} {
		require.NotContains(t, stored, bad)
	}
	require.Contains(t, stored, `href="https://ok.vn"`)
	r = e.api("PATCH", "/v1/admin/events/"+id, map[string]any{"descriptionHtml": `<h2>t</h2><iframe src="https://x"></iframe>`})
	require.Equal(t, 200, r.code, r.raw)
	require.Equal(t, "<h2>t</h2>", r.body["descriptionHtml"])
}

// Round 5 / backoffice I3, m7: reschedule outbox, last show cancels the event, before/after audit.
func TestAdminCascadesAuditAndBuckets(t *testing.T) {
	e := startEnv(t)
	now := time.Now().Truncate(time.Second)
	r := e.api("POST", "/v1/admin/events", map[string]any{"slug": "day-chuyen", "title": "Dây chuyền", "categoryId": e.categoryID,
		"organizerName": "x", "saleOpensAt": iso(now.Add(time.Hour)), "coverMediaId": e.readyMedia()})
	require.Equal(t, 201, r.code, r.raw)
	id := r.body["id"].(string)
	mkShow := func(at time.Time) string {
		r := e.api("POST", "/v1/admin/events/"+id+"/shows", map[string]any{"venueId": e.venueID, "startsAt": iso(at), "endsAt": iso(at.Add(2 * time.Hour))})
		require.Equal(t, 201, r.code, r.raw)
		return r.body["id"].(string)
	}
	s1 := mkShow(now.Add(48 * time.Hour))
	s2 := mkShow(now.Add(72 * time.Hour))
	r = e.api("POST", "/v1/admin/shows/"+s1+"/ticket-types", map[string]any{"code": "GA", "name": "GA", "price": 100_000,
		"capacity": 50, "saleStartsAt": iso(now), "saleEndsAt": iso(now.Add(40 * time.Hour))})
	require.Equal(t, 201, r.code, r.raw)
	ttID := r.body["id"].(string)
	require.Equal(t, 200, e.api("POST", "/v1/admin/events/"+id+"/publish", nil).code)

	// reschedule: catalog.show.rescheduled with from/to; rescheduled_from = the start just replaced
	r = e.api("PATCH", "/v1/admin/shows/"+s1, map[string]any{"startsAt": iso(now.Add(50 * time.Hour)), "endsAt": iso(now.Add(52 * time.Hour))})
	require.Equal(t, 200, r.code, r.raw)
	r = e.api("PATCH", "/v1/admin/shows/"+s1, map[string]any{"startsAt": iso(now.Add(54 * time.Hour)), "endsAt": iso(now.Add(56 * time.Hour))})
	require.Equal(t, 200, r.code, r.raw)
	from, _ := time.Parse(time.RFC3339, r.body["rescheduledFrom"].(string))
	require.True(t, from.Equal(now.Add(50*time.Hour)), "the most recent previous start, got %s", from)
	n := e.scalar(`SELECT count(*) FROM outbox WHERE type = 'catalog.show.rescheduled' AND payload->>'showId' = $1`, s1)
	require.EqualValues(t, 2, n)
	// a name-only change is not a reschedule
	require.Equal(t, 200, e.api("PATCH", "/v1/admin/shows/"+s1, map[string]any{"name": "Đêm 1"}).code)
	require.EqualValues(t, 2, e.scalar(`SELECT count(*) FROM outbox WHERE type = 'catalog.show.rescheduled' AND payload->>'showId' = $1`, s1))

	// audit keeps before / after values
	require.Equal(t, 200, e.api("PATCH", "/v1/admin/ticket-types/"+ttID, map[string]any{"price": 120_000}).code)
	var details map[string]any
	raw := e.scalar(`SELECT details::text FROM audit_log WHERE action = 'CATALOG_TICKET_TYPE_UPDATE' AND target = $1 ORDER BY created_at DESC LIMIT 1`, ttID).(string)
	require.NoError(t, json.Unmarshal([]byte(raw), &details))
	price := details["changes"].(map[string]any)["price"].(map[string]any)
	require.EqualValues(t, 100_000, price["from"])
	require.EqualValues(t, 120_000, price["to"])
	require.Equal(t, 200, e.api("PATCH", "/v1/admin/events/"+id, map[string]any{"title": "Dây chuyền 2026"}).code)
	raw = e.scalar(`SELECT details::text FROM audit_log WHERE action = 'CATALOG_EVENT_UPDATE' AND target = $1 ORDER BY created_at DESC LIMIT 1`, id).(string)
	require.Contains(t, raw, `"from": "Dây chuyền"`)
	require.Contains(t, raw, `"to": "Dây chuyền 2026"`)

	// cancelling the last remaining show cancels the event (spec 01 §1.3)
	require.Equal(t, 200, e.api("POST", "/v1/admin/shows/"+s2+"/cancel", nil).code)
	require.Equal(t, "PUBLISHED", e.scalar(`SELECT status::text FROM event WHERE id = $1`, id))
	require.Equal(t, 200, e.api("POST", "/v1/admin/shows/"+s1+"/cancel", nil).code)
	require.Equal(t, "CANCELLED", e.scalar(`SELECT status::text FROM event WHERE id = $1`, id))
	require.EqualValues(t, 1, e.scalar(`SELECT count(*) FROM outbox WHERE type = 'catalog.event.cancelled' AND payload->>'eventId' = $1`, id))
}

// readyMedia inserts what media.process leaves for a processed 1200×675 JPEG and returns its id.
func (e *env) readyMedia() string {
	id := uuid.NewString()
	k := "media/2026/01/" + id
	e.exec(`INSERT INTO media_asset (id, s3_key, mime, bytes, width, height, variants, status, created_by)
      VALUES ($1, $2, 'image/jpeg', 1000, 1200, 675, $3, 'READY', $4)`, id, k+".jpg",
		mustJSON(map[string]string{"orig": k + ".jpg", "w480": k + "_w480.jpg", "w960": k + "_w960.jpg"}), staff)
	return id
}

func merge(a, b map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}
