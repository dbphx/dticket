// Package catalogadmin is the staff API for event management (spec 01 §1.3, §5.3): events, shows and ticket
// types (GA and SEATED), with the event lifecycle DRAFT → PUBLISHED → ON_SALE → … → CANCELLED, and seat maps
// (JSON import per venue, materialize, assign: seats.go). Venues, media and RBAC permissions are later work
// (spec 04 §4.8).
//
// Every write: staff auth (adapters.StaffAuth: mock X-Dev-Staff only in dev, real = 401 until spec 04),
// application/json only (415), input that Postgres can store (400), one transaction that locks the event
// row first, an audit_log row with the staff id. The stock (capacity, buckets, held / sold, a show's seats) is
// commerce's, behind InventoryAdmin (inventory.go): capacity changes keep held + sold ≤ capacity on commerce's
// side (spec 07 §1). Cover images: media.go (01 §1.6); slugs and their history:
// slug.go (01 §1.5).
package catalogadmin

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/dticket/backend/internal/htmlsafe"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	commercev1 "github.com/dticket/backend/gen/dticket/commerce/v1"
	commonv1 "github.com/dticket/backend/gen/dticket/common/v1"
	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/media"
	"github.com/dticket/backend/internal/wr/adapters"
)

type Module struct {
	repo  *Repo
	staff adapters.StaffAuth
	log   *slog.Logger
	media *media.Service // nil: the /v1/admin/media routes answer 503 MEDIA_UNAVAILABLE
	// inv: commerce's inventory (inventory.go, INVENTORY_ADMIN); nil: stock writes answer 503, pages degraded
	inv InventoryAdmin
	// sale: commerce's SaleStateService (salestate.go); nil: stop / resume / cancel answer 503
	sale commercev1.SaleStateServiceClient
	// control: commerce's SaleControlService, pushed each snapshot after the commit (salestate.go); nil: the
	// snapshots reach commerce through Kafka only
	control commercev1.SaleControlServiceClient
}

var _ api.Module = (*Module)(nil)

func New(repo *Repo, staff adapters.StaffAuth, log *slog.Logger) *Module {
	if log == nil {
		log = slog.Default()
	}
	return &Module{repo: repo, staff: staff, log: log}
}

// WithMedia enables the cover upload routes (S3 configured).
func (m *Module) WithMedia(s *media.Service) *Module {
	m.media = s
	return m
}

// apiErr is a rendered error.
type apiErr struct {
	status  int
	code    string
	msg     string
	details any
	retry   string // Retry-After seconds ("" = none)
}

func (e *apiErr) Error() string { return e.code }

func fail(status int, code, msg string, details any) *apiErr {
	return &apiErr{status: status, code: code, msg: msg, details: details}
}

var (
	errEventNotFound = fail(404, "EVENT_NOT_FOUND", "Event not found.", nil)
	errShowNotFound  = fail(404, "SHOW_NOT_FOUND", "Show not found.", nil)
	errTTNotFound    = fail(404, "TICKET_TYPE_NOT_FOUND", "Ticket type not found.", nil)
)

func notEditable(status string) *apiErr {
	return fail(409, "EVENT_NOT_EDITABLE", "This event can no longer be changed.", map[string]any{"status": status})
}

func badTransition(from, to string) *apiErr {
	return fail(409, "INVALID_STATE_TRANSITION", "This status change is not allowed.", map[string]any{"from": from, "to": to})
}

type handler func(ctx context.Context, r *http.Request, staff string, body *in) (int, any, error)

// route wraps a handler: staff auth, JSON body (writes), validation issues, error rendering.
func (m *Module) route(write bool, h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		staff, err := m.staff.Verify(r.Context(), r.Header)
		if err != nil {
			api.RenderError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "Staff authentication required.", nil)
			return
		}
		body := newIn(map[string]any{})
		if write {
			if b, aerr := readBody(r); aerr != nil {
				m.render(w, aerr)
				return
			} else if b != nil {
				body = newIn(b)
			}
		}
		ctx, pushes := withPushes(r.Context())
		status, v, err := h(ctx, r, staff, body)
		if err == nil && len(body.issues) > 0 {
			err = fail(400, "VALIDATION_FAILED", "Invalid request.", map[string]any{"issues": body.issues})
		}
		if err != nil {
			m.render(w, err)
			return
		}
		// committed: commerce gets the new snapshots now (Kafka is the backstop), then the stock is read
		pending := m.push(ctx, pushes.ids)
		v = m.fillInventory(ctx, v)
		if pending && status != http.StatusNoContent {
			v = withPending(v)
		}
		w.Header().Set("Cache-Control", "no-store")
		if status == http.StatusNoContent {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
}

// readBody: nil for an empty body; a JSON object otherwise; anything not application/json is 415.
func readBody(r *http.Request) (map[string]any, *apiErr) {
	ct := r.Header.Get("Content-Type")
	if ct == "" && r.ContentLength == 0 {
		return nil, nil
	}
	if mt, _, err := mime.ParseMediaType(ct); err != nil || mt != "application/json" {
		return nil, fail(415, "UNSUPPORTED_MEDIA_TYPE", "Admin writes take application/json.", nil)
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 256<<10))
	if err != nil {
		return nil, fail(400, "VALIDATION_FAILED", "Unreadable body.", nil)
	}
	if strings.TrimSpace(string(raw)) == "" {
		return nil, nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fail(400, "VALIDATION_FAILED", "The body must be a JSON object.", nil)
	}
	return m, nil
}

func (m *Module) render(w http.ResponseWriter, err error) {
	var ae *apiErr
	if errors.As(err, &ae) {
		if ae.retry != "" {
			w.Header().Set("Retry-After", ae.retry)
		}
		api.RenderError(w, ae.status, ae.code, ae.msg, ae.details)
		return
	}
	var me *media.Error
	if errors.As(err, &me) {
		api.RenderError(w, me.Status, me.Code, me.Msg, me.Details)
		return
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		switch pe.Code {
		case "23514", "22001", "22003", "22007", "22008":
			api.RenderError(w, 400, "VALIDATION_FAILED", "Invalid request.", map[string]any{"constraint": pe.ConstraintName})
			return
		case "23503":
			api.RenderError(w, 400, "VALIDATION_FAILED", "A referenced record does not exist.", map[string]any{"constraint": pe.ConstraintName})
			return
		case "55P03", "57014": // lock_timeout (lockEvent) / statement timeout: buyers hold the event or show
			w.Header().Set("Retry-After", "2")
			api.RenderError(w, 503, "ADMIN_BUSY_RETRY", "The event is busy with buyers, try again in a few seconds.", nil)
			return
		}
	}
	m.log.Error("catalog admin failed", "err", err.Error())
	api.RenderError(w, 500, "INTERNAL", "Internal error.", nil)
}

