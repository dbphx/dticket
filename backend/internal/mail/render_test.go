package mail

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func sample() TicketMail {
	return TicketMail{
		EventTitle: "Đêm nhạc Trịnh", ShowName: "Suất tối", StartsAt: time.Date(2026, 12, 28, 13, 0, 0, 0, time.UTC),
		VenueName: "Nhà hát Lớn", VenueProvince: ProvinceName("01"), OrderCode: "DT261128ABCDEF", OrderID: "o-1", Total: 1_500_000,
		Tickets: []TicketLine{{TypeName: "Ghế VIP", Seat: "A-1", Code: "7K3M9QX2TB"}, {TypeName: "Khu đứng", Zone: "Z1", Code: "0123456789"},
			{TypeName: "Vé thường", Code: "ABCDEFGHJK"}},
	}
}

func TestFormatVND(t *testing.T) {
	for n, want := range map[int64]string{0: "0 ₫", 999: "999 ₫", 1000: "1.000 ₫", 1_500_000: "1.500.000 ₫", 12_345_678: "12.345.678 ₫",
		-50_000: "-50.000 ₫"} {
		require.Equal(t, want, FormatVND(n))
	}
}

func TestRender(t *testing.T) {
	subject, html, text, err := Render(sample())
	require.NoError(t, err)
	require.Equal(t, "Vé của bạn — Đêm nhạc Trịnh", subject)
	for _, want := range []string{"Đêm nhạc Trịnh", "Suất tối", "20:00, 28/12/2026", "Nhà hát Lớn", "Hà Nội", "Ghế VIP", "Ghế A-1",
		"Khu Z1", "Tự do", "7K3M9QX2TB", "0123456789", "ABCDEFGHJK", "DT261128ABCDEF", "1.500.000 ₫",
		"Xuất trình mã vé tại cổng soát vé."} {
		require.Contains(t, html, want)
		require.Contains(t, text, want)
	}
	// Vietnamese first: the Vietnamese gate line comes before the English one
	require.Less(t, strings.Index(text, "Xuất trình"), strings.Index(text, "Show the ticket code"))
}

func TestRenderEscapesHTML(t *testing.T) {
	m := sample()
	m.EventTitle = `<script>alert(1)</script> & "x"`
	m.VenueName = `<img src=x onerror=alert(1)>`
	m.Tickets[0].TypeName = `<b>bold</b>`
	subject, html, text, err := Render(m)
	require.NoError(t, err)
	require.NotContains(t, html, "<script>")
	require.NotContains(t, html, "<img")
	require.NotContains(t, html, "<b>bold")
	require.Contains(t, html, "&lt;script&gt;alert(1)&lt;/script&gt;")
	require.Contains(t, html, "&lt;img src=x onerror=alert(1)&gt;")
	require.Contains(t, text, `<script>alert(1)</script>`, "the text part is plain text")
	require.Equal(t, `Vé của bạn — <script>alert(1)</script> & "x"`, subject)
}

// An event title may hold a line break (platform.ValidText): the subject and the single-line fields of the
// text part are flattened to one line, so the mail still goes out.
func TestRenderFlattensLineBreaks(t *testing.T) {
	m := sample()
	m.EventTitle = "A\r\nBcc: x@y"
	m.ShowName = "Suất\ttối\u0085muộn"
	m.VenueName = "Nhà hát\nLớn \x1b[0m"
	m.Tickets[0].TypeName = "Ghế\r\nVIP"
	subject, _, text, err := Render(m)
	require.NoError(t, err)
	require.Equal(t, "Vé của bạn — A Bcc: x@y", subject)
	require.Equal(t, "Vé của bạn — A Bcc: x@y", Subject(m))
	require.Contains(t, text, "Vé của bạn — A Bcc: x@y\n")
	require.Contains(t, text, "Suất tối muộn\n")
	require.Contains(t, text, "Địa điểm: Nhà hát Lớn [0m, Hà Nội\n")
	require.Contains(t, text, "- Ghế VIP · Ghế A-1")
	require.NotContains(t, text, "\r")
	require.NotContains(t, text, "\x1b")
	require.Equal(t, "a b c", OneLine(" a\r\n\tb \u0007c "))
}

// The e-mail links to "Vé của tôi" ({WEB_BASE_URL}/tickets, the QR lives there); the codes stay.
func TestRenderTicketsLink(t *testing.T) {
	m := sample()
	m.WebBaseURL = "https://dticket.example.vn/"
	_, html, text, err := Render(m)
	require.NoError(t, err)
	require.Contains(t, html, `href="https://dticket.example.vn/tickets"`)
	require.Contains(t, html, "Xem vé và mã QR")
	require.Contains(t, text, "Xem vé và mã QR: https://dticket.example.vn/tickets\n")
	for _, code := range []string{"7K3M9QX2TB", "0123456789", "ABCDEFGHJK"} {
		require.Contains(t, html, code)
		require.Contains(t, text, code)
	}
	// no base URL: no link (never a relative one)
	_, html, text, err = Render(sample())
	require.NoError(t, err)
	require.NotContains(t, html, "/tickets")
	require.NotContains(t, text, "/tickets")
}

func TestParseWebBaseURL(t *testing.T) {
	for _, c := range []struct {
		raw  string
		dev  bool
		want string
		bad  bool
	}{
		{raw: "", dev: true, want: "http://localhost:8080"},
		{raw: "http://localhost:8080/", dev: true, want: "http://localhost:8080"},
		{raw: "https://dticket.vn", want: "https://dticket.vn"},
		{raw: "", bad: true},
		{raw: "http://dticket.vn", bad: true},
		{raw: "https://dticket.vn/x", bad: true},
		{raw: "ftp://dticket.vn", dev: true, bad: true},
		{raw: "https://dticket.vn?x=1", bad: true},
	} {
		got, err := ParseWebBaseURL(c.raw, c.dev)
		if c.bad {
			require.Error(t, err, c.raw)
			continue
		}
		require.NoError(t, err, c.raw)
		require.Equal(t, c.want, got)
	}
}
