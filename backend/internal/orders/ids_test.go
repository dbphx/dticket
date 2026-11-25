package orders

import (
	"regexp"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestDeterministicIDs(t *testing.T) {
	cid := "0190a000-0000-7000-8000-000000000001"
	a, b := OrderID(cid, "k1"), OrderID(cid, "k1")
	require.Equal(t, a, b)
	require.NotEqual(t, a, OrderID(cid, "k2"))
	require.NotEqual(t, a, OrderID("0190a000-0000-7000-8000-000000000002", "k1"))
	require.Equal(t, uuid.Version(5), uuid.MustParse(a).Version())
	// pinned: the namespaces must never change
	require.Equal(t, "5882fd37-18f4-563b-9e61-d6338fb6bc24", a)
	at := AttemptID(a, "k1")
	require.Equal(t, at, AttemptID(a, "k1"))
	require.Equal(t, uuid.Version(5), uuid.MustParse(at).Version())
	ref := ProviderRef(at)
	require.Len(t, ref, 20)
	require.Regexp(t, regexp.MustCompile(`^[A-Z2-7]{20}$`), ref)
}

func TestOrderCode(t *testing.T) {
	at := time.Date(2026, 11, 15, 20, 0, 0, 0, time.UTC) // 03:00 on the 16th in Vietnam
	c := orderCode("0190a000-0000-7000-8000-000000000001", at, 0)
	require.Regexp(t, `^DT261116[0-9A-HJKMNP-TV-Z]{6}$`, c)
	require.Equal(t, c, orderCode("0190a000-0000-7000-8000-000000000001", at, 0))
	require.NotEqual(t, c, orderCode("0190a000-0000-7000-8000-000000000001", at, 1))
}
