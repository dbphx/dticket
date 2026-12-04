// Package auditlogtest captures the audit records a test's code emits.
package auditlogtest

import (
	"encoding/json"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/dticket/backend/internal/platform/auditlog"
)

// Recorder holds the records emitted since Capture, as they would be written to Kafka (encoded and masked).
type Recorder struct {
	mu   sync.Mutex
	recs []*kgo.Record
}

// Capture makes a logger that keeps its records the process logger until the test ends. Not for parallel
// tests: the process logger is one.
func Capture(t testing.TB, service string) *Recorder {
	t.Helper()
	rec := &Recorder{}
	l, err := auditlog.New(auditlog.Config{Enabled: true, Service: service, Instance: "test", HashSalt: "test-salt-0123456789",
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Sink: func(r *kgo.Record) {
			rec.mu.Lock()
			rec.recs = append(rec.recs, r)
			rec.mu.Unlock()
		}})
	if err != nil {
		t.Fatalf("auditlog: %v", err)
	}
	prev := auditlog.SetDefault(l)
	t.Cleanup(func() {
		auditlog.SetDefault(prev)
		l.Close()
	})
	return rec
}

// Raw are the Kafka records so far.
func (r *Recorder) Raw() []*kgo.Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*kgo.Record(nil), r.recs...)
}

// Records are the values so far, decoded; kind "" = every kind.
func (r *Recorder) Records(t testing.TB, kind string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, rec := range r.Raw() {
		var m map[string]any
		if err := json.Unmarshal(rec.Value, &m); err != nil {
			t.Fatalf("audit record is not JSON: %v: %s", err, rec.Value)
		}
		if kind == "" || m["kind"] == kind {
			out = append(out, m)
		}
	}
	return out
}

// Wait returns the records of kind once there are at least n (the flusher is asynchronous), failing the test
// after 5 s.
func (r *Recorder) Wait(t testing.TB, kind string, n int) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := r.Records(t, kind)
		if len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("audit records of kind %q: %d, want at least %d: %v", kind, len(got), n, got)
		}
		time.Sleep(2 * time.Millisecond)
	}
}
