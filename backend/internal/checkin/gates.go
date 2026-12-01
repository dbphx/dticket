package checkin

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Gate is a gate of a show (spec 03 §4.1): empty allowed lists = every ticket type / zone.
type Gate struct {
	ID                   string    `json:"id"`
	ShowID               string    `json:"showId"`
	Name                 string    `json:"name"`
	AllowedTicketTypeIDs []string  `json:"allowedTicketTypeIds"`
	AllowedZoneCodes     []string  `json:"allowedZoneCodes"`
	CreatedAt            time.Time `json:"createdAt"`
}

const (
	maxGateName  = 60
	maxAllowList = 100
	maxZoneCode  = 40
)

const selectGate = `SELECT id::text, show_id::text, name, allowed_ticket_type_ids::text[], allowed_zone_codes, created_at FROM checkin_gate`

func scanGate(row pgx.Row) (Gate, error) {
	var g Gate
	err := row.Scan(&g.ID, &g.ShowID, &g.Name, &g.AllowedTicketTypeIDs, &g.AllowedZoneCodes, &g.CreatedAt)
	g.CreatedAt = g.CreatedAt.UTC()
	if g.AllowedTicketTypeIDs == nil {
		g.AllowedTicketTypeIDs = []string{}
	}
	if g.AllowedZoneCodes == nil {
		g.AllowedZoneCodes = []string{}
	}
	return g, err
}

// gateIn is the body of POST (all) and PATCH (any) of a gate.
type gateIn struct {
	Name                 *string   `json:"name"`
	AllowedTicketTypeIDs *[]string `json:"allowedTicketTypeIds"`
	AllowedZoneCodes     *[]string `json:"allowedZoneCodes"`
}

// check normalizes in (trimmed name, canonical lower-case uuids, deduplicated lists); create requires a name.
func (in *gateIn) check(create bool) error {
	issues := map[string]any{}
	if in.Name != nil {
		n := strings.TrimSpace(*in.Name)
		in.Name = &n
		if n == "" || utf8.RuneCountInString(n) > maxGateName {
			issues["name"] = "1 to 60 characters"
		}
	} else if create {
		issues["name"] = "required"
	}
	if in.AllowedTicketTypeIDs != nil {
		out, seen := []string{}, map[string]bool{}
		for _, s := range *in.AllowedTicketTypeIDs {
			id, err := uuid.Parse(s)
			if err != nil {
				issues["allowedTicketTypeIds"] = "uuids"
				break
			}
			if !seen[id.String()] {
				seen[id.String()] = true
				out = append(out, id.String())
			}
		}
		if len(out) > maxAllowList {
			issues["allowedTicketTypeIds"] = "at most 100"
		}
		in.AllowedTicketTypeIDs = &out
	}
	if in.AllowedZoneCodes != nil {
		out, seen := []string{}, map[string]bool{}
		for _, s := range *in.AllowedZoneCodes {
			z := strings.TrimSpace(s)
			if z == "" || utf8.RuneCountInString(z) > maxZoneCode {
				issues["allowedZoneCodes"] = "non-empty codes of at most 40 characters"
				break
			}
			if !seen[z] {
				seen[z] = true
				out = append(out, z)
			}
		}
		if len(out) > maxAllowList {
			issues["allowedZoneCodes"] = "at most 100"
		}
		in.AllowedZoneCodes = &out
	}
	if len(issues) > 0 {
		return invalid(issues)
	}
	return nil
}

var errGateNameTaken = &apiErr{http.StatusConflict, "GATE_NAME_TAKEN", "A gate of this show already has this name.", nil}

func (m *Module) listGates(ctx context.Context, show uuid.UUID) ([]Gate, error) {
	rows, err := m.pool.Query(ctx, selectGate+` WHERE show_id = $1 ORDER BY lower(name), id`, show)
	if err != nil {
		return nil, err
	}
	gates, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Gate, error) { return scanGate(r) })
	if gates == nil {
		gates = []Gate{}
	}
	return gates, err
}

