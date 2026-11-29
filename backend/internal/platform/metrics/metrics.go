// Package metrics is the process's Prometheus registry and its /metrics handler (text format; served on
// the internal port only, never routed by the gateway).
//
// The domain counters stay what they are (atomic.Int64 in their package, nothing changes on the request
// path): each package registers a CounterFunc that reads its counter at scrape time.
package metrics

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var registry = func() *prometheus.Registry {
	r := prometheus.NewRegistry()
	r.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	return r
}()

// Registry is the process registry (for new metrics of later tasks).
func Registry() *prometheus.Registry { return registry }

// Handler serves the registry in the Prometheus text format.
func Handler() http.Handler {
	return promhttp.HandlerFor(registry, promhttp.HandlerOpts{})
}

// CounterFunc registers a counter whose value is read from fn at scrape time.
func CounterFunc(name, help string, fn func() float64) {
	registry.MustRegister(prometheus.NewCounterFunc(prometheus.CounterOpts{Name: name, Help: help}, fn))
}

// LabeledCounterFunc registers a counter with one label whose series are read at scrape time: collect
// calls emit once per label value.
func LabeledCounterFunc(name, help, label string, collect func(emit func(value string, n float64))) {
	registry.MustRegister(&labeledCounter{desc: prometheus.NewDesc(name, help, []string{label}, nil), collect: collect})
}

type labeledCounter struct {
	desc    *prometheus.Desc
	collect func(emit func(value string, n float64))
}

func (c *labeledCounter) Describe(ch chan<- *prometheus.Desc) { ch <- c.desc }

func (c *labeledCounter) Collect(ch chan<- prometheus.Metric) {
	c.collect(func(value string, n float64) {
		ch <- prometheus.MustNewConstMetric(c.desc, prometheus.CounterValue, n, value)
	})
}
