package catalogadmin

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dticket/backend/internal/media"
	wrpg "github.com/dticket/backend/internal/wr/pg"
)

// Repo is the admin side of the catalog tables (spec 01 §1.2–§1.3, §5.3).
type Repo struct {
	pool      *pgxpool.Pool
	mediaBase string // MEDIA_PUBLIC_BASE_URL: cover URLs ("" = none)
}

func NewRepo(pool *pgxpool.Pool) *Repo { return &Repo{pool: pool} }

// WithMediaBase sets the public base URL of media keys (the CDN), for coverUrl.
func (r *Repo) WithMediaBase(base string) *Repo {
	r.mediaBase = base
	return r
}

// pgxQ is a pool or a transaction.
type pgxQ interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// TicketTypeView is one ticket type with its stock (GA counters; spec 01 §3.9).
type TicketTypeView struct {
	ID           string    `json:"id"`
	ShowID       string    `json:"showId"`
	SeqNo        int16     `json:"seqNo"`
	Code         string    `json:"code"`
	Name         string    `json:"name"`
	Description  string    `json:"description"`
	Price        int64     `json:"price"`
	Mode         string    `json:"mode"`
	Capacity     *int      `json:"capacity"`
	Held         int       `json:"held"`
	Sold         int       `json:"sold"`
	Available    *int      `json:"available"`
	MinPerOrder  int16     `json:"minPerOrder"`
	MaxPerOrder  int16     `json:"maxPerOrder"`
	SaleStartsAt time.Time `json:"saleStartsAt"`
	SaleEndsAt   time.Time `json:"saleEndsAt"`
	Status       string    `json:"status"`
	ZoneCode     *string   `json:"zoneCode"` // GA sold as a zone of the show's map (buyers pick the area)
}

type ShowView struct {
	ID                    string           `json:"id"`
	EventID               string           `json:"eventId"`
	VenueID               string           `json:"venueId"`
	VenueName             string           `json:"venueName"`
	Name                  *string          `json:"name"`
	StartsAt              time.Time        `json:"startsAt"`
	EndsAt                time.Time        `json:"endsAt"`
	Status                string           `json:"status"`
	MaxTicketsPerCustomer *int             `json:"maxTicketsPerCustomer"`
	RescheduledFrom       *time.Time       `json:"rescheduledFrom"`
	TicketTypes           []TicketTypeView `json:"ticketTypes"`
	// Sections: the show's seat map snapshot (empty until "Tạo ghế cho suất" / materialize)
	Sections       []ShowSectionView `json:"sections"`
	SeatmapViewBox []int32           `json:"seatmapViewBox"`
}

type EventView struct {
	ID                           string     `json:"id"`
	Slug                         string     `json:"slug"`
	Title                        string     `json:"title"`
	TitleEn                      *string    `json:"titleEn"`
	Summary                      string     `json:"summary"`
	DescriptionHTML              string     `json:"descriptionHtml"`
	CategoryID                   string     `json:"categoryId"`
	Tags                         []string   `json:"tags"`
	OrganizerName                string     `json:"organizerName"`
	AgeMin                       *int16     `json:"ageMin"`
	Status                       string     `json:"status"`
	IsListed                     bool       `json:"isListed"`
	SaleOpensAt                  *time.Time `json:"saleOpensAt"`
	FirstShowAt                  *time.Time `json:"firstShowAt"`
	LastShowEndsAt               *time.Time `json:"lastShowEndsAt"`
	ProvinceCode                 *string    `json:"provinceCode"`
	HoldTTLSeconds               int        `json:"holdTtlSeconds"`
	MaxTicketsPerCustomerPerShow int        `json:"maxTicketsPerCustomerPerShow"`
	PublishedAt                  *time.Time `json:"publishedAt"`
	CancelledAt                  *time.Time `json:"cancelledAt"`
	CancelReason                 *string    `json:"cancelReason"`
	SaleStoppedAt                *time.Time `json:"saleStoppedAt"` // staff stopped the sale ("Hết vé"); status is SOLD_OUT
	CoverMediaID                 *string    `json:"coverMediaId"`
	CoverURL                     *string    `json:"coverUrl"`
	CoverSrcset                  *string    `json:"coverSrcset"`
	coverVariants                []byte
	CreatedAt                    time.Time  `json:"createdAt"`
	UpdatedAt                    time.Time  `json:"updatedAt"`
	Shows                        []ShowView `json:"shows"`
}

