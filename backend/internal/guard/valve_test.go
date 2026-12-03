package guard

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Breaker open (Redis counts as down), holdRate 8 over 4 replicas: the in-process bucket holds 2 tokens.
func TestHoldValve_LocalRateUsesTaskCount(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	b := NewBreaker(func() time.Time { return now })
	for i := 0; i < 5; i++ {
		b.Failure()
	}
	require.True(t, b.IsOpen())
	lim := HoldLimits{HoldBudget: 6, HoldRate: 8}
	v := NewHoldValve(HoldValveOptions{Now: func() time.Time { return now }, Breaker: b, TaskCount: func() int { return 4 },
		Limits: func() HoldLimits { return lim }})
	ctx := context.Background()
	require.NoError(t, v.Check(ctx, "c1", "j1", HoldCheckOpts{}))
	require.NoError(t, v.Check(ctx, "c2", "j2", HoldCheckOpts{}))
	require.Error(t, v.Check(ctx, "c3", "j3", HoldCheckOpts{}), "third hold within the first second is refused")
}
