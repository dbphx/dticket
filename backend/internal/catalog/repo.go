// Package catalog is the public, read-only catalog API: list events and show event detail.
package catalog

import (
	"context"
	"errors"
	"github.com/dticket/backend/internal/htmlsafe"
	"github.com/dticket/backend/internal/media"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Repo reads the catalog tables.
type Repo struct {
	pool      *pgxpool.Pool
	mediaBase string // MEDIA_PUBLIC_BASE_URL (the CDN); "" = no cover URLs
}

// WithMediaBase sets the public base URL of media keys, for coverUrl / coverSrcset.
func (r *Repo) WithMediaBase(base string) *Repo {
	r.mediaBase = base
	return r
}

func utc(t *time.Time) {
	if t != nil {
		*t = t.UTC()
	}
}

func NewRepo(pool *pgxpool.Pool) *Repo { return &Repo{pool: pool} }

// ErrNotFound: no such (visible) event.
var ErrNotFound = errors.New("event not found")

// MovedError: the slug is an old slug of a visible event, now at Slug (01 §1.5: 301).
type MovedError struct{ Slug string }

func (e *MovedError) Error() string { return "event moved to " + e.Slug }

// EventSummary is one listing row.
type EventSummary struct {
	Slug          string     `json:"slug"`
	Title         string     `json:"title"`
	Summary       string     `json:"summary"`
	OrganizerName string     `json:"organizerName"`
	SaleOpensAt   *time.Time `json:"saleOpensAt"`
	FirstShowAt   *time.Time `json:"firstShowAt"`
	ProvinceCode  *string    `json:"provinceCode"`
	Status        string     `json:"status"`
	MinPrice      *int64     `json:"minPrice"`
	CoverURL      *string    `json:"coverUrl"`    // MEDIA_PUBLIC_BASE_URL/{w960 variant, else the original}; null without a cover
	CoverSrcset   *string    `json:"coverSrcset"` // "{url} 480w, {url} 960w, {url} 1600w" over the variants that exist
}

type TicketTypeView struct {
	ID        string `json:"id"`
	Mode      string `json:"mode"`   // GA | SEATED
	OnSale    bool   `json:"onSale"` // now within its sale window and the event's sale not stopped (Hết vé)
	Code      string `json:"code"`
	Name      string `json:"name"`
	Price     int64  `json:"price"`
	Available *int   `json:"available"` // null for SEATED
	// ZoneCode: a GA type sold as a zone of the show's map (GET /v1/shows/{id}/seats draws it; buyers pick the
	// area, then a quantity). null = a plain GA list entry, or SEATED.
	ZoneCode *string `json:"zoneCode"`
}

type ShowView struct {
	ID          string           `json:"id"`
	Name        *string          `json:"name"`
	StartsAt    time.Time        `json:"startsAt"`
	VenueName   string           `json:"venueName"`
	TicketTypes []TicketTypeView `json:"ticketTypes"`
}

// EventDetail is an event with its scheduled shows.
type EventDetail struct {
	EventSummary
	ID              string     `json:"id"` // the event's lower-case uuid = its waiting-room queue id
	DescriptionHTML string     `json:"descriptionHtml"`
	Tags            []string   `json:"tags"`
	AgeMin          *int16     `json:"ageMin"`
	Shows           []ShowView `json:"shows"`
}

const summaryCols = `e.slug, e.title, e.summary, e.organizer_name, e.sale_opens_at, e.first_show_at, e.province_code, e.status::text,
  (SELECT min(tt.price) FROM show s JOIN ticket_type tt ON tt.show_id = s.id
    WHERE s.event_id = e.id AND s.status = 'SCHEDULED' AND tt.status = 'ACTIVE'),
  (SELECT m.variants FROM media_asset m WHERE m.id = e.cover_media_id AND m.status = 'READY')`

// List returns listed events with one of statuses (event_status names), ordered by first_show_at.
func (r *Repo) List(ctx context.Context, statuses []string) ([]EventSummary, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+summaryCols+` FROM event e
    WHERE e.is_listed AND e.status::text = ANY($1) ORDER BY e.first_show_at NULLS LAST, e.slug`, statuses)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []EventSummary{}
	for rows.Next() {
		var e EventSummary
		var variants []byte
		if err := rows.Scan(&e.Slug, &e.Title, &e.Summary, &e.OrganizerName, &e.SaleOpensAt, &e.FirstShowAt, &e.ProvinceCode, &e.Status, &e.MinPrice,
			&variants); err != nil {
			return nil, err
		}
		e.CoverURL, e.CoverSrcset = media.URLs(r.mediaBase, media.ParseVariants(variants))
		utc(e.SaleOpensAt)
		utc(e.FirstShowAt)
		out = append(out, e)
	}
	return out, rows.Err()
}