func (m *Module) Mount(r chi.Router) {
	r.Get("/v1/admin/catalog/options", m.route(false, m.options))
	r.Get("/v1/admin/events", m.route(false, m.list))
	r.Post("/v1/admin/events", m.route(true, m.createEvent))
	r.Get("/v1/admin/events/{id}", m.route(false, m.getEvent))
	r.Patch("/v1/admin/events/{id}", m.route(true, m.patchEvent))
	r.Post("/v1/admin/events/{id}/publish", m.route(true, m.publish))
	r.Post("/v1/admin/events/{id}/start-sale", m.route(true, m.startSale))
	r.Post("/v1/admin/events/{id}/stop-sale", m.route(true, m.stopSale))
	r.Post("/v1/admin/events/{id}/resume-sale", m.route(true, m.resumeSale))
	r.Post("/v1/admin/events/{id}/cancel", m.route(true, m.cancelEvent))
	r.Post("/v1/admin/events/{id}/shows", m.route(true, m.createShow))
	r.Patch("/v1/admin/shows/{id}", m.route(true, m.patchShow))
	r.Post("/v1/admin/shows/{id}/cancel", m.route(true, m.cancelShow))
	r.Post("/v1/admin/shows/{id}/ticket-types", m.route(true, m.createTT))
	r.Patch("/v1/admin/ticket-types/{id}", m.route(true, m.patchTT))
	r.Delete("/v1/admin/ticket-types/{id}", m.route(true, m.deleteTT))
	// seat maps (seats.go); the PUT reads its own body (a file up to 2 MB, not a 256 KB JSON object)
	r.Post("/v1/admin/venues", m.route(true, m.createVenue))
	r.Patch("/v1/admin/venues/{id}", m.route(true, m.patchVenue))
	r.Get("/v1/admin/venues/{id}/seatmap", m.route(false, m.getSeatMap))
	r.Put("/v1/admin/venues/{id}/seatmap", m.route(false, m.putSeatMap))
	r.Post("/v1/admin/shows/{id}/seats/materialize", m.route(true, m.materialize))
	r.Post("/v1/admin/shows/{id}/seats/assign", m.route(true, m.assignSeats))
	// cover images (media.go): presigned PUT to the object store, then processing by the media.process job
	r.Post("/v1/admin/media/presign", m.route(true, m.presignMedia))
	r.Post("/v1/admin/media/{id}/complete", m.route(true, m.completeMedia))
	r.Get("/v1/admin/media/{id}", m.route(false, m.getMedia))
	// ticket e-mails: the notification service (internal/notification/admin, plan services-split Task 6);
	// checkout risk flags: commerce (internal/commerce/commercehttp, Task 11)
}

func pathID(r *http.Request, notFound *apiErr) (string, error) {
	id := chi.URLParam(r, "id")
	if !uuidRe.MatchString(id) {
		return "", notFound
	}
	return strings.ToLower(id), nil
}

// ---------- reads ----------

func (m *Module) options(ctx context.Context, _ *http.Request, _ string, _ *in) (int, any, error) {
	cats, venues, err := m.repo.Options(ctx)
	return 200, map[string]any{"categories": cats, "venues": venues}, err
}

var eventStatuses = []string{"DRAFT", "PUBLISHED", "ON_SALE", "SOLD_OUT", "ENDED", "CANCELLED"}

func (m *Module) list(ctx context.Context, r *http.Request, _ string, _ *in) (int, any, error) {
	var status *string
	if s := r.URL.Query().Get("status"); s != "" {
		ok := false
		for _, v := range eventStatuses {
			ok = ok || v == s
		}
		if !ok {
			return 0, nil, fail(400, "VALIDATION_FAILED", "Unknown status filter.", map[string]any{"status": s})
		}
		status = &s
	}
	items, err := m.repo.List(ctx, status)
	return 200, eventList{Items: items}, err
}

func (m *Module) getEvent(ctx context.Context, r *http.Request, _ string, _ *in) (int, any, error) {
	id, err := pathID(r, errEventNotFound)
	if err != nil {
		return 0, nil, err
	}
	e, err := m.repo.Event(ctx, m.repo.pool, id)
	if errors.Is(err, errNotFound) {
		return 0, nil, errEventNotFound
	}
	return 200, e, err
}

// ---------- events ----------

// eventFields reads the editable event fields (create: required ones required).
type eventFields struct {
	slug, title, titleEn, summary, desc, category, organizer *string
	cover                                                    *string
	tags                                                     []string
	tagsSet                                                  bool
	ageMin, holdTTL, maxPerShow                              *int64
	isListed                                                 *bool
	saleOpensAt                                              *time.Time
}

var eventKeys = []string{"slug", "title", "titleEn", "summary", "descriptionHtml", "categoryId", "tags", "organizerName",
	"ageMin", "isListed", "saleOpensAt", "holdTtlSeconds", "maxTicketsPerCustomerPerShow", "coverMediaId"}

func readEvent(b *in, create bool) eventFields {
	b.only(eventKeys...)
	var f eventFields
	f.slug, _ = b.match("slug", slugRe, create, 120)
	f.title, _ = b.str("title", create, false, 3, 200)
	f.titleEn, _ = b.str("titleEn", false, true, 3, 200)
	f.summary, _ = b.str("summary", false, false, 0, 500)
	f.desc, _ = b.str("descriptionHtml", false, false, 0, 50_000)
	if f.desc != nil { // stored only after the allowlist (spec 01 §1.2)
		clean := htmlsafe.Description(*f.desc)
		f.desc = &clean
	}
	f.category, _ = b.id("categoryId", create)
	f.organizer, _ = b.str("organizerName", create, false, 1, 200)
	f.tags, f.tagsSet = b.tags("tags")
	f.ageMin, _ = b.int("ageMin", false, true, 0, 21)
	f.isListed, _ = b.boolean("isListed")
	f.saleOpensAt, _ = b.time("saleOpensAt", false, true)
	f.holdTTL, _ = b.int("holdTtlSeconds", false, false, 120, 1800)
	f.maxPerShow, _ = b.int("maxTicketsPerCustomerPerShow", false, false, 1, 100)
	f.cover, _ = b.nullableID("coverMediaId")
	return f
}

func isUniqueOn(err error, constraint string) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505" && (constraint == "" || pe.ConstraintName == constraint)
}

func (m *Module) createEvent(ctx context.Context, _ *http.Request, staff string, b *in) (int, any, error) {
	f := readEvent(b, true)
	if len(b.issues) > 0 {
		return 0, nil, nil
	}
	id := uuid.Must(uuid.NewV7()).String()
	tags := f.tags
	if tags == nil {
		tags = []string{}
	}
	var out EventView
	err := m.repo.tx(ctx, func(t pgx.Tx) error {
		if err := claimSlug(ctx, t, id, *f.slug); err != nil {
			return err
		}
		if f.cover != nil {
			if err := checkCover(ctx, t, *f.cover); err != nil {
				return err
			}
		}
		_, err := t.Exec(ctx, `INSERT INTO event (id, slug, title, title_en, summary, description_html, category_id, tags,
         organizer_name, age_min, is_listed, sale_opens_at, hold_ttl_seconds, max_tickets_per_customer_per_show, cover_media_id,
         state_version)
       VALUES ($1,$2,$3,$4,coalesce($5,''),coalesce($6,''),$7,$8,$9,$10,coalesce($11,true),$12,coalesce($13,600),coalesce($14,10),$15,0)`,
			id, f.slug, f.title, f.titleEn, f.summary, f.desc, f.category, tags, f.organizer, f.ageMin, f.isListed,
			f.saleOpensAt, f.holdTTL, f.maxPerShow, f.cover)
		if isUniqueOn(err, "") {
			return fail(409, "SLUG_TAKEN", "This slug is already used.", map[string]any{"slug": *f.slug})
		}
		if err != nil {
			return err
		}
		if err := audit(ctx, t, staff, "CATALOG_EVENT_CREATE", id, map[string]any{"slug": *f.slug}); err != nil {
			return err
		}
		if err := emitState(ctx, t, id); err != nil { // the first snapshot: version 1
			return err
		}
		out, err = m.repo.Event(ctx, t, id)
		return err
	})
	return 201, out, err
}

