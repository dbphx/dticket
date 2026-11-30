//go:build int

package catalog

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/inventory/availability"
	"github.com/dticket/backend/internal/orders/saleproj"
	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/migrations"
)

func setup(t *testing.T) (http.Handler, *pgxpool.Pool) {
	h, pool, _ := setupSource(t, AvailabilityFromProjection)
	return h, pool
}

// setupSource is the seeded catalog with AVAILABILITY_SOURCE src. publish brings catalog.availability_proj up
// to date the way commerce's publisher and the catalog.availability consumer do (a snapshot of every show,
// applied with a newer as_of); with tables it does nothing.
func setupSource(t *testing.T, src AvailabilitySource) (h http.Handler, pool *pgxpool.Pool, publish func()) {
	t.Helper()
	ctx := context.Background()
	url := testkit.StartPG(t)
	require.NoError(t, migrations.Seed(ctx, url))
	// catalog's code on catalog's search_path; commerce's (the projection, the publisher) on StartPG's
	pool, err := pgxpool.New(ctx, testkit.CatalogURL(t, url))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	cpool, err := pgxpool.New(ctx, url)
	require.NoError(t, err)
	t.Cleanup(cpool.Close)
	_, err = BackfillEventState(ctx, pool, 0, func(ctx context.Context, st *eventsv1.EventState) error {
		_, err := saleproj.ApplyEventState(ctx, cpool, st)
		return err
	}, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	asOf := time.Now().UnixMilli()
	publish = func() {
		if !src.Projection() {
			return
		}
		shows, err := availability.ChangedShows(ctx, cpool, time.Unix(0, 0))
		require.NoError(t, err)
		asOf++
		snaps, err := availability.Snapshot(ctx, cpool, shows, asOf)
		require.NoError(t, err)
		for _, a := range snaps {
			_, err := ApplyAvailability(ctx, pool, a)
			require.NoError(t, err)
		}
	}
	publish()
	return api.NewServer(api.Deps{Pool: pool, Catalog: New(NewRepo(pool).WithAvailability(src), nil)}), pool, publish
}

func get(h http.Handler, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	return rec
}

type listBody struct {
	Items []map[string]any `json:"items"`
}

func TestListOnSale(t *testing.T) {
	h, _ := setup(t)
	rec := get(h, "/v1/events?status=on_sale")
	require.Equal(t, 200, rec.Code)
	require.Equal(t, "public, max-age=15", rec.Header().Get("Cache-Control"))
	var b listBody
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &b))
	require.Len(t, b.Items, 2)
	require.Equal(t, "dem-nhac-mua-ha", b.Items[0]["slug"])
	require.Equal(t, "lien-hoan-am-nhac-thanh-pho", b.Items[1]["slug"])
	require.Equal(t, "ON_SALE", b.Items[0]["status"])
	require.EqualValues(t, 500000, b.Items[0]["minPrice"])
	for _, k := range []string{"title", "summary", "organizerName", "saleOpensAt", "firstShowAt", "provinceCode"} {
		require.Contains(t, b.Items[0], k)
	}

	// no filter: PUBLISHED too
	require.NoError(t, json.Unmarshal(get(h, "/v1/events").Body.Bytes(), &b))
	require.Len(t, b.Items, 3)

	rec = get(h, "/v1/events?status=bogus")
	require.Equal(t, 400, rec.Code)
	require.Contains(t, rec.Body.String(), `"BAD_REQUEST"`)
}

func TestListExcludesUnlisted(t *testing.T) {
	h, pool := setup(t)
	_, err := pool.Exec(context.Background(), `UPDATE event SET is_listed = false WHERE slug = 'dem-nhac-mua-ha'`)
	require.NoError(t, err)
	var b listBody
	require.NoError(t, json.Unmarshal(get(h, "/v1/events?status=on_sale").Body.Bytes(), &b))
	require.Len(t, b.Items, 1)
	require.Equal(t, "lien-hoan-am-nhac-thanh-pho", b.Items[0]["slug"])
}

