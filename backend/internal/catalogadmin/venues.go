package catalogadmin

import (
	"context"
	"net/http"
	"regexp"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Province codes are the two-digit codes of the public catalog filter (e.g. "79" Hồ Chí Minh, "01" Hà Nội).
var provinceRe = regexp.MustCompile(`^[0-9]{2}$`)

// createVenue: POST /v1/admin/venues {name, provinceCode} → 201 Option (no seat map yet: upload one with
// PUT /v1/admin/venues/{id}/seatmap, or leave it without one for standing / GA shows).
func (m *Module) createVenue(ctx context.Context, _ *http.Request, staff string, b *in) (int, any, error) {
	b.only("name", "provinceCode")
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
	out := Option{ID: uuid.Must(uuid.NewV7()).String(), Name: n, ProvinceCode: prov, Seats: &zero, Sections: &zero2, Zones: new(int)}
	err := m.repo.tx(ctx, func(t pgx.Tx) error {
		if _, err := t.Exec(ctx, `INSERT INTO venue (id, name, province_code) VALUES ($1, $2, $3)`, out.ID, out.Name, *prov); err != nil {
			return err
		}
		return audit(ctx, t, staff, "CATALOG_VENUE_CREATE", out.ID, map[string]any{"name": out.Name, "provinceCode": *prov})
	})
	if err != nil {
		return 0, nil, err
	}
	return http.StatusCreated, out, nil
}