// Get returns a non-draft event by slug with its SCHEDULED shows and ACTIVE ticket types. An old slug of a
// non-draft event (event_slug_history) is a *MovedError with the current slug.
func (r *Repo) Get(ctx context.Context, slug string) (*EventDetail, error) {
	var d EventDetail
	var id string
	var variants []byte
	err := r.pool.QueryRow(ctx, `SELECT `+summaryCols+`, e.description_html, e.tags, e.age_min, e.id::text FROM event e
    WHERE e.slug = $1 AND e.status <> 'DRAFT'`, slug).Scan(&d.Slug, &d.Title, &d.Summary, &d.OrganizerName, &d.SaleOpensAt,
		&d.FirstShowAt, &d.ProvinceCode, &d.Status, &d.MinPrice, &variants, &d.DescriptionHTML, &d.Tags, &d.AgeMin, &id)
	d.ID = id
	d.DescriptionHTML = htmlsafe.Description(d.DescriptionHTML) // only allowlisted HTML leaves the API
	if errors.Is(err, pgx.ErrNoRows) {
		var current string
		err := r.pool.QueryRow(ctx, `SELECT e.slug FROM event_slug_history h JOIN event e ON e.id = h.event_id
      WHERE h.old_slug = $1 AND e.status <> 'DRAFT'`, slug).Scan(&current)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		return nil, &MovedError{Slug: current}
	}
	if err != nil {
		return nil, err
	}
	d.CoverURL, d.CoverSrcset = media.URLs(r.mediaBase, media.ParseVariants(variants))
	utc(d.SaleOpensAt)
	utc(d.FirstShowAt)
	if d.Tags == nil {
		d.Tags = []string{}
	}
	d.Shows = []ShowView{}
	srows, err := r.pool.Query(ctx, `SELECT s.id::text, s.name, s.starts_at, v.name FROM show s JOIN venue v ON v.id = s.venue_id
    WHERE s.event_id = $1 AND s.status = 'SCHEDULED' ORDER BY s.starts_at, s.id`, id)
	if err != nil {
		return nil, err
	}
	byID := map[string]int{}
	for srows.Next() {
		var s ShowView
		if err := srows.Scan(&s.ID, &s.Name, &s.StartsAt, &s.VenueName); err != nil {
			srows.Close()
			return nil, err
		}
		s.StartsAt = s.StartsAt.UTC()
		s.TicketTypes = []TicketTypeView{}
		byID[s.ID] = len(d.Shows)
		d.Shows = append(d.Shows, s)
	}
	srows.Close()
	if err := srows.Err(); err != nil {
		return nil, err
	}
	trows, err := r.pool.Query(ctx, `SELECT tt.show_id::text, tt.id::text, tt.mode::text,
      now() >= tt.sale_starts_at AND now() < tt.sale_ends_at AND e.sale_stopped_at IS NULL, tt.code, tt.name, tt.price,
      CASE WHEN tt.mode = 'GA' THEN greatest(tt.capacity - tt.held_count - tt.sold_count
        - coalesce((SELECT sum(b.held_count + b.sold_count) FROM ticket_type_bucket b WHERE b.ticket_type_id = tt.id), 0), 0)::int END,
      tt.zone_code
    FROM ticket_type tt JOIN show s ON s.id = tt.show_id JOIN event e ON e.id = s.event_id
    WHERE s.event_id = $1 AND s.status = 'SCHEDULED' AND tt.status = 'ACTIVE' ORDER BY tt.sort_order, tt.seq_no`, id)
	if err != nil {
		return nil, err
	}
	defer trows.Close()
	for trows.Next() {
		var showID string
		var t TicketTypeView
		var avail *int32
		if err := trows.Scan(&showID, &t.ID, &t.Mode, &t.OnSale, &t.Code, &t.Name, &t.Price, &avail, &t.ZoneCode); err != nil {
			return nil, err
		}
		if avail != nil {
			a := int(*avail)
			t.Available = &a
		}
		if i, ok := byID[showID]; ok {
			d.Shows[i].TicketTypes = append(d.Shows[i].TicketTypes, t)
		}
	}
	return &d, trows.Err()
}

