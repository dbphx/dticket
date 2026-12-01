// Package mail renders the ticket e-mail of a paid order and delivers queued email_message rows (job
// email.send): over SMTP when SMTP_HOST is set, else the message is kept as LOGGED (dev).
package mail

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	htmltemplate "html/template"
	"net/url"
	"strconv"
	"strings"
	texttemplate "text/template"
	"time"
	"unicode"
)

//go:embed templates/*
var templatesFS embed.FS

var (
	htmlTmpl = htmltemplate.Must(htmltemplate.New("ticket.html.tmpl").ParseFS(templatesFS, "templates/ticket.html.tmpl"))
	textTmpl = texttemplate.Must(texttemplate.New("ticket.txt.tmpl").ParseFS(templatesFS, "templates/ticket.txt.tmpl"))
)

// vnZone is Asia/Ho_Chi_Minh (UTC+7, no DST); a fixed zone so the image needs no tzdata.
var vnZone = time.FixedZone("ICT", 7*3600)

// TicketLine is one ticket of the e-mail.
type TicketLine struct {
	TypeName string // ticket type name
	Seat     string // seat label (seated), or ""
	Zone     string // zone code (zone GA), or ""
	Code     string // the ticket code shown at the gate
}

// TicketMail is what the ticket e-mail shows.
type TicketMail struct {
	EventTitle    string
	ShowName      string // optional
	StartsAt      time.Time
	VenueName     string
	VenueProvince string // province name (from the venue's province code), optional
	OrderCode     string
	OrderID       string
	Total         int64 // VND
	Tickets       []TicketLine
	// WebBaseURL is the buyer web's origin (WEB_BASE_URL, ParseWebBaseURL): the mail links to
	// {WebBaseURL}/tickets ("Vé của tôi", the QR codes). Empty: no link.
	WebBaseURL string
}

type view struct {
	TicketMail
	When, Total string
	TicketsURL  string
}

// DevWebBaseURL is WEB_BASE_URL's default with APP_ENV=development|test (the buyer edge of the local stack).
const DevWebBaseURL = "http://localhost:8080"

// ParseWebBaseURL checks WEB_BASE_URL: an http(s) origin (no path, query or fragment; a trailing "/" is
// dropped), https outside development / test, required there; dev defaults to DevWebBaseURL.
func ParseWebBaseURL(raw string, dev bool) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(raw), "/")
	if base == "" {
		if dev {
			return DevWebBaseURL, nil
		}
		return "", errors.New("WEB_BASE_URL is required outside development / test (the ticket e-mail links to {WEB_BASE_URL}/tickets)")
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Path != "" || u.RawQuery != "" ||
		u.Fragment != "" || u.User != nil || strings.ContainsAny(base, "?#") {
		return "", fmt.Errorf("WEB_BASE_URL: %q is not an http(s) origin", base)
	}
	if u.Scheme != "https" && !dev {
		return "", errors.New("WEB_BASE_URL must be https outside development / test")
	}
	return base, nil
}

// Subject is the e-mail subject: "Vé của bạn — {event title}", on one line (OneLine): a title may hold a line
// break, which the send-time guard would otherwise refuse as header injection.
func Subject(m TicketMail) string { return "Vé của bạn — " + OneLine(m.EventTitle) }

// OneLine collapses every run of whitespace / control characters (CR, LF, tab, other C0 / C1, U+2028 …) into one
// space and trims the ends.
func OneLine(s string) string {
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
}

// oneLine returns m with its single-line fields flattened (OneLine).
func oneLine(m TicketMail) TicketMail {
	m.EventTitle, m.ShowName, m.VenueName = OneLine(m.EventTitle), OneLine(m.ShowName), OneLine(m.VenueName)
	m.VenueProvince, m.OrderCode, m.OrderID = OneLine(m.VenueProvince), OneLine(m.OrderCode), OneLine(m.OrderID)
	ts := make([]TicketLine, len(m.Tickets))
	for i, t := range m.Tickets {
		ts[i] = TicketLine{TypeName: OneLine(t.TypeName), Seat: OneLine(t.Seat), Zone: OneLine(t.Zone), Code: OneLine(t.Code)}
	}
	m.Tickets = ts
	return m
}

// Render returns the subject, the HTML body (html/template: event / venue text escaped) and the text body.
// Every field is shown on one line (OneLine) in both parts.
func Render(m TicketMail) (subject, html, text string, err error) {
	m = oneLine(m)
	v := view{TicketMail: m, When: FormatWhen(m.StartsAt), Total: FormatVND(m.Total)}
	if b := strings.TrimRight(OneLine(m.WebBaseURL), "/"); b != "" {
		v.TicketsURL = b + "/tickets"
	}
	var hb, tb bytes.Buffer
	if err := htmlTmpl.Execute(&hb, v); err != nil {
		return "", "", "", err
	}
	if err := textTmpl.Execute(&tb, v); err != nil {
		return "", "", "", err
	}
	return Subject(m), hb.String(), tb.String(), nil
}

// FormatWhen is the show date / time in Asia/Ho_Chi_Minh, e.g. "20:00, 28/12/2026".
func FormatWhen(t time.Time) string { return t.In(vnZone).Format("15:04, 02/01/2006") }

// FormatVND formats an amount like 1.500.000 ₫.
func FormatVND(n int64) string {
	neg := n < 0
	if neg {
		n = -n
	}
	s := strconv.FormatInt(n, 10)
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte('.')
		}
		b.WriteRune(c)
	}
	out := b.String() + " ₫"
	if neg {
		out = "-" + out
	}
	return out
}

// provinces names the common two-digit province codes of the catalog (venue.province_code).
var provinces = map[string]string{
	"01": "Hà Nội", "79": "TP. Hồ Chí Minh", "48": "Đà Nẵng", "31": "Hải Phòng", "92": "Cần Thơ",
	"46": "Huế", "56": "Khánh Hòa", "75": "Đồng Nai", "74": "Bình Dương", "77": "Bà Rịa - Vũng Tàu",
	"68": "Lâm Đồng", "22": "Quảng Ninh",
}

// ProvinceCodes lists the province codes ProvinceName knows (migration 00027 carries the same names in SQL).
func ProvinceCodes() []string {
	out := make([]string, 0, len(provinces))
	for c := range provinces {
		out = append(out, c)
	}
	return out
}

// ProvinceName is the name of a province code, "" when unknown.
func ProvinceName(code string) string { return provinces[code] }
