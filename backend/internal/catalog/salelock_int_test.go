//go:build int

package catalog

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// A stopped sale (event.sale_stopped_at, "Hết vé"): the public detail shows the event sold out with nothing
// on sale, and the on_sale listing leaves it out. (Holds read commerce's sale projection, saleproj's tests.)
func TestStoppedSaleInTheCatalog(t *testing.T) {
	h, pool := setup(t)
	ctx := context.Background()
	var eventID string
	require.NoError(t, pool.QueryRow(ctx, `SELECT e.id::text FROM event e WHERE e.slug = 'dem-nhac-mua-ha'`).Scan(&eventID))
	_, err := pool.Exec(ctx, `UPDATE event SET status = 'SOLD_OUT', sale_stopped_at = now() WHERE id = $1`, eventID)
	require.NoError(t, err)

	// the public detail shows the event sold out, nothing on sale
	rec := get(h, "/v1/events/dem-nhac-mua-ha")
	require.Equal(t, 200, rec.Code)
	var d map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &d))
	require.Equal(t, "SOLD_OUT", d["status"])
	for _, s := range d["shows"].([]any) {
		for _, tt := range s.(map[string]any)["ticketTypes"].([]any) {
			require.Equal(t, false, tt.(map[string]any)["onSale"])
		}
	}
	// the on_sale listing leaves it out
	var b listBody
	require.NoError(t, json.Unmarshal(get(h, "/v1/events?status=on_sale").Body.Bytes(), &b))
	for _, it := range b.Items {
		require.NotEqual(t, "dem-nhac-mua-ha", it["slug"])
	}
}