type EventListItem struct {
	ID          string     `json:"id"`
	Slug        string     `json:"slug"`
	Title       string     `json:"title"`
	Status      string     `json:"status"`
	SaleOpensAt *time.Time `json:"saleOpensAt"`
	FirstShowAt *time.Time `json:"firstShowAt"`
	ShowCount   int        `json:"showCount"`
	CoverURL    *string    `json:"coverUrl"` // the smallest variant (list thumbnail)
	Capacity    int64      `json:"capacity"`
	Sold        int64      `json:"sold"`
	UpdatedAt   time.Time  `json:"updatedAt"`
}

type Option struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	ProvinceCode *string `json:"provinceCode,omitempty"`
	// venues only: the live seat map (0 seats = none, a standing / GA venue)
	Seats    *int `json:"seats,omitempty"`
	Sections *int `json:"sections,omitempty"`
	Zones    *int `json:"zones,omitempty"` // zone sections (areas sold by quantity)
}

// ShowSectionView is one section of a show's seat snapshot (show_section) with its seats and the ticket types
// they are priced as (empty = not assigned yet, the seats are blocked).
type ShowSectionView struct {
	Code        string   `json:"code"`
	Name        string   `json:"name"`
	Color       *string  `json:"color"`
	Geometry    *string  `json:"geometry"` // SVG path data (validated on import), in the show's seatmapViewBox
	Zone        bool     `json:"zone"` // an area sold by quantity (no seats); TicketTypes = the type selling it
	Seats       int      `json:"seats"`
	Assigned    int      `json:"assigned"`
	TicketTypes []string `json:"ticketTypes"`
}

var errNotFound = errors.New("not found")

const eventCols = `id::text, slug, title, title_en, summary, description_html, category_id::text, tags, organizer_name, age_min,
  status::text, is_listed, sale_opens_at, first_show_at, last_show_ends_at, province_code, hold_ttl_seconds,
  max_tickets_per_customer_per_show, published_at, cancelled_at, cancel_reason, created_at, updated_at, cover_media_id::text,
  (SELECT m.variants FROM media_asset m WHERE m.id = event.cover_media_id AND m.status = 'READY'), sale_stopped_at`

func scanEvent(row pgx.Row) (EventView, error) {
	var e EventView
	err := row.Scan(&e.ID, &e.Slug, &e.Title, &e.TitleEn, &e.Summary, &e.DescriptionHTML, &e.CategoryID, &e.Tags,
		&e.OrganizerName, &e.AgeMin, &e.Status, &e.IsListed, &e.SaleOpensAt, &e.FirstShowAt, &e.LastShowEndsAt,
		&e.ProvinceCode, &e.HoldTTLSeconds, &e.MaxTicketsPerCustomerPerShow, &e.PublishedAt, &e.CancelledAt,
		&e.CancelReason, &e.CreatedAt, &e.UpdatedAt, &e.CoverMediaID, &e.coverVariants, &e.SaleStoppedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return e, errNotFound
	}
	if e.Tags == nil {
		e.Tags = []string{}
	}
	return e, err
}

// A ticket type keeps its counters either in ticket_type (1 bucket) or in ticket_type_bucket (inventory_buckets > 1,
// the ticket_type columns then stay 0), so the true count is the sum of both. Valid in a query "FROM ticket_type".
const (
	ttHeld = `(held_count + coalesce((SELECT sum(b.held_count) FROM ticket_type_bucket b WHERE b.ticket_type_id = ticket_type.id), 0))::int`
	ttSold = `(sold_count + coalesce((SELECT sum(b.sold_count) FROM ticket_type_bucket b WHERE b.ticket_type_id = ticket_type.id), 0))::int`
)