// TestEventDetail runs under both AVAILABILITY_SOURCE values: the definitions (names, prices, status) are
// catalog's own; "available" is commerce's, through its availability snapshots (projection) or read from its
// counters (tables, the rollback).
func TestEventDetail(t *testing.T) {
	for _, src := range []AvailabilitySource{AvailabilityFromProjection, AvailabilityFromTables} {
		t.Run(string(src), func(t *testing.T) { testEventDetail(t, src) })
	}
}

func testEventDetail(t *testing.T, src AvailabilitySource) {
	h, pool, publish := setupSource(t, src)
	ctx := context.Background()
	// GA availability = capacity - held - sold; a PAUSED type is hidden; VIP sorts after GA
	_, err := pool.Exec(ctx, `UPDATE commerce.ticket_type SET held_count = 100, sold_count = 50 WHERE code = 'GA' AND show_id = '01900000-0000-7000-8000-000000000022'`)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE ticket_type SET status = 'PAUSED' WHERE code = 'VIP' AND show_id = '01900000-0000-7000-8000-000000000023'`)
	require.NoError(t, err)
	publish()

	rec := get(h, "/v1/events/lien-hoan-am-nhac-thanh-pho")
	require.Equal(t, 200, rec.Code)
	// live availability inside: at most 1 s in a browser cache (01 §2.5), not the list's 15 s
	require.Equal(t, "public, max-age=1", rec.Header().Get("Cache-Control"))
	var d struct {
		ID, Slug string
		Shows    []struct {
			ID, Name, StartsAt, VenueName string
			TicketTypes                   []struct {
				ID, Mode, Code, Name string
				OnSale               bool
				Price                int64
				Available            *int
			}
		}
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &d))
	require.Equal(t, "lien-hoan-am-nhac-thanh-pho", d.Slug)
	require.Regexp(t, `^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`, d.ID) // the event uuid = its queue id
	require.Len(t, d.Shows, 2)
	require.Equal(t, "Đêm 1", d.Shows[0].Name)
	require.Equal(t, "Đêm 2", d.Shows[1].Name)
	require.Equal(t, "Nhà thi đấu Phú Thọ", d.Shows[0].VenueName)
	require.Regexp(t, `^\d{4}-\d\d-\d\dT.*Z$`, d.Shows[0].StartsAt)
	tt := d.Shows[0].TicketTypes
	require.Len(t, tt, 2)
	require.Equal(t, "GA", tt[0].Code)
	require.Equal(t, "VIP", tt[1].Code)
	require.Equal(t, "01900000-0000-7000-8000-000000000121", tt[0].ID) // what POST /v1/me/orders takes
	require.Equal(t, "GA", tt[0].Mode)
	require.True(t, tt[0].OnSale)
	require.EqualValues(t, 500000, tt[0].Price)
	require.Equal(t, 850, *tt[0].Available)
	require.Equal(t, 200, *tt[1].Available)
	require.Len(t, d.Shows[1].TicketTypes, 1)
}

func TestEventNotFound(t *testing.T) {
	h, _ := setup(t)
	rec := get(h, "/v1/events/khong-co")
	require.Equal(t, 404, rec.Code)
	require.Contains(t, rec.Body.String(), `"EVENT_NOT_FOUND"`)
}

// Round 5 / I2: the public API serves only allowlisted description HTML, also for a row written before
// the backoffice sanitised on write (or by any other writer).
func TestEventDetailServesSanitisedDescription(t *testing.T) {
	h, pool := setup(t)
	_, err := pool.Exec(context.Background(), `UPDATE event SET description_html = $1 WHERE slug = 'dem-nhac-mua-ha'`,
		`<p>ok<script>alert(1)</script><img src=x onerror=alert(1)><a href="javascript:alert(1)">x</a></p>`)
	require.NoError(t, err)
	rec := get(h, "/v1/events/dem-nhac-mua-ha")
	require.Equal(t, 200, rec.Code)
	var d struct{ DescriptionHTML string }
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &d))
	require.Contains(t, d.DescriptionHTML, "<p>ok")
	for _, bad := range []string{"<script", "onerror", "javascript:", "<img"} {
		require.NotContains(t, d.DescriptionHTML, bad)
	}
}

// A bucketed GA type keeps its counters in ticket_type_bucket (ticket_type.held/sold stay 0): availability must
// still subtract them, and a sold-out bucketed type reads 0.
func TestEventDetailBucketedAvailability(t *testing.T) {
	for _, src := range []AvailabilitySource{AvailabilityFromProjection, AvailabilityFromTables} {
		t.Run(string(src), func(t *testing.T) { testEventDetailBucketedAvailability(t, src) })
	}
}

func testEventDetailBucketedAvailability(t *testing.T, src AvailabilitySource) {
	h, pool, publish := setupSource(t, src)
	ctx := context.Background()
	const ga = `SELECT id FROM commerce.ticket_type WHERE code = 'GA' AND show_id = '01900000-0000-7000-8000-000000000022'`
	_, err := pool.Exec(ctx, `UPDATE commerce.ticket_type SET inventory_buckets = 4, capacity = 1000 WHERE id = (`+ga+`)`)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO ticket_type_bucket (ticket_type_id, bucket_no, capacity, held_count, sold_count)
      SELECT (`+ga+`), g, 250, 25, 12 FROM generate_series(0, 3) g`)
	require.NoError(t, err)
	avail := func() int {
		publish()
		var d struct {
			Shows []struct {
				TicketTypes []struct {
					Code      string
					Available *int
				}
			}
		}
		require.NoError(t, json.Unmarshal(get(h, "/v1/events/lien-hoan-am-nhac-thanh-pho").Body.Bytes(), &d))
		for _, x := range d.Shows[0].TicketTypes {
			if x.Code == "GA" {
				return *x.Available
			}
		}
		t.Fatal("GA missing")
		return -1
	}
	require.Equal(t, 1000-4*37, avail())
	_, err = pool.Exec(ctx, `UPDATE ticket_type_bucket SET held_count = 0, sold_count = capacity WHERE ticket_type_id = (`+ga+`)`)
	require.NoError(t, err)
	require.Equal(t, 0, avail())
}

