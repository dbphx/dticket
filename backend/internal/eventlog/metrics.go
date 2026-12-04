package eventlog

import (
	"strconv"
	"sync"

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
			Help: "Records that could not be decoded and were stored in eventlog.rejected."}, []string{"topic"})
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
		metrics.Registry().MustRegister(rowsInserted, rowsRejected, recordsSkipped, insertErrors, batchSeconds, committedOffset, lagRecords)
	})
}

func partitionLabel(p int32) string { return strconv.FormatInt(int64(p), 10) }