const ttCols = `id::text, show_id::text, seq_no, code, name, description, price, mode::text, capacity, ` + ttHeld + `, ` + ttSold + `,
  min_per_order, max_per_order, sale_starts_at, sale_ends_at, status, zone_code`

func scanTT(row pgx.Row) (TicketTypeView, error) {
	var t TicketTypeView
	err := row.Scan(&t.ID, &t.ShowID, &t.SeqNo, &t.Code, &t.Name, &t.Description, &t.Price, &t.Mode, &t.Capacity,
		&t.Held, &t.Sold, &t.MinPerOrder, &t.MaxPerOrder, &t.SaleStartsAt, &t.SaleEndsAt, &t.Status, &t.ZoneCode)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, errNotFound
	}
	if t.Capacity != nil {
		a := *t.Capacity - t.Held - t.Sold
		t.Available = &a
	}
	return t, err
}

const showCols = `s.id::text, s.event_id::text, s.venue_id::text, v.name, s.name, s.starts_at, s.ends_at, s.status::text,
  s.max_tickets_per_customer, s.rescheduled_from, s.seatmap_view_box`

func scanShow(row pgx.Row) (ShowView, error) {
	var s ShowView
	err := row.Scan(&s.ID, &s.EventID, &s.VenueID, &s.VenueName, &s.Name, &s.StartsAt, &s.EndsAt, &s.Status,
		&s.MaxTicketsPerCustomer, &s.RescheduledFrom, &s.SeatmapViewBox)
	if errors.Is(err, pgx.ErrNoRows) {
		return s, errNotFound
	}
	s.TicketTypes = []TicketTypeView{}
	s.Sections = []ShowSectionView{}
	return s, err
}

