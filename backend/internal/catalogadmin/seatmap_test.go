package catalogadmin

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseSeatMapShorthandAndExplicit(t *testing.T) {
	b, err := os.ReadFile("../../migrations/seed/seatmap-example.json")
	require.NoError(t, err)
	m, issues := ParseSeatMap(b)
	require.Empty(t, issues)
	require.Equal(t, "seatmap/v1", m.Format)
	require.Equal(t, []int{0, 0, 2000, 1500}, m.ViewBox)
	require.Len(t, m.Sections, 2)
	require.Equal(t, 43, m.SeatCount())

	a := m.Sections[0]
	require.Equal(t, "A", a.Code)
	require.Equal(t, "Khu A", a.Name)
	require.Equal(t, 0, a.Priority)
	require.Equal(t, "M0 0H400V300H0Z", *a.Geometry)
	require.Equal(t, "#3b82f6", *a.Color)
	require.Len(t, a.Rows, 2)
	rowA := a.Rows[0]
	require.Equal(t, "A", rowA.Label)
	require.Len(t, rowA.Seats, 20)
	for i, s := range rowA.Seats {
		require.Equal(t, fmt.Sprint(i+1), s.Number)
		require.Equal(t, 100+float64(i)*18, *s.X, "seat %d at x + i*dx", i)
		require.Equal(t, 50.0, *s.Y)
		require.False(t, s.Obstructed)
	}
	rowB := a.Rows[1]
	require.Equal(t, []string{"1", "2"}, []string{rowB.Seats[0].Number, rowB.Seats[1].Number})
	require.Equal(t, 118.0, *rowB.Seats[1].X)
	require.True(t, rowB.Seats[1].Obstructed)
	require.Equal(t, []int{0, 1, 3}, []int{rowB.PosOf(0), rowB.PosOf(1), rowB.PosOf(2)}, "explicit pos: an aisle before seat 3")
	require.Nil(t, rowB.Seats[1].Pos, "pos only where it differs from the index")

	b2 := m.Sections[1]
	require.Equal(t, 1, b2.SortOrder)
	require.Nil(t, b2.Rows[0].Seats[0].X, "no coordinates in the shorthand")
	aisle := b2.Rows[0]
	require.Equal(t, 4, aisle.PosOf(4), "seat 5")
	require.Equal(t, 6, aisle.PosOf(5), "seat 6: pos jumps by 2 after aisleAfter 5")
	require.Equal(t, 10, aisle.PosOf(9), "seat 10")
	require.Equal(t, "11", b2.Rows[1].Seats[0].Number, "start")
	require.Equal(t, "20", b2.Rows[1].Seats[9].Number)

	// the normalised form (explicit seats) parses back to the same map
	out, err := json.Marshal(m)
	require.NoError(t, err)
	again, issues := ParseSeatMap(out)
	require.Empty(t, issues)
	require.Equal(t, m, again)
}

// mapWith builds a one-section map and lets f mutate the decoded JSON.
func mapWith(f func(m map[string]any, sec map[string]any)) []byte {
	sec := map[string]any{"code": "A", "name": "Khu A", "rows": []any{
		map[string]any{"label": "A", "seats": []any{
			map[string]any{"number": "1", "x": 10, "y": 10}, map[string]any{"number": "2", "x": 20, "y": 10}}},
	}}
	m := map[string]any{"format": "seatmap/v1", "viewBox": []any{0, 0, 100, 100}, "sections": []any{sec}}
	f(m, sec)
	b, _ := json.Marshal(m)
	return b
}

