package eventlog

import (
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/dticket/backend/internal/platform/metrics"
)

var (
	metricsOnce     sync.Once
	rowsInserted    *prometheus.CounterVec
	rowsRejected    *prometheus.CounterVec
	recordsSkipped  *prometheus.CounterVec
	insertErrors    prometheus.Counter
	batchSeconds    prometheus.Histogram
	committedOffset *prometheus.GaugeVec
	lagRecords      *prometheus.GaugeVec
)

func registerMetrics() {
	metricsOnce.Do(func() {
		rowsInserted = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "dticket_eventlog_rows_inserted_total",
			Help: "Rows ClickHouse acknowledged in eventlog.events (a replayed record counts again)."}, []string{"topic"})
		rowsRejected = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "dticket_eventlog_rejected_total",
			Help: "Records stored in eventlog.rejected instead of events, by reason: not_json, schema_mismatch, time_out_of_range (decoding), store_refused (ClickHouse refused the row, proven), payload_omitted (the rejected row itself was refused and stored without its payload)."},
			[]string{"topic", "reason"})
		recordsSkipped = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "dticket_eventlog_skipped_total",
			Help: "Records without a value (tombstones of compacted topics): not stored."}, []string{"topic"})
		insertErrors = prometheus.NewCounter(prometheus.CounterOpts{Name: "dticket_eventlog_insert_errors_total",
			Help: "Failed batch inserts into ClickHouse (each is retried; offsets are not committed meanwhile)."})
		batchSeconds = prometheus.NewHistogram(prometheus.HistogramOpts{Name: "dticket_eventlog_batch_seconds",
			Help: "Duration of one acknowledged batch insert.", Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30}})
		committedOffset = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "dticket_eventlog_committed_offset",
			Help: "Next offset of the partition after the last batch this process stored and committed."}, []string{"topic", "partition"})
		lagRecords = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "dticket_eventlog_lag_records",
			Help: "Records of the partition not yet stored and committed by this process (high watermark − committed offset, at its last fetch)."},
			[]string{"topic", "partition"})
		stuck := prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "dticket_eventlog_insert_stuck_seconds",
			Help: "Seconds since the oldest record this process holds unstored was polled (0: nothing held). Normally below the flush interval; it grows while ClickHouse refuses or cannot take the batch (alert above 60)."},
			func() float64 {
				if t := oldestHeld.Load(); t > 0 {
					return time.Since(time.Unix(0, t)).Seconds()
				}
				return 0
			})
		metrics.Registry().MustRegister(rowsInserted, rowsRejected, recordsSkipped, insertErrors, batchSeconds, committedOffset, lagRecords, stuck)
	})
}

// oldestHeld is when the member batch got its first record (unix nanoseconds; 0: the batch is empty).
var oldestHeld atomic.Int64

func partitionLabel(p int32) string { return strconv.FormatInt(int64(p), 10) }
