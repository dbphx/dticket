//go:build int

package catalogadmin

import (
	"encoding/json"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// gaEvent creates an event with a cover, a show and a GA ticket type and publishes it.
func gaEvent(t *testing.T, e *env, slug string) string {
	t.Helper()
	now := time.Now()
	r := e.api("POST", "/v1/admin/events", map[string]any{"slug": slug, "title": "Sự kiện " + slug, "categoryId": e.categoryID,
		"organizerName": "x", "saleOpensAt": iso(now.Add(time.Hour)), "coverMediaId": e.readyMedia()})
	require.Equal(t, 201, r.code, r.raw)
	id := r.body["id"].(string)
	r = e.api("POST", "/v1/admin/events/"+id+"/shows", map[string]any{"venueId": e.venueID,
		"startsAt": iso(now.Add(72 * time.Hour)), "endsAt": iso(now.Add(75 * time.Hour))})
	require.Equal(t, 201, r.code, r.raw)
	r = e.api("POST", "/v1/admin/shows/"+r.body["id"].(string)+"/ticket-types", map[string]any{"code": "GA", "name": "Vé", "price": 100_000,
		"capacity": 10, "saleStartsAt": iso(now), "saleEndsAt": iso(now.Add(70 * time.Hour))})
	require.Equal(t, 201, r.code, r.raw)
	r = e.api("POST", "/v1/admin/events/"+id+"/publish", nil)
	require.Equal(t, 200, r.code, r.raw)
	return id
}

// public GET /v1/events/{slug} without following redirects
func (e *env) public(slug string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/events/"+slug, nil))
	return rec
}

func requireMoved(t *testing.T, e *env, from, to string) {
	t.Helper()
	rec := e.public(from)
	require.Equal(t, 301, rec.Code, rec.Body.String())
	require.Equal(t, "/v1/events/"+to, rec.Header().Get("Location"))
	require.Equal(t, "public, max-age=60", rec.Header().Get("Cache-Control"))
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, map[string]any{"code": "EVENT_MOVED", "slug": to}, body)
}

func TestSlugRenameRedirect(t *testing.T) {
	e := startSeatEnv(t)
	ev1 := gaEvent(t, e, "slug-a")
	rename := func(id, slug string) resp {
		return e.api("PATCH", "/v1/admin/events/"+id, map[string]any{"slug": slug})
	}

	r := rename(ev1, "slug-b")
	require.Equal(t, 200, r.code, r.raw)
	require.Equal(t, "slug-b", r.body["slug"])
	require.Equal(t, 200, rename(ev1, "slug-c").code)
	requireMoved(t, e, "slug-a", "slug-c")
	requireMoved(t, e, "slug-b", "slug-c")
	rec := e.public("slug-c")
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Equal(t, 404, e.public("slug-z").Code)
	require.Equal(t, 200, rename(ev1, "slug-c").code, "same slug: no-op")
	require.EqualValues(t, 2, e.scalar(`SELECT count(*) FROM event_slug_history WHERE event_id = $1`, ev1))

	// another event cannot take a current or an old slug of event 1, by create or by rename
	r = e.api("POST", "/v1/admin/events", map[string]any{"slug": "slug-a", "title": "Khác hẳn", "categoryId": e.categoryID, "organizerName": "x"})
	require.Equal(t, 409, r.code, r.raw)
	require.Equal(t, "SLUG_TAKEN", r.errCode())
	ev2 := gaEvent(t, e, "slug-other")
	for _, s := range []string{"slug-a", "slug-b", "slug-c"} {
		r = rename(ev2, s)
		require.Equal(t, 409, r.code, r.raw)
		require.Equal(t, "SLUG_TAKEN", r.errCode())
	}
	// and event 1 cannot take event 2's old slug either
	require.Equal(t, 200, rename(ev2, "slug-other-2").code)
	require.Equal(t, "SLUG_TAKEN", rename(ev1, "slug-other").errCode())

	// event 1 back to its first slug: that history row goes, the slug it leaves enters it
	r = rename(ev1, "slug-a")
	require.Equal(t, 200, r.code, r.raw)
	require.EqualValues(t, 0, e.scalar(`SELECT count(*) FROM event_slug_history WHERE old_slug = 'slug-a'`))
	require.Equal(t, 200, e.public("slug-a").Code)
	requireMoved(t, e, "slug-c", "slug-a")
	requireMoved(t, e, "slug-b", "slug-a")

	// audited with before / after
	raw := e.scalar(`SELECT details::text FROM audit_log WHERE action = 'CATALOG_EVENT_UPDATE' AND target = $1
      ORDER BY created_at DESC LIMIT 1`, ev1).(string)
	require.Contains(t, raw, `"from": "slug-c"`)
	require.Contains(t, raw, `"to": "slug-a"`)

	// a draft renames without history (no public URL to keep)
	r = e.api("POST", "/v1/admin/events", map[string]any{"slug": "nhap-1", "title": "Bản nháp", "categoryId": e.categoryID, "organizerName": "x"})
	require.Equal(t, 201, r.code, r.raw)
	draft := r.body["id"].(string)
	require.Equal(t, 200, rename(draft, "nhap-2").code)
	require.EqualValues(t, 0, e.scalar(`SELECT count(*) FROM event_slug_history WHERE event_id = $1`, draft))
	require.Equal(t, 404, e.public("nhap-1").Code)
}