// patchEvent edits content. ENDED: content (and the cover) only; CANCELLED: nothing. The slug (the public URL)
// changes in DRAFT freely and once published with its old value kept in event_slug_history, so the old URL
// answers 301 (01 §1.5, slug.go). A published event keeps a cover (publish requires one, 01 §1.3).
func (m *Module) patchEvent(ctx context.Context, r *http.Request, staff string, b *in) (int, any, error) {
	id, err := pathID(r, errEventNotFound)
	if err != nil {
		return 0, nil, err
	}
	f := readEvent(b, false)
	if len(b.issues) > 0 {
		return 0, nil, nil
	}
	var out EventView
	err = m.repo.tx(ctx, func(t pgx.Tx) error {
		status, err := lockEvent(ctx, t, id)
		if errors.Is(err, errNotFound) {
			return errEventNotFound
		}
		if err != nil {
			return err
		}
		if status == "CANCELLED" {
			return notEditable(status)
		}
		if status == "ENDED" {
			for k := range b.set {
				if k != "title" && k != "titleEn" && k != "summary" && k != "descriptionHtml" && k != "tags" && k != "coverMediaId" {
					return notEditable(status)
				}
			}
		}
		before, err := snapshot(ctx, t, "event", id)
		if err != nil {
			return err
		}
		if b.set["slug"] {
			current, _ := before["slug"].(string)
			if *f.slug == current {
				delete(b.set, "slug")
			} else if err := renameSlug(ctx, t, id, status, current, *f.slug); err != nil {
				return err
			}
		}
		if b.set["coverMediaId"] {
			if f.cover == nil && status != "DRAFT" {
				return fail(422, "COVER_REQUIRED", "A published event keeps a cover image.", map[string]any{"status": status})
			}
			if f.cover != nil {
				if err := checkCover(ctx, t, *f.cover); err != nil {
					return err
				}
			}
		}
		sets, args := []string{}, []any{id}
		add := func(key, col string, v any) {
			if b.set[key] {
				args = append(args, v)
				sets = append(sets, col+" = $"+itoa(len(args)))
			}
		}
		add("slug", "slug", f.slug)
		add("title", "title", f.title)
		add("titleEn", "title_en", f.titleEn)
		add("summary", "summary", f.summary)
		add("descriptionHtml", "description_html", f.desc)
		add("categoryId", "category_id", f.category)
		add("tags", "tags", f.tags)
		add("organizerName", "organizer_name", f.organizer)
		add("ageMin", "age_min", f.ageMin)
		add("isListed", "is_listed", f.isListed)
		add("saleOpensAt", "sale_opens_at", f.saleOpensAt)
		add("holdTtlSeconds", "hold_ttl_seconds", f.holdTTL)
		add("maxTicketsPerCustomerPerShow", "max_tickets_per_customer_per_show", f.maxPerShow)
		add("coverMediaId", "cover_media_id", f.cover)
		if len(sets) > 0 {
			_, err = t.Exec(ctx, `UPDATE event SET `+strings.Join(sets, ", ")+`, updated_at = now() WHERE id = $1`, args...)
			if isUniqueOn(err, "") {
				return fail(409, "SLUG_TAKEN", "This slug is already used.", nil)
			}
			if err != nil {
				return err
			}
			if err := auditChange(ctx, t, staff, "CATALOG_EVENT_UPDATE", "event", id, before); err != nil {
				return err
			}
		}
		if err := emitState(ctx, t, id); err != nil {
			return err
		}
		out, err = m.repo.Event(ctx, t, id)
		return err
	})
	return 200, out, err
}

// transition moves an event between lifecycle states (spec 01 §1.3) after extra(t, id) passes. command
// (stop / resume / cancel; nil for the others) is commerce's sale state command: it runs first, under the
// event's saleLock and after the same status check outside the transaction, and catalog's transaction runs
// only once it succeeded (salestate.go). Once the command committed, catalog's transaction runs detached from
// the request (afterCommand): a client that goes away in between must not leave commerce stopped / cancelled
// while catalog still sells (the drift check is the backstop for what still fails). extra gets the
// transaction's context.
func (m *Module) transition(ctx context.Context, r *http.Request, staff, to, action string, from []string,
	command func(ctx context.Context, id string) error, extra func(ctx context.Context, t pgx.Tx, id string) error) (int, any, error) {
	id, err := pathID(r, errEventNotFound)
	if err != nil {
		return 0, nil, err
	}
	allowed := func(status string) bool {
		for _, s := range from {
			if s == status {
				return true
			}
		}
		return false
	}
	if command != nil {
		release, err := m.repo.saleLock(ctx, id)
		if err != nil {
			return 0, nil, err
		}
		defer release()
		status, _, err := m.repo.eventStatus(ctx, id)
		if err != nil {
			return 0, nil, err
		}
		if !allowed(status) {
			return 0, nil, badTransition(status, to)
		}
		if err := command(ctx, id); err != nil {
			return 0, nil, err
		}
		var cancel context.CancelFunc
		ctx, cancel = afterCommand(ctx)
		defer cancel()
	}
	var out EventView
	err = m.repo.tx(ctx, func(t pgx.Tx) error {
		status, err := lockEvent(ctx, t, id)
		if errors.Is(err, errNotFound) {
			return errEventNotFound
		}
		if err != nil {
			return err
		}
		if !allowed(status) {
			return badTransition(status, to)
		}
		if err := extra(ctx, t, id); err != nil {
			return err
		}
		if err := audit(ctx, t, staff, action, id, map[string]any{"from": status, "to": to}); err != nil {
			return err
		}
		if err := emitState(ctx, t, id); err != nil {
			return err
		}
		out, err = m.repo.Event(ctx, t, id)
		return err
	})
	return 200, out, err
}

func (m *Module) publish(ctx context.Context, r *http.Request, staff string, b *in) (int, any, error) {
	b.only()
	id, err := pathID(r, errEventNotFound)
	if err != nil {
		return 0, nil, err
	}
	// the seats of the event's shows are commerce's: read before the transaction (only staff change them)
	gaps, err := m.seatPublishGaps(ctx, id)
	if err != nil {
		return 0, nil, err
	}
	return m.transition(ctx, r, staff, "PUBLISHED", "CATALOG_EVENT_PUBLISH", []string{"DRAFT"}, nil, func(ctx context.Context, t pgx.Tx, id string) error {
		var shows, tts int
		var opens *time.Time
		var cover bool
		if err := t.QueryRow(ctx, `SELECT
           (SELECT count(*) FROM show WHERE event_id = $1 AND status = 'SCHEDULED'),
           (SELECT count(*) FROM ticket_type tt JOIN show s ON s.id = tt.show_id
             WHERE s.event_id = $1 AND s.status = 'SCHEDULED' AND tt.status = 'ACTIVE'),
           (SELECT sale_opens_at FROM event WHERE id = $1),
           EXISTS (SELECT 1 FROM event e JOIN media_asset m ON m.id = e.cover_media_id
             WHERE e.id = $1 AND m.status = 'READY')`, id).Scan(&shows, &tts, &opens, &cover); err != nil {
			return err
		}
		missing := []string{}
		if shows == 0 {
			missing = append(missing, "SCHEDULED_SHOW")
		}
		if tts == 0 {
			missing = append(missing, "ACTIVE_TICKET_TYPE")
		}
		if opens == nil {
			missing = append(missing, "SALE_OPENS_AT")
		}
		if !cover {
			missing = append(missing, "COVER")
		}
		missing = append(missing, gaps...)
		if len(missing) > 0 {
			return fail(409, "PUBLISH_PRECONDITION", "The event is not ready to publish.", map[string]any{"missing": missing})
		}
		_, err := t.Exec(ctx, `UPDATE event SET status = 'PUBLISHED', published_at = now(), updated_at = now() WHERE id = $1`, id)
		return err
	})
}

