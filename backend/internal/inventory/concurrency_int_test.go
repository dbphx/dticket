//go:build int

package inventory

import (
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestConcurrentGA is 01 §8.2 C1/C5 in Go: capacity 100, 2 000 buyers at once (07 §8 says 10 000; 2 000 keeps
// CI time), each its own customer, qty 1, each in its own hot tx (LockForSale → CreateHold) on a 50-conn pool.
// Exactly 100 holds succeed; every failure is SOLD_OUT, INSUFFICIENT_QUANTITY or ErrBusy; invariants hold.
func TestConcurrentGA(t *testing.T) {
	ctx, pool := setup(t)
	const capacity, buyers = 100, 2000
	for _, buckets := range []int{1, 8} {
		t.Run(fmt.Sprintf("buckets=%d", buckets), func(t *testing.T) {
			s := seedShow(t, pool, showOpts{Capacity: capacity, Buckets: buckets})
			violationsBefore := CheckViolations.Load()
			start := make(chan struct{})
			var wg sync.WaitGroup
			var mu sync.Mutex
			ok, other := 0, map[string]int{}
			var unexpected []error
			for i := 0; i < buyers; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					_, err := hold(ctx, pool, holdReq(s, newID(), 1, 10))
					mu.Lock()
					defer mu.Unlock()
					if err == nil {
						ok++
						return
					}
					if errors.Is(err, ErrBusy) {
						other["BUSY"]++
						return
					}
					if ie, isInv := AsError(err); isInv && (ie.Code == "SOLD_OUT" || ie.Code == "INSUFFICIENT_QUANTITY") {
						other[ie.Code]++
						return
					}
					unexpected = append(unexpected, err)
				}()
			}
			close(start)
			wg.Wait()
			require.Empty(t, unexpected)
			require.Equal(t, capacity, ok, "failures: %v", other)
			if buckets == 1 {
				require.Equal(t, counters{Held: capacity, Sold: 0, Capacity: capacity}, ttCounters(t, pool, s.TTID))
			} else {
				require.Equal(t, counters{Held: capacity, Sold: 0, Capacity: capacity}, bucketTotals(t, pool, s.TTID))
			}
			var active int
			require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM hold WHERE show_id = $1 AND status = 'ACTIVE'`, s.ShowID).Scan(&active))
			require.Equal(t, capacity, active)
			requireNoViolations(t, pool)
			require.Equal(t, violationsBefore, CheckViolations.Load(), "no conditional update relied on the CHECK")
			t.Logf("buckets=%d ok=%d failures=%v", buckets, ok, other)
		})
	}
}