func TestParseSeatMapRejects(t *testing.T) {
	_, issues := ParseSeatMap(mapWith(func(map[string]any, map[string]any) {}))
	require.Empty(t, issues, "the base map is valid")

	cases := []struct {
		name string
		b    []byte
		want string
	}{
		{"wrong format", mapWith(func(m, _ map[string]any) { m["format"] = "seatmap/v2" }), `format: must be "seatmap/v1"`},
		{"duplicate section code", mapWith(func(m, sec map[string]any) {
			dup := map[string]any{}
			for k, v := range sec {
				dup[k] = v
			}
			dup["name"] = "Khu A lặp"
			m["sections"] = []any{sec, dup}
		}), "sections[1].code: duplicate"},
		{"duplicate seat in row", mapWith(func(_, sec map[string]any) {
			sec["rows"] = []any{map[string]any{"label": "A", "seats": []any{map[string]any{"number": "1"}, map[string]any{"number": "1"}}}}
		}), "sections[0].rows[0].seats[1].number: duplicate"},
		{"duplicate row label", mapWith(func(_, sec map[string]any) {
			sec["rows"] = []any{map[string]any{"label": "A", "count": 2}, map[string]any{"label": "A", "count": 2}}
		}), "sections[0].rows[1].label: duplicate"},
		{"coordinate outside viewBox", mapWith(func(_, sec map[string]any) {
			sec["rows"] = []any{map[string]any{"label": "A", "seats": []any{map[string]any{"number": "1", "x": 150, "y": 10}}}}
		}), "sections[0].rows[0].seats[0]: outside viewBox"},
		{"shorthand runs outside viewBox", mapWith(func(_, sec map[string]any) {
			sec["rows"] = []any{map[string]any{"label": "A", "count": 10, "x": 10, "y": 10, "dx": 20}}
		}), "sections[0].rows[0].seats[5]: outside viewBox"},
		{"markup in geometry", mapWith(func(_, sec map[string]any) { sec["geometry"] = `M0 0<script>alert(1)</script>` }),
			"sections[0].geometry: only SVG path data"},
		{"unknown key", mapWith(func(_, sec map[string]any) { sec["onclick"] = "x" }), "sections[0].onclick: unknown key"},
		{"unknown seat key", mapWith(func(_, sec map[string]any) {
			sec["rows"] = []any{map[string]any{"label": "A", "seats": []any{map[string]any{"number": "1", "price": 1}}}}
		}), "sections[0].rows[0].seats[0].price: unknown key"},
		{"too many seats", mapWith(func(_, sec map[string]any) {
			rows := []any{}
			for i := 0; i < 50; i++ {
				rows = append(rows, map[string]any{"label": fmt.Sprintf("R%d", i), "count": 1000})
			}
			rows = append(rows, map[string]any{"label": "X", "count": 1})
			sec["rows"] = rows
		}), "sections: at most 50000 seats"},
		{"bad color", mapWith(func(_, sec map[string]any) { sec["color"] = "red" }), "sections[0].color: must be #rrggbb"},
		{"bad code", mapWith(func(_, sec map[string]any) { sec["code"] = "A B" }), "sections[0].code: invalid"},
		{"control char in name", mapWith(func(_, sec map[string]any) { sec["name"] = "Khu\u0007A" }), "sections[0].name: 1..80 plain characters"},
		{"row with count and seats", mapWith(func(_, sec map[string]any) {
			sec["rows"] = []any{map[string]any{"label": "A", "count": 2, "seats": []any{map[string]any{"number": "1"}}}}
		}), "sections[0].rows[0]: either count or seats"},
		{"pos not increasing", mapWith(func(_, sec map[string]any) {
			sec["rows"] = []any{map[string]any{"label": "A", "seats": []any{map[string]any{"number": "1", "pos": 3}, map[string]any{"number": "2", "pos": 3}}}}
		}), "sections[0].rows[0].seats[1].pos: must be greater"},
		{"pos out of range", mapWith(func(_, sec map[string]any) {
			sec["rows"] = []any{map[string]any{"label": "A", "seats": []any{map[string]any{"number": "1", "pos": 10001}}}}
		}), "sections[0].rows[0].seats[0].pos: must be an integer in 0..10000"},
		{"aisle after an unknown seat", mapWith(func(_, sec map[string]any) {
			sec["rows"] = []any{map[string]any{"label": "A", "count": 4, "aisleAfter": []any{"9"}}}
		}), "sections[0].rows[0].aisleAfter[0]: must be a seat number of the row"},
		{"bidi override in a name", mapWith(func(_, sec map[string]any) { sec["name"] = "Khu ‮A" }), "sections[0].name: 1..80 plain characters"},
		{"bidi isolate in a seat number", mapWith(func(_, sec map[string]any) {
			sec["rows"] = []any{map[string]any{"label": "A", "seats": []any{map[string]any{"number": "1⁦"}}}}
		}), "sections[0].rows[0].seats[0].number: 1..10 plain characters"},
		{"no sections", mapWith(func(m, _ map[string]any) { m["sections"] = []any{} }), "sections: 1..50 sections"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, issues := ParseSeatMap(c.b)
			require.NotEmpty(t, issues)
			require.Contains(t, strings.Join(issues, "\n"), c.want)
		})
	}

	// all issues are collected, not just the first
	_, issues = ParseSeatMap(mapWith(func(m, sec map[string]any) {
		m["format"] = "x"
		sec["color"] = "red"
		sec["geometry"] = "<g/>"
	}))
	require.GreaterOrEqual(t, len(issues), 3)

	_, issues = ParseSeatMap([]byte(`[1,2]`))
	require.Equal(t, []string{"body: must be a JSON object"}, issues)
	_, issues = ParseSeatMap([]byte(`{"format":"seatmap/v1"`))
	require.Equal(t, []string{"body: invalid JSON"}, issues)
	_, issues = ParseSeatMap(make([]byte, SeatMapMaxBytes+1))
	require.Equal(t, []string{"body: larger than 2 MB"}, issues)
	_, issues = ParseSeatMap([]byte(`{"format":"seatmap/v1","sections":[{"code":"A","name":"A","rows":[{"label":"A","count":1e400}]}]}`))
	require.Contains(t, strings.Join(issues, "\n"), "sections[0].rows[0].count")
}