// startSale opens the sale now ("mở bán ngay"; the scheduled opening at sale_opens_at is a later cron).
func (m *Module) startSale(ctx context.Context, r *http.Request, staff string, b *in) (int, any, error) {
	b.only()
	return m.transition(ctx, r, staff, "ON_SALE", "CATALOG_EVENT_START_SALE", []string{"PUBLISHED"}, nil, func(ctx context.Context, t pgx.Tx, id string) error {
		_, err := t.Exec(ctx, `UPDATE event SET status = 'ON_SALE', sale_opens_at = least(coalesce(sale_opens_at, now()), now()),
         updated_at = now() WHERE id = $1`, id)
		return err
	})
}

// stopSale stops the sale ("Ngừng bán / Hết vé"): ON_SALE → SOLD_OUT with sale_stopped_at, so every show
// refuses new holds (catalog.LockForSale, SALES_CLOSED reason STOPPED). Commerce's StopSale runs first
// (salestate.go); then the event lock (FOR UPDATE, bounded by ADMIN_BUSY_RETRY) waits for holds in flight;
// holds and PENDING_PAYMENT orders already made still pay or expire.
func (m *Module) stopSale(ctx context.Context, r *http.Request, staff string, b *in) (int, any, error) {
	b.only()
	return m.transition(ctx, r, staff, "SOLD_OUT", "CATALOG_EVENT_STOP_SALE", []string{"ON_SALE"},
		func(ctx context.Context, id string) error {
			return m.saleCall(ctx, staff, func(ctx context.Context, actor *commonv1.Actor) error {
				_, err := m.sale.StopSale(ctx, &commercev1.StopSaleRequest{EventId: id, Actor: actor})
				return err
			})
		},
		func(ctx context.Context, t pgx.Tx, id string) error {
			if _, err := t.Exec(ctx, `UPDATE event SET status = 'SOLD_OUT', sale_stopped_at = now(), updated_at = now() WHERE id = $1`, id); err != nil {
				return err
			}
			return outbox(ctx, t, "event", id, "catalog.event.sale_stopped", map[string]any{"eventId": id})
		})
}

// resumeSale reopens a sale stopped by stopSale: SOLD_OUT (with sale_stopped_at) → ON_SALE, after commerce's
// ResumeSale. A show whose inventory is exhausted stays sold out by its counters, not by the flag.
func (m *Module) resumeSale(ctx context.Context, r *http.Request, staff string, b *in) (int, any, error) {
	b.only()
	return m.transition(ctx, r, staff, "ON_SALE", "CATALOG_EVENT_RESUME_SALE", []string{"SOLD_OUT"},
		func(ctx context.Context, id string) error {
			if _, stopped, err := m.repo.eventStatus(ctx, id); err != nil {
				return err
			} else if !stopped { // SOLD_OUT not set by a stop: nothing to resume
				return badTransition("SOLD_OUT", "ON_SALE")
			}
			return m.saleCall(ctx, staff, func(ctx context.Context, actor *commonv1.Actor) error {
				_, err := m.sale.ResumeSale(ctx, &commercev1.ResumeSaleRequest{EventId: id, Actor: actor})
				return err
			})
		},
		func(ctx context.Context, t pgx.Tx, id string) error {
			tag, err := t.Exec(ctx, `UPDATE event SET status = 'ON_SALE', sale_stopped_at = NULL, updated_at = now()
         WHERE id = $1 AND sale_stopped_at IS NOT NULL`, id)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 { // SOLD_OUT not set by a stop: nothing to resume
				return badTransition("SOLD_OUT", "ON_SALE")
			}
			return outbox(ctx, t, "event", id, "catalog.event.sale_resumed", map[string]any{"eventId": id})
		})
}

// cancelEvent is final: commerce's CancelEvent first (it queues orders.cancel_show for every show), then
// catalog's row and the outbox catalog.event.cancelled, for orders (refunds) and tickets (void), spec 02/03.
func (m *Module) cancelEvent(ctx context.Context, r *http.Request, staff string, b *in) (int, any, error) {
	b.only("reason")
	reason, _ := b.str("reason", true, false, 1, 500)
	if len(b.issues) > 0 {
		return 0, nil, nil
	}
	return m.transition(ctx, r, staff, "CANCELLED", "CATALOG_EVENT_CANCEL", []string{"DRAFT", "PUBLISHED", "ON_SALE", "SOLD_OUT"},
		func(ctx context.Context, id string) error {
			shows, err := m.repo.showIDs(ctx, id)
			if err != nil {
				return err
			}
			return m.saleCall(ctx, staff, func(ctx context.Context, actor *commonv1.Actor) error {
				_, err := m.sale.CancelEvent(ctx, &commercev1.CancelEventRequest{EventId: id, ShowIds: shows, Reason: *reason, Actor: actor})
				return err
			})
		},
		func(ctx context.Context, t pgx.Tx, id string) error {
			if _, err := t.Exec(ctx, `UPDATE event SET status = 'CANCELLED', cancelled_at = now(), cancel_reason = $2,
             updated_at = now() WHERE id = $1`, id, *reason); err != nil {
				return err
			}
			return outbox(ctx, t, "event", id, "catalog.event.cancelled", map[string]any{"eventId": id, "reason": *reason})
		})
}

// ---------- shows ----------

func editableEvent(status string) error {
	if status == "ENDED" || status == "CANCELLED" {
		return notEditable(status)
	}
	return nil
}