// Review focus 4 under concurrency: renames racing for one slug end with one winner, and a slug that one
// event leaves (to its history) cannot be taken by another at the same time.
func TestSlugRenameRace(t *testing.T) {
	e := startSeatEnv(t)
	const n = 6
	ids := make([]string, n)
	for i := range ids {
		ids[i] = gaEvent(t, e, "race-"+string(rune('a'+i)))
	}
	for round := 0; round < 5; round++ {
		target := "race-target-" + string(rune('0'+round))
		var wg sync.WaitGroup
		codes := make([]int, n)
		for i := range ids {
			wg.Add(1)
			go func() {
				defer wg.Done()
				codes[i] = e.api("PATCH", "/v1/admin/events/"+ids[i], map[string]any{"slug": target}).code
			}()
		}
		wg.Wait()
		ok := 0
		for _, c := range codes {
			require.Contains(t, []int{200, 409}, c)
			if c == 200 {
				ok++
			}
		}
		require.Equal(t, 1, ok, "round %d: %v", round, codes)
	}
	// leave vs take: event 0's rename X → Y is in flight (history row written, not committed) when event 1 asks
	// for X. Event 1 waits on the slug lock (not only on the unique index, which a take-then-leave by another
	// transaction could clear between its check and its UPDATE), then sees X in event 0's history: 409.
	var cur string
	require.NoError(t, e.pool.QueryRow(bg, `SELECT slug FROM event WHERE id = $1`, ids[0]).Scan(&cur))
	tx, err := e.pool.Begin(bg)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(bg) }()
	status, err := lockEvent(bg, tx, ids[0])
	require.NoError(t, err)
	require.NoError(t, renameSlug(bg, tx, ids[0], status, cur, "race-left"))
	_, err = tx.Exec(bg, `UPDATE event SET slug = 'race-left' WHERE id = $1`, ids[0])
	require.NoError(t, err)
	done := make(chan resp, 1)
	go func() { done <- e.api("PATCH", "/v1/admin/events/"+ids[1], map[string]any{"slug": cur}) }()
	select {
	case r := <-done:
		t.Fatalf("event 1 did not wait for the rename in flight: %d %s", r.code, r.raw)
	case <-time.After(500 * time.Millisecond):
	}
	require.NoError(t, tx.Commit(bg))
	r := <-done
	require.Equal(t, 409, r.code, r.raw)
	require.Equal(t, "SLUG_TAKEN", r.errCode())
	// the invariant: no slug is both an event's current slug and in another event's history
	require.EqualValues(t, 0, e.scalar(`SELECT count(*) FROM event e JOIN event_slug_history h ON h.old_slug = e.slug
      WHERE h.event_id <> e.id`))
}

func TestSlugRefusedWhenCancelled(t *testing.T) {
	e := startSeatEnv(t)
	id := gaEvent(t, e, "huy-roi")
	require.Equal(t, 200, e.api("POST", "/v1/admin/events/"+id+"/cancel", map[string]any{"reason": "x"}).code)
	r := e.api("PATCH", "/v1/admin/events/"+id, map[string]any{"slug": "huy-roi-2"})
	require.Equal(t, 409, r.code, r.raw)
	require.Equal(t, "EVENT_NOT_EDITABLE", r.errCode())

	id = gaEvent(t, e, "da-xong")
	e.exec(`UPDATE event SET status = 'ENDED' WHERE id = $1`, id)
	r = e.api("PATCH", "/v1/admin/events/"+id, map[string]any{"slug": "da-xong-2"})
	require.Equal(t, 409, r.code, r.raw)
	require.Equal(t, "EVENT_NOT_EDITABLE", r.errCode())
}