// Zones: areas with an outline and no rows (sold by quantity); a map may be zones only, or mix them with seats.
func TestParseSeatMapZones(t *testing.T) {
	zoneOnly := `{"format":"seatmap/v1","viewBox":[0,0,1200,620],"sections":[
	  {"code":"VIP1","name":"VIP 1","zone":true,"geometry":"M380 0H630V210H380Z","color":"#c4c2d0"},
	  {"code":"A1","name":"Zone A1","zone":true,"geometry":"M380 230H630V380H380Z"}]}`
	m, issues := ParseSeatMap([]byte(zoneOnly))
	require.Empty(t, issues)
	require.Equal(t, 0, m.SeatCount())
	require.Equal(t, 2, m.ZoneCount())
	require.True(t, m.Sections[0].Zone)
	require.Empty(t, m.Sections[0].Rows)
	// export form (rows omitted for zones) parses back to the same map
	out, err := json.Marshal(m)
	require.NoError(t, err)
	require.NotContains(t, string(out), `"rows"`)
	again, issues := ParseSeatMap(out)
	require.Empty(t, issues)
	require.Equal(t, m, again)

	mixed := `{"format":"seatmap/v1","sections":[
	  {"code":"Z","name":"Đứng","zone":true,"geometry":"M0 0H10V10H0Z"},
	  {"code":"A","name":"Khu A","rows":[{"label":"A","count":3}]}]}`
	m, issues = ParseSeatMap([]byte(mixed))
	require.Empty(t, issues)
	require.Equal(t, 3, m.SeatCount())
	require.Equal(t, 1, m.ZoneCount())

	for name, bad := range map[string]string{
		"zone without outline": `{"format":"seatmap/v1","sections":[{"code":"Z","name":"Z","zone":true}]}`,
		"zone with rows":       `{"format":"seatmap/v1","sections":[{"code":"Z","name":"Z","zone":true,"geometry":"M0 0H1V1Z","rows":[{"label":"A","count":1}]}]}`,
		"zone not a boolean":   `{"format":"seatmap/v1","sections":[{"code":"Z","name":"Z","zone":"yes","geometry":"M0 0H1V1Z"}]}`,
		"seated without rows":  `{"format":"seatmap/v1","sections":[{"code":"Z","name":"Z","geometry":"M0 0H1V1Z"}]}`,
		"neither seat nor zone": `{"format":"seatmap/v1","sections":[{"code":"Z","name":"Z","zone":false,"rows":[]}]}`,
	} {
		_, issues := ParseSeatMap([]byte(bad))
		require.NotEmpty(t, issues, name)
	}
}