// ErrShowNotFound: no such show, or its event is still a draft.
var ErrShowNotFound = errors.New("show not found")

// SeatSection is one section drawn on the public seat map.
type SeatSection struct {
	ID       string  `json:"id"`
	Code     *string `json:"code"`
	Name     string  `json:"name"`
	Geometry *string `json:"geometry"`
	Color    *string `json:"color"`
	Zone     bool    `json:"zone"` // an area sold by quantity (its ticket type has zoneCode = code); no seats
}

// PublicSeat is one seat of a show. Status is available | unavailable: held, sold and blocked all read as
// unavailable (01 §2.5: the public never learns which).
type PublicSeat struct {
	ID           string   `json:"id"`
	SectionID    string   `json:"sectionId"`
	Row          string   `json:"row"`
	Number       string   `json:"number"`
	X            *float64 `json:"x"`
	Y            *float64 `json:"y"`
	TicketTypeID *string  `json:"ticketTypeId"`
	Status       string   `json:"status"`
}

// SeatMapView is GET /v1/shows/{id}/seats.
type SeatMapView struct {
	ViewBox  []int         `json:"viewBox"`
	Sections []SeatSection `json:"sections"`
	Seats    []PublicSeat  `json:"seats"`
}

// ShowSeats returns the show's materialized seats with the sections they are in, all from the show's own
// snapshot (show_seat, show_section, show.seatmap_view_box; 01 §2.3): a later seat map import does not change it.
func (r *Repo) ShowSeats(ctx context.Context, showID string) (*SeatMapView, error) {
	v := SeatMapView{Sections: []SeatSection{}, Seats: []PublicSeat{}}
	err := r.pool.QueryRow(ctx, `SELECT s.seatmap_view_box FROM show s JOIN event e ON e.id = s.event_id
    WHERE s.id = $1 AND e.status <> 'DRAFT'`, showID).Scan(&v.ViewBox)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrShowNotFound
	}
	if err != nil {
		return nil, err
	}
	rows, err := r.pool.Query(ctx, `SELECT section_id::text, code, name, geometry, color, is_zone FROM show_section
    WHERE show_id = $1 ORDER BY sort_order, code`, showID)
	if err != nil {
		return nil, err
	}
	v.Sections, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (SeatSection, error) {
		var s SeatSection
		return s, row.Scan(&s.ID, &s.Code, &s.Name, &s.Geometry, &s.Color, &s.Zone)
	})
	if err != nil {
		return nil, err
	}
	rows, err = r.pool.Query(ctx, `SELECT id::text, section_id::text, row_label, seat_number, x::float8, y::float8,
      ticket_type_id::text, CASE WHEN status = 'available' THEN 'available' ELSE 'unavailable' END
    FROM show_seat WHERE show_id = $1 ORDER BY idx`, showID)
	if err != nil {
		return nil, err
	}
	v.Seats, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (PublicSeat, error) {
		var s PublicSeat
		return s, row.Scan(&s.ID, &s.SectionID, &s.Row, &s.Number, &s.X, &s.Y, &s.TicketTypeID, &s.Status)
	})
	if err != nil {
		return nil, err
	}
	return &v, nil
}