func TestCoverOnEvent(t *testing.T) {
	e := startSeatEnv(t)
	id := gaEvent(t, e, "co-anh")
	m := e.readyMedia()
	r := e.api("PATCH", "/v1/admin/events/"+id, map[string]any{"coverMediaId": m})
	require.Equal(t, 200, r.code, r.raw)
	require.Equal(t, m, r.body["coverMediaId"])
	k := testCDN + "/media/2026/01/" + m
	require.Equal(t, k+"_w960.jpg", r.body["coverUrl"])

	rec := e.public("co-anh")
	require.Equal(t, 200, rec.Code)
	var d map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &d))
	require.Equal(t, k+"_w960.jpg", d["coverUrl"])
	require.Equal(t, k+"_w480.jpg 480w, "+k+"_w960.jpg 960w", d["coverSrcset"])

	// the public list and the admin list carry it too
	rec = httptest.NewRecorder()
	e.h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/events", nil))
	require.Contains(t, rec.Body.String(), `"coverUrl":"`+k+`_w960.jpg"`)
	r = e.api("GET", "/v1/admin/events", nil)
	require.Equal(t, k+"_w480.jpg", r.body["items"].([]any)[0].(map[string]any)["coverUrl"])

	// unknown, not READY, not a uuid; null once published
	r = e.api("PATCH", "/v1/admin/events/"+id, map[string]any{"coverMediaId": "00000000-0000-4000-8000-000000000999"})
	require.Equal(t, 422, r.code, r.raw)
	require.Equal(t, "MEDIA_NOT_FOUND", r.errCode())
	pending := e.readyMedia()
	e.exec(`UPDATE media_asset SET status = 'PENDING' WHERE id = $1`, pending)
	r = e.api("PATCH", "/v1/admin/events/"+id, map[string]any{"coverMediaId": pending})
	require.Equal(t, 422, r.code, r.raw)
	require.Equal(t, "MEDIA_NOT_READY", r.errCode())
	require.Equal(t, 400, e.api("PATCH", "/v1/admin/events/"+id, map[string]any{"coverMediaId": "nope"}).code)
	r = e.api("PATCH", "/v1/admin/events/"+id, map[string]any{"coverMediaId": nil})
	require.Equal(t, 422, r.code, r.raw)
	require.Equal(t, "COVER_REQUIRED", r.errCode())

	// a draft may drop it; without a cover the public fields are null
	r = e.api("POST", "/v1/admin/events", map[string]any{"slug": "nhap-anh", "title": "Bản nháp", "categoryId": e.categoryID,
		"organizerName": "x", "coverMediaId": m})
	require.Equal(t, 201, r.code, r.raw)
	r = e.api("PATCH", "/v1/admin/events/"+r.body["id"].(string), map[string]any{"coverMediaId": nil})
	require.Equal(t, 200, r.code, r.raw)
	require.Nil(t, r.body["coverUrl"])
	require.Nil(t, r.body["coverMediaId"])
}

func TestPublishNeedsCover(t *testing.T) {
	e := startSeatEnv(t)
	now := time.Now()
	r := e.api("POST", "/v1/admin/events", map[string]any{"slug": "chua-anh", "title": "Chưa có ảnh", "categoryId": e.categoryID,
		"organizerName": "x", "saleOpensAt": iso(now.Add(time.Hour))})
	require.Equal(t, 201, r.code, r.raw)
	id := r.body["id"].(string)
	r = e.api("POST", "/v1/admin/events/"+id+"/shows", map[string]any{"venueId": e.venueID,
		"startsAt": iso(now.Add(72 * time.Hour)), "endsAt": iso(now.Add(75 * time.Hour))})
	require.Equal(t, 201, r.code, r.raw)
	require.Equal(t, 201, e.api("POST", "/v1/admin/shows/"+r.body["id"].(string)+"/ticket-types", map[string]any{"code": "GA", "name": "Vé",
		"price": 1, "capacity": 1, "saleStartsAt": iso(now), "saleEndsAt": iso(now.Add(70 * time.Hour))}).code)
	r = e.api("POST", "/v1/admin/events/"+id+"/publish", nil)
	require.Equal(t, 409, r.code, r.raw)
	require.Equal(t, "PUBLISH_PRECONDITION", r.errCode())
	require.Equal(t, []any{"COVER"}, r.body["error"].(map[string]any)["details"].(map[string]any)["missing"])
	require.Equal(t, 200, e.api("PATCH", "/v1/admin/events/"+id, map[string]any{"coverMediaId": e.readyMedia()}).code)
	require.Equal(t, 200, e.api("POST", "/v1/admin/events/"+id+"/publish", nil).code)
}
