package commercehttp

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	testEvent = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	testOrder = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	testItem  = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
)

func parse(t *testing.T, raw string) (salesFilter, []string) {
	t.Helper()
	q, err := url.ParseQuery(raw)
	require.NoError(t, err)
	return parseSalesFilter(q)
}

func TestParseSalesFilter(t *testing.T) {
	f, issues := parse(t, "eventId="+strings.ToUpper(testEvent)+"&provider=vnpay&method=VNPAY&status=paid"+
		"&from=2026-12-01T00:00:00%2B07:00&to=2026-12-02T00:00:00%2B07:00&q=+DT261204TFFZQK+")
	require.Empty(t, issues)
	require.Equal(t, testEvent, f.eventID)
	require.Equal(t, "VNPAY", f.provider)
	require.Equal(t, "PAID", f.status)
	require.Equal(t, "DT261204TFFZQK", f.q)
	require.Equal(t, time.Date(2026, 11, 30, 17, 0, 0, 0, time.UTC), f.from.UTC())
	require.False(t, f.byCreated())
	require.Equal(t, "o.paid_at", f.timeCol())

	for raw, want := range map[string]string{
		"eventId=x":                     "eventId: invalid format",
		"showId=1":                      "showId: invalid format",
		"provider=PAYPAL":               "provider: must be",
		"method=a%20b":                  "method: invalid format",
		"status=NOPE":                   "status: must be",
		"status=EXPIRED":                "status: EXPIRED needs eventId or showId",
		"from=2026-12-01":               "from: must be an RFC 3339 time",
		"to=yesterday":                  "to: must be an RFC 3339 time",
		"q=ab":                          "q: length must be 3..100",
		"q=" + strings.Repeat("a", 101): "q: length must be 3..100",
		"from=2026-12-02T00:00:00Z&to=2026-12-01T00:00:00Z": "to: must be after from",
	} {
		_, issues := parse(t, raw)
		require.Len(t, issues, 1, raw)
		require.Contains(t, issues[0], want, raw)
	}

	// an unpaid status with an event: listed by created_at
	f, issues = parse(t, "status=EXPIRED&eventId="+testEvent)
	require.Empty(t, issues)
	require.True(t, f.byCreated())
	require.Equal(t, "o.created_at", f.timeCol())
}

func TestSalesWhere(t *testing.T) {
	f, _ := parse(t, "")
	where, args := f.where(nil)
	require.Equal(t, "o.paid_at IS NOT NULL", where)
	require.Empty(t, args)

	f, _ = parse(t, "eventId="+testEvent+"&provider=MOMO&q=0912345678&from=2026-12-01T00:00:00Z")
	where, args = f.where(nil)
	require.Contains(t, where, "o.event_id = $1::uuid")
	require.Contains(t, where, "pa.provider = $2::payment_provider")
	require.Contains(t, where, "o.paid_at >= $3")
	require.Contains(t, where, "buyer_phone = ANY($7::text[])")
	require.NotContains(t, where, "LIKE") // exact lookups only
	require.Len(t, args, 7)
	require.Equal(t, []string{"0912345678", "+84912345678"}, args[6])

	// not a phone number: no phone branch
	f, _ = parse(t, "q=An@Example.com")
	where, args = f.where(nil)
	require.NotContains(t, where, "buyer_phone")
	require.Equal(t, []any{"An@Example.com", "AN@EXAMPLE.COM", "an@example.com"}, args)

	f, _ = parse(t, "status=CANCELLED&showId="+testEvent+"&to=2026-12-01T00:00:00Z")
	where, _ = f.where(nil)
	require.NotContains(t, where, "paid_at IS NOT NULL")
	require.Contains(t, where, "o.status = $1::order_status")
	require.Contains(t, where, "o.created_at < $3")
}

func TestPhoneVariants(t *testing.T) {
	require.Equal(t, []string{"0912345678", "+84912345678"}, phoneVariants("0912 345.678"))
	require.Equal(t, []string{"84912345678", "+84912345678"}, phoneVariants("84912345678"))
	require.Equal(t, []string{"+84912345678"}, phoneVariants("+84912345678"))
	require.Nil(t, phoneVariants("DT261204TFFZQK"))
	require.Nil(t, phoneVariants("12345"))
}

func TestSalesCursor(t *testing.T) {
	at := time.Date(2026, 12, 4, 3, 2, 1, 123456000, time.UTC)
	c, ok := decodeSalesCursor(salesCursor{at: at, order: testOrder, item: testItem}.encode())
	require.True(t, ok)
	require.True(t, at.Equal(c.at)) // microseconds kept
	require.Equal(t, testOrder, c.order)
	require.Equal(t, testItem, c.item)
	for _, bad := range []string{"", "x", "!!!", "bm9wZQ", salesCursor{at: at, order: "1", item: testItem}.encode()} {
		_, ok := decodeSalesCursor(bad)
		require.False(t, ok, bad)
	}
}

func TestSalesCSVCells(t *testing.T) {
	for in, want := range map[string]string{"": "", "An": "An", "=1+1": "'=1+1", "+84912345678": "'+84912345678", "-x": "'-x",
		"@cmd": "'@cmd", "\tx": "'\tx", "\rx": "'\rx", "a=b": "a=b"} {
		require.Equal(t, want, csvCell(in), in)
	}
	name, phone, txn := "=HYPERLINK(\"http://x\")", "+84912345678", "-15758914"
	fee := int64(11000)
	paid := time.Date(2026, 12, 4, 3, 0, 0, 0, time.UTC)
	rec := salesCSVRecord(SaleRow{OrderCode: "DT1", OrderStatus: "PAID", BuyerName: &name, BuyerPhone: &phone, ProviderTxnID: &txn,
		TicketTypeName: "@VIP", UnitPrice: 500000, PaymentFeeAmount: &fee, PaidAt: &paid, CreatedAt: paid, OrderTotalAmount: 511000})
	require.Len(t, rec, len(salesCSVHeader))
	col := func(name string) string {
		for i, h := range salesCSVHeader {
			if h == name {
				return rec[i]
			}
		}
		t.Fatalf("no column %s", name)
		return ""
	}
	require.Equal(t, "2026-12-04T10:00:00+07:00", col("paid_at"))
	require.Equal(t, "'"+name, col("buyer_name"))
	require.Equal(t, "'+84912345678", col("buyer_phone"))
	require.Equal(t, "'-15758914", col("provider_txn_id"))
	require.Equal(t, "'@VIP", col("ticket_type"))
	require.Equal(t, "", col("buyer_email"))
	require.Equal(t, "500000", col("unit_price"))
	require.Equal(t, "11000", col("payment_fee"))
	require.Equal(t, "", col("attempt_amount"))
	require.Equal(t, "511000", col("order_total"))
}