func (m *Module) createGate(r *http.Request, staff, show uuid.UUID, in gateIn) (Gate, error) {
	if err := in.check(true); err != nil {
		return Gate{}, err
	}
	tt, zones := []string{}, []string{}
	if in.AllowedTicketTypeIDs != nil {
		tt = *in.AllowedTicketTypeIDs
	}
	if in.AllowedZoneCodes != nil {
		zones = *in.AllowedZoneCodes
	}
	var g Gate
	err := pgx.BeginFunc(r.Context(), m.pool, func(tx pgx.Tx) error {
		var err error
		g, err = scanGate(tx.QueryRow(r.Context(), `INSERT INTO checkin_gate (id, show_id, name, allowed_ticket_type_ids, allowed_zone_codes)
		  VALUES ($1, $2, $3, $4::text[]::uuid[], $5) RETURNING id::text, show_id::text, name, allowed_ticket_type_ids::text[], allowed_zone_codes, created_at`,
			uuid.Must(uuid.NewV7()), show, *in.Name, tt, zones))
		if err != nil {
			return err
		}
		return audit(r, tx, staff, "checkin.gate.create", "checkin_gate:"+g.ID, map[string]any{"showId": g.ShowID, "name": g.Name,
			"allowedTicketTypeIds": g.AllowedTicketTypeIDs, "allowedZoneCodes": g.AllowedZoneCodes})
	})
	if isUnique(err, "checkin_gate_show_name") {
		return Gate{}, errGateNameTaken
	}
	return g, err
}

func (m *Module) updateGate(r *http.Request, staff, show, id uuid.UUID, in gateIn) (Gate, error) {
	if err := in.check(false); err != nil {
		return Gate{}, err
	}
	var g Gate
	err := pgx.BeginFunc(r.Context(), m.pool, func(tx pgx.Tx) error {
		var err error
		g, err = scanGate(tx.QueryRow(r.Context(), `UPDATE checkin_gate SET name = coalesce($3, name),
		    allowed_ticket_type_ids = coalesce($4::text[]::uuid[], allowed_ticket_type_ids),
		    allowed_zone_codes = coalesce($5::text[], allowed_zone_codes), updated_at = now()
		  WHERE id = $1 AND show_id = $2
		  RETURNING id::text, show_id::text, name, allowed_ticket_type_ids::text[], allowed_zone_codes, created_at`,
			id, show, in.Name, in.AllowedTicketTypeIDs, in.AllowedZoneCodes))
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound
		}
		if err != nil {
			return err
		}
		return audit(r, tx, staff, "checkin.gate.update", "checkin_gate:"+g.ID, map[string]any{"name": g.Name,
			"allowedTicketTypeIds": g.AllowedTicketTypeIDs, "allowedZoneCodes": g.AllowedZoneCodes})
	})
	if isUnique(err, "checkin_gate_show_name") {
		return Gate{}, errGateNameTaken
	}
	return g, err
}

// deleteGate removes a gate no PENDING / ACTIVE device is on (409 GATE_IN_USE); revoked and expired devices
// keep a null gate_id. Device creation holds the gate FOR SHARE, so none appears between the check and the delete.
func (m *Module) deleteGate(r *http.Request, staff, show, id uuid.UUID) error {
	return pgx.BeginFunc(r.Context(), m.pool, func(tx pgx.Tx) error {
		var name string
		err := tx.QueryRow(r.Context(), `SELECT name FROM checkin_gate WHERE id = $1 AND show_id = $2 FOR UPDATE`, id, show).Scan(&name)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(r.Context(), `UPDATE checkin_device SET status = 'EXPIRED'
		  WHERE gate_id = $1 AND ((status = 'ACTIVE' AND expires_at <= now()) OR (status = 'PENDING' AND enroll_expires_at <= now()))`, id); err != nil {
			return err
		}
		var live int
		if err := tx.QueryRow(r.Context(), `SELECT count(*) FROM checkin_device WHERE gate_id = $1 AND status IN ('PENDING', 'ACTIVE')`,
			id).Scan(&live); err != nil {
			return err
		}
		if live > 0 {
			return &apiErr{http.StatusConflict, "GATE_IN_USE", "Devices are on this gate: move or revoke them first.",
				map[string]any{"devices": live}}
		}
		if _, err := tx.Exec(r.Context(), `DELETE FROM checkin_gate WHERE id = $1`, id); err != nil {
			return err
		}
		return audit(r, tx, staff, "checkin.gate.delete", "checkin_gate:"+id.String(), map[string]any{"showId": show.String(), "name": name})
	})
}
