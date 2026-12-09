package metrics

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// PoolSnapshot is the pgxpool.Stat values the pool gauges export. pgxpool.Stat cannot be built or faked outside
// pgx (unexported fields), so RegisterPool takes a function returning plain values; platform adapts a real
// *pgxpool.Pool to it.
type PoolSnapshot struct {
	Acquired, Idle, Total, Max int32
	AcquireCount               int64
	AcquireDuration            time.Duration
	EmptyAcquireCount          int64
}

type poolKey struct{ db, instance, pool string }

var pools = func() *poolCollector {
	c := &poolCollector{snaps: map[poolKey]func() PoolSnapshot{}}
	// pg_instance, not instance: Prometheus sets instance on every scraped series (the target), and a series label of
	// that name would be stored as exported_instance
	lbl := []string{"db", "pg_instance", "pool"}
	c.acquired = prometheus.NewDesc("dticket_pg_pool_acquired_conns", "Connections of the pgx pool in use.", lbl, nil)
	c.idle = prometheus.NewDesc("dticket_pg_pool_idle_conns", "Idle connections of the pgx pool.", lbl, nil)
	c.total = prometheus.NewDesc("dticket_pg_pool_total_conns", "Open connections of the pgx pool.", lbl, nil)
	c.max = prometheus.NewDesc("dticket_pg_pool_max_conns", "Configured maximum connections of the pgx pool.", lbl, nil)
	c.acquires = prometheus.NewDesc("dticket_pg_pool_acquire_total", "Cumulative successful acquires from the pgx pool.", lbl, nil)
	c.acquireSec = prometheus.NewDesc("dticket_pg_pool_acquire_duration_seconds_total", "Cumulative time spent acquiring connections (pool wait).", lbl, nil)
	c.empty = prometheus.NewDesc("dticket_pg_pool_empty_acquire_total", "Cumulative acquires that had to wait because no idle connection was free.", lbl, nil)
	registry.MustRegister(c)
	return c
}()

// RegisterPool exports the gauges of one pgx pool, read from snap at scrape time, labelled with the pool's
// verified database db, the Postgres instance pg_instance (empty → "unknown") and the pool's name within its
// service. Registering the same (db, instance, pool) again replaces the earlier registration (never panics). A
// registration is never removed: a closed pgxpool still answers Stat (no panic), so its series stay, at zero
// connections. A snap that does panic only drops that pool from the scrape.
func RegisterPool(db, instance, pool string, snap func() PoolSnapshot) {
	if instance == "" {
		instance = "unknown"
	}
	pools.mu.Lock()
	pools.snaps[poolKey{db, instance, pool}] = snap
	pools.mu.Unlock()
}

type poolCollector struct {
	mu                                                      sync.Mutex
	snaps                                                   map[poolKey]func() PoolSnapshot
	acquired, idle, total, max, acquires, acquireSec, empty *prometheus.Desc
}

func (c *poolCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{c.acquired, c.idle, c.total, c.max, c.acquires, c.acquireSec, c.empty} {
		ch <- d
	}
}

func (c *poolCollector) Collect(ch chan<- prometheus.Metric) {
	c.mu.Lock()
	snaps := make(map[poolKey]func() PoolSnapshot, len(c.snaps))
	for k, f := range c.snaps {
		snaps[k] = f
	}
	c.mu.Unlock()
	for k, f := range snaps {
		s, ok := safeSnap(f)
		if !ok {
			continue
		}
		l := []string{k.db, k.instance, k.pool}
		g, ct := prometheus.GaugeValue, prometheus.CounterValue
		ch <- prometheus.MustNewConstMetric(c.acquired, g, float64(s.Acquired), l...)
		ch <- prometheus.MustNewConstMetric(c.idle, g, float64(s.Idle), l...)
		ch <- prometheus.MustNewConstMetric(c.total, g, float64(s.Total), l...)
		ch <- prometheus.MustNewConstMetric(c.max, g, float64(s.Max), l...)
		ch <- prometheus.MustNewConstMetric(c.acquires, ct, float64(s.AcquireCount), l...)
		ch <- prometheus.MustNewConstMetric(c.acquireSec, ct, s.AcquireDuration.Seconds(), l...)
		ch <- prometheus.MustNewConstMetric(c.empty, ct, float64(s.EmptyAcquireCount), l...)
	}
}

func safeSnap(f func() PoolSnapshot) (s PoolSnapshot, ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	return f(), true
}