func (m *Module) createShow(ctx context.Context, r *http.Request, staff string, b *in) (int, any, error) {
	eventID, err := pathID(r, errEventNotFound)
	if err != nil {
		return 0, nil, err
	}
	b.only("id", "venueId", "name", "startsAt", "endsAt", "maxTicketsPerCustomer")
	clientID, _ := b.id("id", false)
	venue, _ := b.id("venueId", true)
	name, _ := b.str("name", false, true, 1, 200)
	starts, _ := b.time("startsAt", true, false)
	ends, _ := b.time("endsAt", true, false)
	maxPer, _ := b.int("maxTicketsPerCustomer", false, true, 1, 100)
	if starts != nil && ends != nil && !ends.After(*starts) {
		b.bad("endsAt", "must be after startsAt")
	}
	if len(b.issues) > 0 {
		return 0, nil, nil
	}
	id := uuid.Must(uuid.NewV7()).String()
	if clientID != nil {
		id = strings.ToLower(*clientID)
	}
	var out ShowView
	replayed := false
	err = m.repo.tx(ctx, func(t pgx.Tx) error {
		status, err := lockEvent(ctx, t, eventID)
		if errors.Is(err, errNotFound) {
			return errEventNotFound
		}
		if err != nil {
			return err
		}
		// a retried create (client id, GO-API-116): the show already made under this event with these fields
		// is the answer (200); a concurrent create of the same event waited on lockEvent above, one of another
		// event waits on the INSERT below and then finds a show that is not its own (409)
		var same *bool
		if err := t.QueryRow(ctx, `SELECT event_id = $2 AND venue_id = $3 AND name IS NOT DISTINCT FROM $4 AND starts_at = $5
           AND ends_at = $6 AND max_tickets_per_customer IS NOT DISTINCT FROM $7 FROM show WHERE id = $1`,
			id, eventID, venue, name, starts, ends, maxPer).Scan(&same); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if same != nil {
			if !*same {
				return errIDConflict
			}
			replayed = true
			out, err = m.show(ctx, t, id)
			return err
		}
		if err := editableEvent(status); err != nil {
			return err
		}
		tag, err := t.Exec(ctx, `INSERT INTO show (id, event_id, venue_id, name, starts_at, ends_at, max_tickets_per_customer)
           VALUES ($1,$2,$3,$4,$5,$6,$7) ON CONFLICT (id) DO NOTHING`, id, eventID, venue, name, starts, ends, maxPer)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errIDConflict // made meanwhile under another event (this event's creates are serialised above)
		}
		if err := syncEventDates(ctx, t, eventID); err != nil {
			return err
		}
		if err := audit(ctx, t, staff, "CATALOG_SHOW_CREATE", id, map[string]any{"eventId": eventID}); err != nil {
			return err
		}
		if err := emitState(ctx, t, eventID); err != nil {
			return err
		}
		out, err = m.show(ctx, t, id)
		return err
	})
	if replayed {
		return http.StatusOK, out, err
	}
	return 201, out, err
}

func (m *Module) show(ctx context.Context, db pgxQ, id string) (ShowView, error) {
	s, err := scanShow(db.QueryRow(ctx, `SELECT `+showCols+` FROM show s JOIN venue v ON v.id = s.venue_id WHERE s.id = $1`, id))
	if err != nil {
		return s, err
	}
	rows, err := db.Query(ctx, `SELECT `+ttCols+` FROM ticket_type WHERE show_id = $1 ORDER BY sort_order, seq_no`, id)
	if err != nil {
		return s, err
	}
	defer rows.Close()
	for rows.Next() {
		tt, err := scanTT(rows)
		if err != nil {
			return s, err
		}
		s.TicketTypes = append(s.TicketTypes, tt)
	}
	return s, rows.Err()
}

// lockShow locks the show's event (then the show) and returns both statuses.
func lockShow(ctx context.Context, t pgx.Tx, showID string) (eventID, eventStatus, showStatus string, err error) {
	err = t.QueryRow(ctx, `SELECT event_id::text FROM show WHERE id = $1`, showID).Scan(&eventID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", "", errShowNotFound
	}
	if err != nil {
		return "", "", "", err
	}
	if eventStatus, err = lockEvent(ctx, t, eventID); err != nil {
		return "", "", "", err
	}
	err = t.QueryRow(ctx, `SELECT status::text FROM show WHERE id = $1 FOR UPDATE`, showID).Scan(&showStatus)
	return eventID, eventStatus, showStatus, err
}

func (m *Module) patchShow(ctx context.Context, r *http.Request, staff string, b *in) (int, any, error) {
	id, err := pathID(r, errShowNotFound)
	if err != nil {
		return 0, nil, err
	}
	b.only("name", "startsAt", "endsAt", "maxTicketsPerCustomer")
	name, _ := b.str("name", false, true, 1, 200)
	starts, _ := b.time("startsAt", false, false)
	ends, _ := b.time("endsAt", false, false)
	maxPer, _ := b.int("maxTicketsPerCustomer", false, true, 1, 100)
	if len(b.issues) > 0 {
		return 0, nil, nil
	}
	var out ShowView
	err = m.repo.tx(ctx, func(t pgx.Tx) error {
		eventID, evStatus, status, err := lockShow(ctx, t, id)
		if err != nil {
			return err
		}
		if err := editableEvent(evStatus); err != nil {
			return err
		}
		if status != "SCHEDULED" {
			return fail(409, "SHOW_NOT_EDITABLE", "Only a scheduled show can change.", map[string]any{"status": status})
		}
		before, err := snapshot(ctx, t, "show", id)
		if err != nil {
			return err
		}
		var oldStarts, oldEnds time.Time
		if err := t.QueryRow(ctx, `SELECT starts_at, ends_at FROM show WHERE id = $1`, id).Scan(&oldStarts, &oldEnds); err != nil {
			return err
		}
		// a reschedule records the start it replaces (spec 01 §1.3); the CHECK keeps ends > starts
		if _, err := t.Exec(ctx, `UPDATE show SET
             name = CASE WHEN $2 THEN $3 ELSE name END,
             rescheduled_from = CASE WHEN $4::timestamptz IS NOT NULL AND $4::timestamptz <> starts_at
                                     THEN starts_at ELSE rescheduled_from END,
             starts_at = coalesce($4, starts_at), ends_at = coalesce($5, ends_at),
             max_tickets_per_customer = CASE WHEN $6 THEN $7 ELSE max_tickets_per_customer END,
             updated_at = now()
           WHERE id = $1`, id, b.set["name"], name, starts, ends, b.set["maxTicketsPerCustomer"], maxPer); err != nil {
			return err
		}
		if err := syncEventDates(ctx, t, eventID); err != nil {
			return err
		}
		var newStarts, newEnds time.Time
		if err := t.QueryRow(ctx, `SELECT starts_at, ends_at FROM show WHERE id = $1`, id).Scan(&newStarts, &newEnds); err != nil {
			return err
		}
		if !newStarts.Equal(oldStarts) || !newEnds.Equal(oldEnds) {
			// ticket holders are told (spec 01 §1.3: catalog.show.rescheduled)
			if err := outbox(ctx, t, "show", eventID, "catalog.show.rescheduled", map[string]any{"showId": id, "eventId": eventID,
				"fromStartsAt": oldStarts, "toStartsAt": newStarts, "fromEndsAt": oldEnds, "toEndsAt": newEnds}); err != nil {
				return err
			}
		}
		if err := auditChange(ctx, t, staff, "CATALOG_SHOW_UPDATE", "show", id, before); err != nil {
			return err
		}
		if err := emitState(ctx, t, eventID); err != nil {
			return err
		}
		out, err = m.show(ctx, t, id)
		return err
	})
	return 200, out, err
}

