package inventory

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The ten checks of invariants.sql (the file the e2e and the k6 analyzer run too).
var wantInvariants = []string{
	"I1 GA oversold", "I1 bucket oversold", "I1 buckets ≠ ticket_type", "I2 held_count ≠ ACTIVE holds",
	"I2 bucket held_count ≠ ACTIVE holds", "I2 hold line on a missing bucket", "I3 sold_count ≠ paid order items",
	"I4 held seat without ACTIVE hold", "I4 SEATED line ≠ held seats", "I6 quota ≠ ACTIVE holds",
}

func TestInvariantsFile(t *testing.T) {
	names := make([]string, len(invariants))
	for i, inv := range invariants {
		names[i] = inv.name
		require.Regexp(t, `^SELECT `, inv.sql, inv.name)
		require.NotContains(t, inv.sql, ";", inv.name)
	}
	require.Equal(t, wantInvariants, names)
}
