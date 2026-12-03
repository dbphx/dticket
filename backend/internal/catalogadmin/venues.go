package catalogadmin

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Province codes are the two-digit codes of the public catalog filter (e.g. "79" Hồ Chí Minh, "01" Hà Nội).
var provinceRe = regexp.MustCompile(`^[0-9]{2}$`)

// createVenue: POST /v1/admin/venues {id?, name, provinceCode} → 201 Option (no seat map yet: upload one with
// PUT /v1/admin/venues/{id}/seatmap, or leave it without one for standing / GA shows). id is the client's
// (the backoffice makes one per submission and sends it again on a retry): a venue with that id already made
// with the same name and province answers 200 with it (a retried create, GO-API-116); other fields → 409
// ID_CONFLICT. Without id the server makes one.
func (m *Module) createVenue(ctx context.Context, _ *http.Request, staff string, b *in) (int, any, error) {
	b.only("id", "name", "provinceCode")
	clientID, _ := b.id("id", false)
	name, _ := b.str("name", true, false, 1, 200)
	prov, _ := b.str("provinceCode", true, false, 2, 2)
	if prov != nil && !provinceRe.MatchString(*prov) {
		b.bad("provinceCode", "must be 2 digits")
	}
	if len(b.issues) > 0 {
		return 0, nil, nil
	}
	n := strings.TrimSpace(*name)
	if n == "" {
		b.bad("name", "must not be blank")
		return 0, nil, nil
	}
	zero, zero2 := 0, 0
	id := uuid.Must(uuid.NewV7()).String()
	if clientID != nil {
		id = strings.ToLower(*clientID)
	}
	out := Option{ID: id, Name: n, ProvinceCode: prov, Seats: &zero, Sections: &zero2, Zones: new(int)}
	replayed := false
	err := m.repo.tx(ctx, func(t pgx.Tx) error {
		// a concurrent create of the same id waits here for the other's commit, then inserts nothing
		tag, err := t.Exec(ctx, `INSERT INTO venue (id, name, province_code) VALUES ($1, $2, $3) ON CONFLICT (id) DO NOTHING`,
			out.ID, out.Name, *prov)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			var same bool
			if err := t.QueryRow(ctx, `SELECT name = $2 AND province_code IS NOT DISTINCT FROM $3 FROM venue WHERE id = $1`,
				out.ID, out.Name, *prov).Scan(&same); err != nil {
				return err
			}
			if !same {
				return errIDConflict
			}
			replayed = true
			return nil
		}
		return audit(ctx, t, staff, "CATALOG_VENUE_CREATE", out.ID, map[string]any{"name": out.Name, "provinceCode": *prov})
	})
	if err != nil {
		return 0, nil, err
	}
	if replayed { // the stored venue as it is now (a seat map may have been uploaded since)
		v, err := m.repo.venueOption(ctx, out.ID)
		if err != nil {
			return 0, nil, err
		}
		return http.StatusOK, v, nil
	}
	return http.StatusCreated, out, nil
}

// errIDConflict: a create's client id names a row made by another request (other fields, or another parent).
var errIDConflict = fail(http.StatusConflict, "ID_CONFLICT", "An earlier attempt with this id may have been saved with other fields: reload before creating again.", nil)

// patchVenue: PATCH /v1/admin/venues/{id} {name?, provinceCode?} → 200 Option (spec 01 §8 "GET/PATCH
// /admin/venues/{id}"). The venue's name and province are in the snapshot of every event with a show there
// (catalog.event.state: venueName, venueAddress = the province's name) and commerce copies them into
// sale_show, where the order.paid snapshot, the tickets and the ticket e-mail read them (final review I6): so the
// same transaction re-emits the state of each event with a show at the venue that is not ENDED (state_version
// + 1, the snapshot in the outbox after the event's lock), and the route pushes them after the commit.
//
// Locks: the events ↑ id (lockEvent, ADMIN_BUSY_RETRY), then the venue row FOR UPDATE, which waits for a
// show insert in flight at this venue (its foreign key holds FOR KEY SHARE on the venue); the events are then
// listed again and the newcomers locked too, so a show created meanwhile is not left with the old name. A show
// insert that starts after the venue lock waits for this commit and reads the new name.
func (m *Module) patchVenue(ctx context.Context, r *http.Request, staff string, b *in) (int, any, error) {
	id, err := pathID(r, errVenueNotFound)
	if err != nil {
		return 0, nil, err
	}
	b.only("name", "provinceCode")
	name, _ := b.str("name", false, false, 1, 200)
	prov, _ := b.str("provinceCode", false, false, 2, 2)
	if prov != nil && !provinceRe.MatchString(*prov) {
		b.bad("provinceCode", "must be 2 digits")
	}
	if name != nil && strings.TrimSpace(*name) == "" {
		b.bad("name", "must not be blank")
	}
	if len(b.issues) > 0 {
		return 0, nil, nil
	}
	if name != nil {
		n := strings.TrimSpace(*name)
		name = &n
	}
	var out Option
	err = m.repo.tx(ctx, func(t pgx.Tx) error {
		events := func() ([]string, error) {
			rows, err := t.Query(ctx, `SELECT DISTINCT e.id::text FROM event e JOIN show s ON s.event_id = e.id
             WHERE s.venue_id = $1 AND e.status <> 'ENDED' ORDER BY 1`, id)
			if err != nil {
				return nil, err
			}
			return pgx.CollectRows(rows, pgx.RowTo[string])
		}
		locked := map[string]bool{}
		lockAll := func(ids []string) error {
			for _, ev := range ids {
				if locked[ev] {
					continue
				}
				if _, err := lockEvent(ctx, t, ev); err != nil && !errors.Is(err, errNotFound) {
					return err
				}
				locked[ev] = true
			}
			return nil
		}
		ids, err := events()
		if err != nil {
			return err
		}
		if err := lockAll(ids); err != nil {
			return err
		}
		var before Option
		if err := t.QueryRow(ctx, `SELECT id::text, name, province_code FROM venue WHERE id = $1 FOR UPDATE`, id).
			Scan(&before.ID, &before.Name, &before.ProvinceCode); errors.Is(err, pgx.ErrNoRows) {
			return errVenueNotFound
		} else if err != nil {
			return err
		}
		if ids, err = events(); err != nil {
			return err
		}
		if err := lockAll(ids); err != nil {
			return err
		}
		if err := t.QueryRow(ctx, `UPDATE venue SET name = coalesce($2, name), province_code = coalesce($3, province_code),
           updated_at = now() WHERE id = $1 RETURNING id::text, name, province_code`, id, name, prov).
			Scan(&out.ID, &out.Name, &out.ProvinceCode); err != nil {
			return err
		}
		if err := audit(ctx, t, staff, "CATALOG_VENUE_UPDATE", id, map[string]any{
			"before": map[string]any{"name": before.Name, "provinceCode": before.ProvinceCode},
			"after":  map[string]any{"name": out.Name, "provinceCode": out.ProvinceCode}, "events": len(ids)}); err != nil {
			return err
		}
		if out.Name == before.Name && deref(out.ProvinceCode) == deref(before.ProvinceCode) {
			return nil // nothing the snapshots carry changed
		}
		for _, ev := range ids {
			if err := syncEventDates(ctx, t, ev); err != nil { // the event's province_code is its first show's venue's
				return err
			}
			if err := emitState(ctx, t, ev); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, nil, err
	}
	return 200, out, nil
}