// Event reads one event with its shows and ticket types.
func (r *Repo) Event(ctx context.Context, db pgxQ, id string) (EventView, error) {
	e, err := scanEvent(db.QueryRow(ctx, `SELECT `+eventCols+` FROM event WHERE id = $1`, id))
	if err != nil {
		return e, err
	}
	e.CoverURL, e.CoverSrcset = media.URLs(r.mediaBase, media.ParseVariants(e.coverVariants))
	rows, err := db.Query(ctx, `SELECT `+showCols+` FROM show s JOIN venue v ON v.id = s.venue_id
     WHERE s.event_id = $1 ORDER BY s.starts_at, s.id`, id)
	if err != nil {
		return e, err
	}
	e.Shows = []ShowView{}
	idx := map[string]int{}
	for rows.Next() {
		s, err := scanShow(rows)
		if err != nil {
			rows.Close()
			return e, err
		}
		idx[s.ID] = len(e.Shows)
		e.Shows = append(e.Shows, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return e, err
	}
	trows, err := db.Query(ctx, `SELECT `+ttCols+` FROM ticket_type WHERE show_id IN (SELECT id FROM show WHERE event_id = $1)
     ORDER BY show_id, sort_order, seq_no`, id)
	if err != nil {
		return e, err
	}
	defer trows.Close()
	for trows.Next() {
		t, err := scanTT(trows)
		if err != nil {
			return e, err
		}
		if i, ok := idx[t.ShowID]; ok {
			e.Shows[i].TicketTypes = append(e.Shows[i].TicketTypes, t)
		}
	}
	trows.Close()
	if err := trows.Err(); err != nil {
		return e, err
	}
	srows, err := db.Query(ctx, `SELECT ss.show_id::text, coalesce(ss.code, ''), ss.name, ss.color, ss.geometry, ss.is_zone,
       count(sh.id)::int, count(sh.ticket_type_id)::int,
       CASE WHEN ss.is_zone
         THEN coalesce((SELECT array_agg(z.code ORDER BY z.code) FROM ticket_type z WHERE z.show_id = ss.show_id AND z.zone_code = ss.code), '{}')
         ELSE coalesce(array_agg(DISTINCT tt.code ORDER BY tt.code) FILTER (WHERE tt.code IS NOT NULL), '{}') END
     FROM show_section ss
     JOIN show s ON s.id = ss.show_id
     LEFT JOIN show_seat sh ON sh.show_id = ss.show_id AND sh.section_id = ss.section_id
     LEFT JOIN ticket_type tt ON tt.id = sh.ticket_type_id
     WHERE s.event_id = $1
     GROUP BY ss.show_id, ss.section_id, ss.code, ss.name, ss.color, ss.geometry, ss.is_zone, ss.sort_order
     ORDER BY ss.show_id, ss.sort_order, ss.code`, id)
	if err != nil {
		return e, err
	}
	defer srows.Close()
	for srows.Next() {
		var showID string
		var sec ShowSectionView
		if err := srows.Scan(&showID, &sec.Code, &sec.Name, &sec.Color, &sec.Geometry, &sec.Zone, &sec.Seats, &sec.Assigned, &sec.TicketTypes); err != nil {
			return e, err
		}
		if i, ok := idx[showID]; ok {
			e.Shows[i].Sections = append(e.Shows[i].Sections, sec)
		}
	}
	return e, srows.Err()
}

func (r *Repo) List(ctx context.Context, status *string) ([]EventListItem, error) {
	rows, err := r.pool.Query(ctx, `SELECT e.id::text, e.slug, e.title, e.status::text, e.sale_opens_at, e.first_show_at,
       (SELECT count(*) FROM show s WHERE s.event_id = e.id)::int,
       coalesce((SELECT sum(tt.capacity) FROM ticket_type tt JOIN show s ON s.id = tt.show_id WHERE s.event_id = e.id), 0)::bigint,
       coalesce((SELECT sum(tt.sold_count + coalesce((SELECT sum(b.sold_count) FROM ticket_type_bucket b WHERE b.ticket_type_id = tt.id), 0)) FROM ticket_type tt JOIN show s ON s.id = tt.show_id WHERE s.event_id = e.id), 0)::bigint,
       e.updated_at, (SELECT m.variants FROM media_asset m WHERE m.id = e.cover_media_id AND m.status = 'READY')
     FROM event e WHERE ($1::text IS NULL OR e.status::text = $1) ORDER BY e.updated_at DESC LIMIT 500`, status)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []EventListItem{}
	for rows.Next() {
		var x EventListItem
		var variants []byte
		if err := rows.Scan(&x.ID, &x.Slug, &x.Title, &x.Status, &x.SaleOpensAt, &x.FirstShowAt, &x.ShowCount, &x.Capacity,
			&x.Sold, &x.UpdatedAt, &variants); err != nil {
			return nil, err
		}
		x.CoverURL = media.ThumbURL(r.mediaBase, media.ParseVariants(variants))
		out = append(out, x)
	}
	return out, rows.Err()
}

func (r *Repo) Options(ctx context.Context) (cats, venues []Option, err error) {
	cats, venues = []Option{}, []Option{}
	rows, err := r.pool.Query(ctx, `SELECT id::text, name FROM category ORDER BY name`)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var o Option
		if err := rows.Scan(&o.ID, &o.Name); err != nil {
			rows.Close()
			return nil, nil, err
		}
		cats = append(cats, o)
	}
	rows.Close()
	rows, err = r.pool.Query(ctx, `SELECT v.id::text, v.name, v.province_code,
       (SELECT count(*) FROM seat s WHERE s.venue_id = v.id AND NOT s.is_deleted)::int,
       (SELECT count(DISTINCT s.section_id) FROM seat s WHERE s.venue_id = v.id AND NOT s.is_deleted)::int,
       (SELECT count(*) FROM venue_section vs WHERE vs.venue_id = v.id AND vs.is_zone)::int
     FROM venue v ORDER BY v.name`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		o := Option{Seats: new(int), Sections: new(int), Zones: new(int)}
		if err := rows.Scan(&o.ID, &o.Name, &o.ProvinceCode, o.Seats, o.Sections, o.Zones); err != nil {
			return nil, nil, err
		}
		venues = append(venues, o)
	}
	return cats, venues, rows.Err()
}

// tx runs fn in one transaction.
func (r *Repo) tx(ctx context.Context, fn func(pgx.Tx) error) error {
	t, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = t.Rollback(ctx) }()
	if err := fn(t); err != nil {
		return err
	}
	return t.Commit(ctx)
}

