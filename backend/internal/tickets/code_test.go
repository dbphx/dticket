package tickets

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNewCode(t *testing.T) {
	require.Equal(t, "0123456789ABCDEFGHJKMNPQRSTVWXYZ", Alphabet)
	require.Len(t, Alphabet, 32)
	seen := map[string]bool{}
	used := map[rune]bool{}
	for range 2000 {
		c, err := NewCode()
		require.NoError(t, err)
		require.Len(t, c, 10)
		for _, r := range c {
			require.True(t, strings.ContainsRune(Alphabet, r), "%q in %q", r, c)
			used[r] = true
		}
		require.NotContains(t, c, "I")
		require.NotContains(t, c, "L")
		require.NotContains(t, c, "O")
		require.NotContains(t, c, "U")
		require.False(t, seen[c], "duplicate %s", c)
		seen[c] = true
	}
	require.Len(t, used, 32, "every symbol is reachable")
}
