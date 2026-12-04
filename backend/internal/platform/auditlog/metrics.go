package auditlog

import (
	"sync"
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/dticket/backend/internal/platform/metrics"
)

var (
	metricsOnce sync.Once
	emitted     atomic.Int64
	produced    atomic.Int64
	dropped     = func() map[string]*atomic.Int64 {
		m := map[string]*atomic.Int64{}
		for _, r := range reasons {
			m[r] = new(atomic.Int64)
		}
		return m
	}()
	// queueLen reads the length of the process logger's queue.
	queueLen atomic.Value // func() int
)

// Dropped is auditlog_dropped_total{reason} of this process (tests, the load check).
func Dropped(reason string) int64 {
	if c := dropped[reason]; c != nil {
		return c.Load()
	}
	return 0
}

// Emitted and Produced are auditlog_emitted_total and auditlog_produced_total of this process.
func Emitted() int64  { return emitted.Load() }
func Produced() int64 { return produced.Load() }

func registerMetrics() {
	metricsOnce.Do(func() {
		metrics.CounterFunc("auditlog_emitted_total", "Audit records accepted by Emit (queued).", func() float64 { return float64(emitted.Load()) })
		metrics.CounterFunc("auditlog_produced_total", "Audit records a Kafka broker acknowledged.", func() float64 { return float64(produced.Load()) })
		metrics.LabeledCounterFunc("auditlog_dropped_total",
			"Audit records dropped, by reason: queue_full, kafka (not delivered in time, or the client's buffer was full), encode, too_large, shutdown, panic.",
			"reason", func(emit func(string, float64)) {
				for _, r := range reasons {
					emit(r, float64(dropped[r].Load()))
				}
			})
		metrics.Registry().MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "auditlog_queue_length",
			Help: "Audit records waiting to be encoded."}, func() float64 {
			if f, ok := queueLen.Load().(func() int); ok {
				return float64(f())
			}
			return 0
		}))
	})
}