// adminLockTimeout bounds every lock wait of an admin write that locks an event (then show, ticket type …):
// buyers hold event / show FOR SHARE (catalog.LockForSale), and a queued FOR UPDATE blocks every new buyer
// behind it. On 55P03 the handler answers 503 ADMIN_BUSY_RETRY with Retry-After: 2.
const adminLockTimeout = "5s"

// lockEvent: SELECT … FOR UPDATE of the event (serialises admin writes of one event). It first sets the tx's
// lock_timeout (adminLockTimeout) for this and every later lock of the tx (show, ticket type, buckets, seats).
// lock_timeout is per lock wait: an admin write queued behind another one first waits for that one's tuple
// lock, then (once it gets it) again for the buyers, so N queued admin writes could wait up to N × 5 s. The
// event lock statement therefore also runs under statement_timeout = adminLockTimeout (57014 is the same 503),
// and the tx's previous statement_timeout is put back right after it.
func lockEvent(ctx context.Context, t pgx.Tx, id string) (status string, err error) {
	// Separate statements: read the old value first, then set (a select list's evaluation order is not a contract).
	var prev string
	if err = t.QueryRow(ctx, `SELECT current_setting('statement_timeout')`).Scan(&prev); err != nil {
		return "", err
	}
	if _, err = t.Exec(ctx, `SELECT set_config('lock_timeout', $1, true), set_config('statement_timeout', $1, true)`,
		adminLockTimeout); err != nil {
		return "", err
	}
	err = t.QueryRow(ctx, `SELECT status::text FROM event WHERE id = $1 FOR UPDATE`, id).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", errNotFound
	}
	if err != nil {
		return "", err
	}
	if _, err = t.Exec(ctx, `SELECT set_config('statement_timeout', $1, true)`, prev); err != nil {
		return "", err
	}
	return status, nil
}

// syncEventDates keeps first_show_at / last_show_ends_at / province_code in line with the scheduled shows.
func syncEventDates(ctx context.Context, t pgx.Tx, eventID string) error {
	_, err := t.Exec(ctx, `UPDATE event e SET
       first_show_at = (SELECT min(starts_at) FROM show WHERE event_id = e.id AND status = 'SCHEDULED'),
       last_show_ends_at = (SELECT max(ends_at) FROM show WHERE event_id = e.id AND status = 'SCHEDULED'),
       province_code = (SELECT v.province_code FROM show s JOIN venue v ON v.id = s.venue_id
                         WHERE s.event_id = e.id AND s.status = 'SCHEDULED' ORDER BY s.starts_at LIMIT 1),
       updated_at = now()
     WHERE e.id = $1`, eventID)
	return err
}

func audit(ctx context.Context, t pgx.Tx, actor, action, target string, details any) error {
	b, err := json.Marshal(details)
	if err != nil {
		return err
	}
	_, err = t.Exec(ctx, `INSERT INTO audit_log (id, actor, action, target, details) VALUES ($1,$2,$3,$4,$5)`,
		uuid.NewString(), actor, action, target, string(b))
	return err
}

func outbox(ctx context.Context, t pgx.Tx, aggregate, typ string, payload any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = t.Exec(ctx, `INSERT INTO outbox (id, aggregate, type, payload) VALUES ($1,$2,$3,$4)`,
		uuid.NewString(), aggregate, typ, string(b))
	return err
}

// endGate ends the event's waiting-room session in the transaction that cancels (or ends) the event: the same
// PG write as the waiting-room admin's OFF (state ENDED, which the controller applies to Redis), audited
// WR_GATE_OFF with the reason. No session: nothing. Atomic with the status change, so no retry is needed.
func endGate(ctx context.Context, t pgx.Tx, actor, eventID, reason string) error {
	ids, err := wrpg.EndEventSessions(ctx, t, eventID)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := audit(ctx, t, actor, "WR_GATE_OFF", eventID, map[string]any{"sessionId": id, "to": "ENDED", "reason": reason}); err != nil {
			return err
		}
	}
	return nil
}