// cancelShow cancels a scheduled show; the event's last scheduled show cancels the event too (spec 01 §1.3;
// a draft just has no show yet). Commerce's CancelShow runs first (with cancel_event for the last show), under
// the event's saleLock and after the same checks outside the transaction; then catalog's transaction.
func (m *Module) cancelShow(ctx context.Context, r *http.Request, staff string, b *in) (int, any, error) {
	id, err := pathID(r, errShowNotFound)
	if err != nil {
		return 0, nil, err
	}
	b.only("reason")
	reason, _ := b.str("reason", false, false, 1, 500)
	if len(b.issues) > 0 {
		return 0, nil, nil
	}
	var eventID string
	if err := m.repo.pool.QueryRow(ctx, `SELECT event_id::text FROM show WHERE id = $1`, id).Scan(&eventID); errors.Is(err, pgx.ErrNoRows) {
		return 0, nil, errShowNotFound
	} else if err != nil {
		return 0, nil, err
	}
	release, err := m.repo.saleLock(ctx, eventID)
	if err != nil {
		return 0, nil, err
	}
	defer release()
	// the checks of the transaction below, before the command: commerce never cancels what catalog refuses
	var evStatus, status string
	var left int
	if err := m.repo.pool.QueryRow(ctx, `SELECT e.status::text, s.status::text,
         (SELECT count(*) FROM show o WHERE o.event_id = e.id AND o.status = 'SCHEDULED' AND o.id <> s.id)
       FROM show s JOIN event e ON e.id = s.event_id WHERE s.id = $1`, id).Scan(&evStatus, &status, &left); err != nil {
		return 0, nil, err
	}
	if err := editableEvent(evStatus); err != nil {
		return 0, nil, err
	}
	if status != "SCHEDULED" {
		return 0, nil, fail(409, "SHOW_NOT_EDITABLE", "Only a scheduled show can be cancelled.", map[string]any{"status": status})
	}
	cancelEvent := left == 0 && evStatus != "DRAFT"
	if err := m.saleCall(ctx, staff, func(ctx context.Context, actor *commonv1.Actor) error {
		_, err := m.sale.CancelShow(ctx, &commercev1.CancelShowRequest{EventId: eventID, ShowId: id, CancelEvent: cancelEvent,
			Reason: deref(reason), Actor: actor})
		return err
	}); err != nil {
		return 0, nil, err
	}
	ctx, cancel := afterCommand(ctx) // commerce committed: catalog records it even if the caller went away
	defer cancel()
	var out ShowView
	err = m.repo.tx(ctx, func(t pgx.Tx) error {
		eventID, evStatus, status, err := lockShow(ctx, t, id)
		if err != nil {
			return err
		}
		if err := editableEvent(evStatus); err != nil {
			return err
		}
		if status != "SCHEDULED" {
			return fail(409, "SHOW_NOT_EDITABLE", "Only a scheduled show can be cancelled.", map[string]any{"status": status})
		}
		if _, err := t.Exec(ctx, `UPDATE show SET status = 'CANCELLED', updated_at = now() WHERE id = $1`, id); err != nil {
			return err
		}
		if err := syncEventDates(ctx, t, eventID); err != nil {
			return err
		}
		if err := outbox(ctx, t, "show", eventID, "catalog.show.cancelled", map[string]any{"showId": id, "eventId": eventID, "reason": reason}); err != nil {
			return err
		}
		var left int
		if err := t.QueryRow(ctx, `SELECT count(*) FROM show WHERE event_id = $1 AND status = 'SCHEDULED'`, eventID).Scan(&left); err != nil {
			return err
		}
		if left == 0 && evStatus != "DRAFT" && !cancelEvent {
			// the event changed since the check (published meanwhile): commerce was not told to cancel the event;
			// nothing is written here, the admin repeats (the show's cancel is a no-op in commerce then)
			return errAdminBusy
		}
		// commerce decided: the event is cancelled with its last show (even if a show was added meanwhile)
		if cancelEvent {
			const why = "Tất cả suất diễn đã huỷ"
			if _, err := t.Exec(ctx, `UPDATE event SET status = 'CANCELLED', cancelled_at = now(), cancel_reason = $2,
               updated_at = now() WHERE id = $1`, eventID, why); err != nil {
				return err
			}
			if err := outbox(ctx, t, "event", eventID, "catalog.event.cancelled", map[string]any{"eventId": eventID, "reason": why}); err != nil {
				return err
			}
			if err := audit(ctx, t, staff, "CATALOG_EVENT_CANCEL", eventID, map[string]any{"from": evStatus, "to": "CANCELLED", "reason": why}); err != nil {
				return err
			}
		}
		if err := audit(ctx, t, staff, "CATALOG_SHOW_CANCEL", id, map[string]any{"reason": reason}); err != nil {
			return err
		}
		if err := emitState(ctx, t, eventID); err != nil {
			return err
		}
		out, err = m.show(ctx, t, id)
		return err
	})
	return 200, out, err
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// ---------- ticket types (GA with a capacity; SEATED sell the seats assigned to them, seats.go) ----------

type ttFields struct {
	code, name, desc, status, mode  *string
	price, capacity, minPer, maxPer *int64
	buckets                         *int64
	saleStartsAt, saleEndsAt        *time.Time
	// zone: the zone section of the show's map this GA type sells (nil + zoneSet = clear it on a PATCH)
	zone    *string
	zoneSet bool
}

func readTT(b *in, create bool) ttFields {
	b.only("code", "name", "description", "price", "capacity", "minPerOrder", "maxPerOrder", "saleStartsAt", "saleEndsAt", "status", "mode",
		"inventoryBuckets", "zoneCode")
	var f ttFields
	seated := false
	if create {
		f.code, _ = b.match("code", codeRe, true, 20)
		f.mode, _ = b.oneOf("mode", false, "GA", "SEATED")
		seated = f.mode != nil && *f.mode == "SEATED"
	} else {
		for _, k := range []string{"code", "mode"} {
			if b.has(k) {
				b.bad(k, "cannot change")
			}
		}
	}
	f.name, _ = b.str("name", create, false, 1, 100)
	f.desc, _ = b.str("description", false, false, 0, 2000)
	f.price, _ = b.int("price", create, false, 0, 1_000_000_000)
	if seated && b.has("capacity") {
		b.bad("capacity", "a SEATED ticket type has no capacity: its seats are assigned on the seat map")
	} else {
		f.capacity, _ = b.int("capacity", create && !seated, false, 0, 1_000_000)
	}
	if create && b.has("inventoryBuckets") {
		b.bad("inventoryBuckets", "set it with a PATCH once the ticket type exists")
	} else {
		f.buckets, _ = b.int("inventoryBuckets", false, false, 1, maxBuckets)
	}
	f.minPer, _ = b.int("minPerOrder", false, false, 1, 50)
	f.maxPer, _ = b.int("maxPerOrder", false, false, 1, 50)
	f.saleStartsAt, _ = b.time("saleStartsAt", create, false)
	f.saleEndsAt, _ = b.time("saleEndsAt", create, false)
	f.status, _ = b.oneOf("status", false, "ACTIVE", "PAUSED", "HIDDEN")
	if f.saleStartsAt != nil && f.saleEndsAt != nil && !f.saleEndsAt.After(*f.saleStartsAt) {
		b.bad("saleEndsAt", "must be after saleStartsAt")
	}
	if f.minPer != nil && f.maxPer != nil && *f.maxPer < *f.minPer {
		b.bad("maxPerOrder", "must be >= minPerOrder")
	}
	if v, present := b.m["zoneCode"]; present {
		f.zoneSet = true
		if v != nil {
			f.zone, _ = b.match("zoneCode", sectionCodeRe, false, 20)
			if seated && f.zone != nil {
				b.bad("zoneCode", "a zone is sold by quantity: only a GA ticket type sells one")
			}
		} else {
			b.set["zoneCode"] = true
		}
	}
	return f
}

var (
	errZoneNotFound = fail(422, "ZONE_NOT_FOUND", "The show's seat map has no such zone: make the show's seats first.", nil)
	errZoneTaken    = fail(409, "ZONE_TAKEN", "Another ticket type of the show already sells this zone.", nil)
)

// showState reads a show's event and statuses without a lock (the checks before a call to commerce; the
// transaction checks again under lockShow).
func (r *Repo) showState(ctx context.Context, showID string) (eventID, eventStatus, showStatus string, err error) {
	err = r.pool.QueryRow(ctx, `SELECT s.event_id::text, e.status::text, s.status::text FROM show s JOIN event e ON e.id = s.event_id
      WHERE s.id = $1`, showID).Scan(&eventID, &eventStatus, &showStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", "", errShowNotFound
	}
	return eventID, eventStatus, showStatus, err
}

// ttState reads a ticket type definition's show, event, mode and event status without a lock.
func (r *Repo) ttState(ctx context.Context, id string) (showID, eventID, mode, eventStatus string, err error) {
	err = r.pool.QueryRow(ctx, `SELECT d.show_id::text, s.event_id::text, d.mode::text, e.status::text
      FROM ticket_type d JOIN show s ON s.id = d.show_id JOIN event e ON e.id = s.event_id WHERE d.id = $1`, id).
		Scan(&showID, &eventID, &mode, &eventStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", "", "", errTTNotFound
	}
	return showID, eventID, mode, eventStatus, err
}

// createTT adds a ticket type definition. Commerce creates its inventory row (initial capacity, one bucket)
// when it applies the event's snapshot, which the route pushes after the commit.
func (m *Module) createTT(ctx context.Context, r *http.Request, staff string, b *in) (int, any, error) {
	showID, err := pathID(r, errShowNotFound)
	if err != nil {
		return 0, nil, err
	}
	f := readTT(b, true)
	if len(b.issues) > 0 {
		return 0, nil, nil
	}
	if f.zone != nil { // the zone is in the show's seat map snapshot (commerce's), checked before the transaction
		if _, _, _, err := m.repo.showState(ctx, showID); err != nil {
			return 0, nil, err
		}
		if err := m.zoneInSnapshot(ctx, showID, f.zone); err != nil {
			return 0, nil, err
		}
	}
	var out TicketTypeView
	err = m.repo.tx(ctx, func(t pgx.Tx) error {
		eventID, evStatus, status, err := lockShow(ctx, t, showID)
		if err != nil {
			return err
		}
		if err := editableEvent(evStatus); err != nil {
			return err
		}
		if status != "SCHEDULED" {
			return fail(409, "SHOW_NOT_EDITABLE", "Ticket types can only be added to a scheduled show.", map[string]any{"status": status})
		}
		var seq int16
		if err := t.QueryRow(ctx, `UPDATE show SET ticket_type_seq = ticket_type_seq + 1 WHERE id = $1 RETURNING ticket_type_seq`,
			showID).Scan(&seq); err != nil {
			return err
		}
		id := uuid.Must(uuid.NewV7()).String()
		_, err = t.Exec(ctx, `INSERT INTO ticket_type (id, show_id, seq_no, code, name, description, price, mode, initial_capacity,
             min_per_order, max_per_order, sale_starts_at, sale_ends_at, status, sort_order, zone_code)
           VALUES ($1,$2,$3,$4,$5,coalesce($6,''),$7,coalesce($15,'GA')::inventory_mode,$8,coalesce($9,1),coalesce($10,10),$11,$12,
                   coalesce($13,'ACTIVE'),$14,$16)`,
			id, showID, seq, f.code, f.name, f.desc, f.price, f.capacity, f.minPer, f.maxPer, f.saleStartsAt, f.saleEndsAt, f.status,
			int(seq), f.mode, f.zone)
		if isUniqueOn(err, "catalog_ticket_type_def_show_id_code_key") {
			return fail(409, "CODE_TAKEN", "This code is already used in the show.", map[string]any{"code": *f.code})
		}
		if isUniqueOn(err, "catalog_ticket_type_def_show_zone_uq") {
			return errZoneTaken
		}
		if err != nil {
			return err
		}
		if err := audit(ctx, t, staff, "CATALOG_TICKET_TYPE_CREATE", id, map[string]any{"showId": showID, "code": *f.code, "zoneCode": f.zone}); err != nil {
			return err
		}
		if err := emitState(ctx, t, eventID); err != nil {
			return err
		}
		out, err = scanTT(t.QueryRow(ctx, `SELECT `+ttCols+` FROM ticket_type WHERE id = $1`, id))
		return err
	})
	return 201, out, err
}

// lockTT locks event, show, then the ticket type definition (catalog's rows only: commerce's inventory row is
// locked by commerce's own commands).
func lockTT(ctx context.Context, t pgx.Tx, id string) (eventID, evStatus string, err error) {
	var showID string
	err = t.QueryRow(ctx, `SELECT show_id::text FROM ticket_type WHERE id = $1`, id).Scan(&showID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", errTTNotFound
	}
	if err != nil {
		return "", "", err
	}
	if eventID, evStatus, _, err = lockShow(ctx, t, showID); err != nil {
		return "", "", err
	}
	_, err = t.Exec(ctx, `SELECT 1 FROM ticket_type WHERE id = $1 FOR UPDATE`, id)
	return eventID, evStatus, err
}

// patchTT edits a ticket type. Capacity and inventory buckets are commerce's: SetCapacity runs first (after the
// same editable check outside a transaction), and only then catalog's transaction, which writes the
// definition's columns and the snapshot. SetCapacity validates against held + sold under commerce's locks
// (409 CAPACITY_BELOW_COMMITTED / BUCKETS_CHANGE_NEEDS_EMPTY pass through; commerce refuses an ended or
// cancelled event itself) and a repeat is a no-op success, so after a failure of catalog's transaction the
// admin repeats the PATCH. No saleLock (the sale commands' serialisation): a cancel that lands in between
// makes catalog's transaction answer 409 EVENT_NOT_EDITABLE, and the capacity commerce set on a cancelled
// event sells nothing; waiting for the lock would only add up to 5 s to the 5 s commerce may wait for buyers.
func (m *Module) patchTT(ctx context.Context, r *http.Request, staff string, b *in) (int, any, error) {
	id, err := pathID(r, errTTNotFound)
	if err != nil {
		return 0, nil, err
	}
	f := readTT(b, false)
	if len(b.issues) > 0 {
		return 0, nil, nil
	}
	if f.zoneSet && f.zone != nil {
		showID, _, mode, _, err := m.repo.ttState(ctx, id)
		if err != nil {
			return 0, nil, err
		}
		if mode != "GA" {
			return 0, nil, fail(400, "VALIDATION_FAILED", "Invalid request.", map[string]any{"issues": []string{"zoneCode: only a GA ticket type sells a zone"}})
		}
		if err := m.zoneInSnapshot(ctx, showID, f.zone); err != nil {
			return 0, nil, err
		}
	}
	inventory := map[string]any{}
	if f.capacity != nil || f.buckets != nil {
		_, _, _, status, err := m.repo.ttState(ctx, id)
		if err != nil {
			return 0, nil, err
		}
		if err := editableEvent(status); err != nil {
			return 0, nil, err
		}
		req := &commercev1.SetCapacityRequest{TicketTypeId: id, Capacity: f.capacity}
		if f.capacity != nil {
			inventory["capacity"] = *f.capacity
		}
		if f.buckets != nil {
			n := int32(*f.buckets)
			req.InventoryBuckets = &n
			inventory["inventoryBuckets"] = n
		}
		setCapacity := func() error {
			return m.invWrite(ctx, staff, func(ctx context.Context, actor *commonv1.Actor) error {
				req.Actor = actor
				_, err := m.inv.SetCapacity(ctx, req)
				return err
			})
		}
		err = setCapacity()
		var ae *apiErr
		if errors.As(err, &ae) && ae.code == "TICKET_TYPE_NOT_FOUND" && m.control != nil {
			// catalog has the type, commerce not yet (its create's push answered "pending"): push the event's
			// committed snapshot now (commerce creates the inventory row on first sight), then once more
			_, eventID, _, _, serr := m.repo.ttState(ctx, id)
			if serr != nil {
				return 0, nil, serr
			}
			if perr := m.pushOne(context.WithoutCancel(ctx), eventID); perr != nil {
				m.log.Warn("catalog admin: snapshot push before SetCapacity failed", "eventId", eventID, "err", perr.Error())
				return 0, nil, errInventoryUnavailable
			}
			err = setCapacity()
		}
		if err != nil {
			return 0, nil, err
		}
	}
	var out TicketTypeView
	err = m.repo.tx(ctx, func(t pgx.Tx) error {
		eventID, evStatus, err := lockTT(ctx, t, id)
		if err != nil {
			return err
		}
		if err := editableEvent(evStatus); err != nil {
			return err
		}
		before, err := snapshot(ctx, t, "ticket_type", id)
		if err != nil {
			return err
		}
		sets, args := []string{}, []any{id}
		add := func(key, col string, v any) {
			if b.set[key] {
				args = append(args, v)
				sets = append(sets, col+" = $"+itoa(len(args)))
			}
		}
		add("name", "name", f.name)
		add("description", "description", f.desc)
		add("price", "price", f.price)
		add("minPerOrder", "min_per_order", f.minPer)
		add("maxPerOrder", "max_per_order", f.maxPer)
		add("saleStartsAt", "sale_starts_at", f.saleStartsAt)
		add("saleEndsAt", "sale_ends_at", f.saleEndsAt)
		add("status", "status", f.status)
		add("zoneCode", "zone_code", f.zone)
		// the capacity / buckets commerce applied (SetCapacity above): what an inventory row recreated from the
		// snapshot starts with (initial_capacity, inventory_buckets), so a recreate is faithful
		add("capacity", "initial_capacity", f.capacity)
		add("inventoryBuckets", "inventory_buckets", f.buckets)
		if len(sets) > 0 {
			if _, err := t.Exec(ctx, `UPDATE ticket_type SET `+strings.Join(sets, ", ")+`, updated_at = now() WHERE id = $1`, args...); err != nil {
				if isUniqueOn(err, "catalog_ticket_type_def_show_zone_uq") {
					return errZoneTaken
				}
				return err
			}
		}
		if len(sets) > 0 || len(inventory) > 0 {
			after, err := snapshot(ctx, t, "ticket_type", id)
			if err != nil {
				return err
			}
			details := map[string]any{"changes": diff(before, after)}
			if len(inventory) > 0 {
				details["inventory"] = inventory // applied by commerce (SetCapacity) before this transaction
			}
			if err := audit(ctx, t, staff, "CATALOG_TICKET_TYPE_UPDATE", id, details); err != nil {
				return err
			}
		}
		if err := emitState(ctx, t, eventID); err != nil {
			return err
		}
		out, err = scanTT(t.QueryRow(ctx, `SELECT `+ttCols+` FROM ticket_type WHERE id = $1`, id))
		return err
	})
	return 200, out, err
}

// deleteTT: only a ticket type nothing was ever held or sold from, before the sale opened. Commerce deletes its
// inventory row first (DeleteTicketType: 409 TICKET_TYPE_IN_USE while held / sold, or while seats or orders
// refer to it), after the same status check outside a transaction; then catalog deletes the definition. If
// catalog's transaction then refuses (the sale opened in between), the definition stays and the next snapshot
// makes commerce create the (empty) inventory row again: nothing was ever sold from it.
func (m *Module) deleteTT(ctx context.Context, r *http.Request, staff string, b *in) (int, any, error) {
	id, err := pathID(r, errTTNotFound)
	if err != nil {
		return 0, nil, err
	}
	b.only()
	if len(b.issues) > 0 {
		return 0, nil, nil
	}
	inUse := func(status string) error {
		if status != "DRAFT" && status != "PUBLISHED" {
			return fail(409, "TICKET_TYPE_IN_USE", "Pause the ticket type instead: the sale has opened.", map[string]any{"eventStatus": status})
		}
		return nil
	}
	_, _, _, status, err := m.repo.ttState(ctx, id)
	if err != nil {
		return 0, nil, err
	}
	if err := inUse(status); err != nil {
		return 0, nil, err
	}
	if err := m.invWrite(ctx, staff, func(ctx context.Context, actor *commonv1.Actor) error {
		_, err := m.inv.DeleteTicketType(ctx, &commercev1.DeleteTicketTypeRequest{TicketTypeId: id, Actor: actor})
		return err
	}); err != nil {
		return 0, nil, err
	}
	err = m.repo.tx(ctx, func(t pgx.Tx) error {
		eventID, evStatus, err := lockTT(ctx, t, id)
		if err != nil {
			return err
		}
		if err := inUse(evStatus); err != nil {
			return err
		}
		if _, err := t.Exec(ctx, `DELETE FROM ticket_type WHERE id = $1`, id); err != nil {
			return err
		}
		if err := audit(ctx, t, staff, "CATALOG_TICKET_TYPE_DELETE", id, map[string]any{}); err != nil {
			return err
		}
		return emitState(ctx, t, eventID)
	})
	return http.StatusNoContent, nil, err
}

// snapshot reads one row as JSON (column → value) for the before/after audit diff.
func snapshot(ctx context.Context, t pgx.Tx, table, id string) (map[string]any, error) {
	var raw []byte
	if err := t.QueryRow(ctx, `SELECT to_jsonb(x) FROM `+table+` x WHERE id = $1`, id).Scan(&raw); err != nil {
		return nil, err
	}
	var m map[string]any
	return m, json.Unmarshal(raw, &m)
}

// diff lists the columns whose value changed: {column: {from, to}} (updated_at left out).
func diff(before, after map[string]any) map[string]any {
	out := map[string]any{}
	for k, a := range after {
		if k == "updated_at" {
			continue
		}
		b := before[k]
		bj, _ := json.Marshal(b)
		aj, _ := json.Marshal(a)
		if string(bj) != string(aj) {
			out[k] = map[string]any{"from": b, "to": a}
		}
	}
	return out
}

// auditChange writes an audit row with the before/after values of the changed columns (spec 04 §5.3).
func auditChange(ctx context.Context, t pgx.Tx, staff, action, table, id string, before map[string]any) error {
	after, err := snapshot(ctx, t, table, id)
	if err != nil {
		return err
	}
	return audit(ctx, t, staff, action, id, map[string]any{"changes": diff(before, after)})
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func itoa(n int) string {
	if n < 10 {
		return string(rune('0' + n))
	}
	return itoa(n/10) + string(rune('0'+n%10))
}
