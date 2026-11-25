package catalogadmin

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"unicode/utf8"

	"github.com/dticket/backend/internal/platform"
)

// Seat map JSON, format "seatmap/v1" (docs/superpowers/specs/dticket/seatmap-v1.schema.json). Staff upload one
// per venue; there is no visual editor. A row is either shorthand ({label, count, start?, x?, y?, dx?}: seats
// start..start+count-1, seat i at x + i*dx, y) or explicit ({label, seats: [{number, x?, y?, obstructed?}]}).
// ParseSeatMap normalises every row to explicit seats, which is also the export format, so an exported map
// uploads back unchanged.

const (
	SeatMapFormat   = "seatmap/v1"
	SeatMapMaxBytes = 2 << 20
	maxSections     = 50
	maxSeats        = 50_000
	maxIssues       = 100
	maxPriority     = 1000 // rank = priority * 1e6 + … must fit int4 (01 §2.3)
)

var (
	sectionCodeRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,20}$`)
	geometryRe    = regexp.MustCompile(`^[MmLlHhVvCcSsQqTtAaZz0-9 ,.\-eE]+$`)
	colorRe       = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
)

type SeatMap struct {
	Format   string           `json:"format"`
	ViewBox  []int            `json:"viewBox,omitempty"` // [minX, minY, width, height]
	Sections []SeatMapSection `json:"sections"`
}

type SeatMapSection struct {
	Code      string       `json:"code"`
	Name      string       `json:"name"`
	Priority  int          `json:"priority"`
	SortOrder int          `json:"sortOrder"`
	Geometry  *string      `json:"geometry,omitempty"`
	Color     *string      `json:"color,omitempty"`
	Rows      []SeatMapRow `json:"rows"`
}

type SeatMapRow struct {
	Label string        `json:"label"`
	Seats []SeatMapSeat `json:"seats"`
}

type SeatMapSeat struct {
	Number     string   `json:"number"`
	X          *float64 `json:"x,omitempty"`
	Y          *float64 `json:"y,omitempty"`
	Obstructed bool     `json:"obstructed,omitempty"`
}

// SeatCount is the number of seats in the map.
func (m SeatMap) SeatCount() int {
	n := 0
	for _, s := range m.Sections {
		for _, r := range s.Rows {
			n += len(r.Seats)
		}
	}
	return n
}

// smParser collects every issue as "path: message" (capped at maxIssues).
type smParser struct {
	issues []string
	seats  int
	vb     []int
}

func (p *smParser) bad(path, format string, a ...any) {
	if len(p.issues) == maxIssues {
		p.issues = append(p.issues, "…: more issues not shown")
	}
	if len(p.issues) > maxIssues {
		return
	}
	p.issues = append(p.issues, path+": "+fmt.Sprintf(format, a...))
}

// object checks v is a JSON object with only the allowed keys.
func (p *smParser) object(path string, v any, allowed ...string) (map[string]any, bool) {
	m, ok := v.(map[string]any)
	if !ok {
		p.bad(path, "must be an object")
		return nil, false
	}
	ok2 := map[string]bool{}
	for _, k := range allowed {
		ok2[k] = true
	}
	var extra []string
	for k := range m {
		if !ok2[k] {
			extra = append(extra, k)
		}
	}
	sort.Strings(extra)
	for _, k := range extra {
		p.bad(join(path, k), "unknown key")
	}
	return m, true
}

func join(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

// text: a plain string (no control characters) of 1..max runes.
func (p *smParser) text(path string, v any, max int) (string, bool) {
	s, ok := v.(string)
	if !ok || !platform.PlainText(s) || utf8.RuneCountInString(s) < 1 || utf8.RuneCountInString(s) > max {
		p.bad(path, "1..%d plain characters", max)
		return "", false
	}
	return s, true
}

func (p *smParser) integer(path string, v any, min, max int64) (int, bool) {
	n, ok := v.(json.Number)
	i, err := strconv.ParseInt(string(n), 10, 64)
	if !ok || err != nil || i < min || i > max {
		p.bad(path, "must be an integer in %d..%d", min, max)
		return 0, false
	}
	return int(i), true
}

func (p *smParser) number(path string, v any) (float64, bool) {
	n, ok := v.(json.Number)
	f, err := strconv.ParseFloat(string(n), 64)
	if !ok || err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
		p.bad(path, "must be a finite number")
		return 0, false
	}
	return f, true
}

func (p *smParser) optText(path string, m map[string]any, key string, re *regexp.Regexp, max int, msg string) *string {
	v, ok := m[key]
	if !ok || v == nil {
		return nil
	}
	s, isStr := v.(string)
	if !isStr || len(s) > max || !re.MatchString(s) {
		p.bad(join(path, key), "%s", msg)
		return nil
	}
	return &s
}

// ParseSeatMap validates a seatmap/v1 document and returns it normalised (explicit seats), or every issue
// found. Callers answer issues with 422 SEATMAP_INVALID.
func ParseSeatMap(b []byte) (SeatMap, []string) {
	if len(b) > SeatMapMaxBytes {
		return SeatMap{}, []string{"body: larger than 2 MB"}
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var raw any
	if err := dec.Decode(&raw); err != nil || dec.More() {
		return SeatMap{}, []string{"body: invalid JSON"}
	}
	if _, ok := raw.(map[string]any); !ok {
		return SeatMap{}, []string{"body: must be a JSON object"}
	}
	p := &smParser{}
	top, _ := p.object("", raw, "format", "viewBox", "sections")
	var m SeatMap
	if f, _ := top["format"].(string); f != SeatMapFormat {
		p.bad("format", "must be %q", SeatMapFormat)
	}
	m.Format = SeatMapFormat
	if v, ok := top["viewBox"]; ok && v != nil {
		m.ViewBox = p.viewBox(v)
		p.vb = m.ViewBox
	}
	secs, ok := top["sections"].([]any)
	if !ok || len(secs) < 1 || len(secs) > maxSections {
		p.bad("sections", "1..%d sections", maxSections)
		return m, p.issues
	}
	codes := map[string]bool{}
	for i, sv := range secs {
		path := fmt.Sprintf("sections[%d]", i)
		sec, ok := p.section(path, sv, i)
		if !ok {
			continue
		}
		if codes[sec.Code] {
			p.bad(path+".code", "duplicate %q", sec.Code)
		}
		codes[sec.Code] = true
		m.Sections = append(m.Sections, sec)
		if p.seats > maxSeats {
			break
		}
	}
	if p.seats > maxSeats {
		p.bad("sections", "at most %d seats", maxSeats)
	} else if p.seats < 1 {
		p.bad("sections", "at least one seat")
	}
	if len(p.issues) > 0 {
		return SeatMap{}, p.issues
	}
	return m, nil
}

func (p *smParser) viewBox(v any) []int {
	arr, ok := v.([]any)
	if !ok || len(arr) != 4 {
		p.bad("viewBox", "must be [minX, minY, width, height]")
		return nil
	}
	out := make([]int, 4)
	for i, x := range arr {
		lo, hi := int64(-1_000_000), int64(1_000_000)
		if i >= 2 {
			lo = 1
		}
		n, ok := p.integer(fmt.Sprintf("viewBox[%d]", i), x, lo, hi)
		if !ok {
			return nil
		}
		out[i] = n
	}
	return out
}

func (p *smParser) section(path string, v any, idx int) (SeatMapSection, bool) {
	var s SeatMapSection
	m, ok := p.object(path, v, "code", "name", "priority", "sortOrder", "geometry", "color", "rows")
	if !ok {
		return s, false
	}
	if c, isStr := m["code"].(string); !isStr || !sectionCodeRe.MatchString(c) {
		p.bad(path+".code", "invalid (1..20 of A-Z a-z 0-9 _ -)")
	} else {
		s.Code = c
	}
	s.Name, _ = p.text(path+".name", m["name"], 80)
	s.Priority, s.SortOrder = 100, idx
	if v, ok := m["priority"]; ok {
		s.Priority, _ = p.integer(path+".priority", v, 0, maxPriority)
	}
	if v, ok := m["sortOrder"]; ok {
		s.SortOrder, _ = p.integer(path+".sortOrder", v, 0, 10_000)
	}
	s.Geometry = p.optText(path, m, "geometry", geometryRe, 20_000, "only SVG path data (≤ 20000 of MLHVCSQTAZ digits space , . - e)")
	s.Color = p.optText(path, m, "color", colorRe, 7, "must be #rrggbb")
	rows, ok := m["rows"].([]any)
	if !ok || len(rows) == 0 {
		p.bad(path+".rows", "at least one row")
		return s, true
	}
	labels := map[string]bool{}
	for j, rv := range rows {
		rp := fmt.Sprintf("%s.rows[%d]", path, j)
		r, ok := p.row(rp, rv)
		if !ok {
			continue
		}
		if labels[r.Label] {
			p.bad(rp+".label", "duplicate %q", r.Label)
		}
		labels[r.Label] = true
		s.Rows = append(s.Rows, r)
		if p.seats > maxSeats {
			break
		}
	}
	return s, true
}

func (p *smParser) row(path string, v any) (SeatMapRow, bool) {
	var r SeatMapRow
	m, ok := v.(map[string]any)
	if !ok {
		p.bad(path, "must be an object")
		return r, false
	}
	_, hasCount := m["count"]
	_, hasSeats := m["seats"]
	if hasCount == hasSeats {
		p.bad(path, "either count or seats")
		return r, false
	}
	if hasCount {
		p.object(path, v, "label", "count", "start", "x", "y", "dx")
	} else {
		p.object(path, v, "label", "seats")
	}
	r.Label, _ = p.text(path+".label", m["label"], 10)
	if hasCount {
		count, ok := p.integer(path+".count", m["count"], 1, maxSeats)
		if !ok {
			return r, false
		}
		start := 1
		if sv, ok := m["start"]; ok {
			if start, ok = p.integer(path+".start", sv, 0, 1_000_000); !ok {
				return r, false
			}
		}
		_, hasX := m["x"]
		_, hasY := m["y"]
		_, hasDX := m["dx"]
		var x, y, dx float64
		placed := hasX || hasY
		if placed {
			if !hasX || !hasY {
				p.bad(path, "x and y go together")
				return r, false
			}
			var okX, okY, okDX bool
			x, okX = p.number(path+".x", m["x"])
			y, okY = p.number(path+".y", m["y"])
			okDX = true
			if hasDX {
				dx, okDX = p.number(path+".dx", m["dx"])
			} else if count > 1 {
				p.bad(path+".dx", "required with x, y and count > 1")
				okDX = false
			}
			if !okX || !okY || !okDX {
				return r, false
			}
		} else if hasDX {
			p.bad(path+".dx", "needs x and y")
			return r, false
		}
		p.seats += count
		if p.seats > maxSeats {
			return r, false
		}
		r.Seats = make([]SeatMapSeat, count)
		for i := range r.Seats {
			r.Seats[i].Number = strconv.Itoa(start + i)
			if placed {
				sx, sy := x+float64(i)*dx, y
				r.Seats[i].X, r.Seats[i].Y = &sx, &sy
				p.inside(fmt.Sprintf("%s.seats[%d]", path, i), sx, sy)
			}
		}
		return r, true
	}
	arr, ok := m["seats"].([]any)
	if !ok || len(arr) == 0 {
		p.bad(path+".seats", "at least one seat")
		return r, false
	}
	p.seats += len(arr)
	if p.seats > maxSeats {
		return r, false
	}
	nums := map[string]bool{}
	for i, sv := range arr {
		sp := fmt.Sprintf("%s.seats[%d]", path, i)
		sm, ok := p.object(sp, sv, "number", "x", "y", "obstructed")
		if !ok {
			continue
		}
		var s SeatMapSeat
		s.Number, ok = p.text(sp+".number", sm["number"], 10)
		if ok && nums[s.Number] {
			p.bad(sp+".number", "duplicate %q", s.Number)
		}
		nums[s.Number] = true
		xv, hasX := sm["x"]
		yv, hasY := sm["y"]
		if hasX != hasY {
			p.bad(sp, "x and y go together")
		} else if hasX {
			x, okX := p.number(sp+".x", xv)
			y, okY := p.number(sp+".y", yv)
			if okX && okY {
				s.X, s.Y = &x, &y
				p.inside(sp, x, y)
			}
		}
		if ov, ok := sm["obstructed"]; ok {
			b, isBool := ov.(bool)
			if !isBool {
				p.bad(sp+".obstructed", "must be a boolean")
			}
			s.Obstructed = b
		}
		r.Seats = append(r.Seats, s)
	}
	return r, true
}

func (p *smParser) inside(path string, x, y float64) {
	if p.vb == nil {
		return
	}
	minX, minY, w, h := float64(p.vb[0]), float64(p.vb[1]), float64(p.vb[2]), float64(p.vb[3])
	if x < minX || x > minX+w || y < minY || y > minY+h {
		p.bad(path, "outside viewBox (%g, %g)", x, y)
	}
}