// Seeded events carry their placeholder covers (coverUrl on the CDN base); an old slug answers 301, but not
// for a draft (no public page) — 01 §1.5, §1.6.
func TestCoverAndMovedSlug(t *testing.T) {
	ctx := context.Background()
	url := testkit.StartPG(t)
	require.NoError(t, migrations.Seed(ctx, url))
	require.NoError(t, migrations.Seed(ctx, url), "the seed stays idempotent")
	pool, err := pgxpool.New(ctx, testkit.CatalogURL(t, url))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	h := api.NewServer(api.Deps{Pool: pool, Catalog: New(NewRepo(pool).WithMediaBase("http://localhost:8090/"), nil)})

	rec := get(h, "/v1/events/dem-nhac-mua-ha")
	require.Equal(t, 200, rec.Code)
	var d map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &d))
	k := "http://localhost:8090/media/2026/01/01900000-0000-7000-8000-000000000031"
	require.Equal(t, k+"_w960.jpg", d["coverUrl"])
	require.Equal(t, k+"_w480.jpg 480w, "+k+"_w960.jpg 960w", d["coverSrcset"])

	_, err = pool.Exec(ctx, `INSERT INTO event_slug_history (old_slug, event_id) VALUES ('dem-nhac-cu', '01900000-0000-7000-8000-000000000011')`)
	require.NoError(t, err)
	rec = get(h, "/v1/events/dem-nhac-cu")
	require.Equal(t, http.StatusMovedPermanently, rec.Code)
	require.Equal(t, "/v1/events/dem-nhac-mua-ha", rec.Header().Get("Location"))
	require.JSONEq(t, `{"code":"EVENT_MOVED","slug":"dem-nhac-mua-ha"}`, rec.Body.String())

	_, err = pool.Exec(ctx, `UPDATE event SET status = 'DRAFT' WHERE id = '01900000-0000-7000-8000-000000000011'`)
	require.NoError(t, err)
	require.Equal(t, 404, get(h, "/v1/events/dem-nhac-cu").Code)
}
