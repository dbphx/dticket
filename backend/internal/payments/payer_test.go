package payments

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMaskCard(t *testing.T) {
	require.Equal(t, "411111xxxxxx1111", MaskCard("4111111111111111"), "a plain 16-digit PAN is masked")
	require.Equal(t, "970419xxxxxx0001", MaskCard("970419xxxxxx0001"), "already masked: unchanged")
	require.Equal(t, "970419xxxxxx0001", MaskCard("970419XXXXXX0001"))
	require.Equal(t, "970419xxxxxx0001", MaskCard("970419******0001"))
	require.Equal(t, "4111xxxxxxxx1234", MaskCard("4111xxxxxx991234"), "digits in the middle are masked whatever the input")
	require.Equal(t, "123456xx9012", MaskCard("123456789012"), "12 digits: 2 masked")
	require.Equal(t, "", MaskCard("1234567890"), "fewer than 12 positions: dropped (6 + 4 would expose it all)")
	require.Equal(t, "", MaskCard("4111-1111-1111-1111"), "not a card number: dropped")
	require.Equal(t, "", MaskCard(""))
	require.NotContains(t, MaskCard("5555555555554444"), "55555555")
}

func TestPayerPart(t *testing.T) {
	require.Equal(t, "NCB", payerPart(" NCB "))
	require.Equal(t, "", payerPart("NCB/../x"))
	require.Equal(t, "", payerPart("<script>"))
}

func TestRedactParam(t *testing.T) {
	require.Equal(t, "411111xxxxxx1111", redactParam("vnp_CardNumber", "4111111111111111"))
	require.Equal(t, "NCB", redactParam("vnp_BankCode", "NCB"))
	m := flatten(map[string][]string{"vnp_CardNumber": {"4111111111111111"}, "vnp_TxnRef": {"R"}})
	require.Equal(t, map[string]string{"vnp_CardNumber": "411111xxxxxx1111", "vnp_TxnRef": "R"}, m)
}
