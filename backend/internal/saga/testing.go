package saga

import "time"

// AdvanceForTest exposes advance to the definitions' table tests (orders, payments).
func AdvanceForTest(def Definition, cur *Row, steps []StepRow, ev Event, cutoff, now time.Time) Decision {
	return advance(def, cur, steps, ev, cutoff, now)
}
