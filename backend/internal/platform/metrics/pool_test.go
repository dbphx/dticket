package metrics

import (
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func scrape(t *testing.T) string {
	t.Helper()
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	b, _ := io.ReadAll(rec.Result().Body)
	return string(b)
}

func TestPoolGaugesCarryDbInstancePoolLabels(t *testing.T) {
	RegisterPool("catalog", "pg-wrcat", "request", func() PoolSnapshot {
		return PoolSnapshot{Acquired: 3, Idle: 2, Total: 5, Max: 10, AcquireCount: 100, AcquireDuration: 1500 * time.Millisecond, EmptyAcquireCount: 4}
	})
	RegisterPool("catalog", "pg-wrcat", "sale_lock", func() PoolSnapshot { return PoolSnapshot{Acquired: 1, Total: 1, Max: 4} })
	out := scrape(t)
	for _, want := range []string{
		`dticket_pg_pool_acquired_conns{db="catalog",pg_instance="pg-wrcat",pool="request"} 3`,
		`dticket_pg_pool_idle_conns{db="catalog",pg_instance="pg-wrcat",pool="request"} 2`,
		`dticket_pg_pool_total_conns{db="catalog",pg_instance="pg-wrcat",pool="request"} 5`,
		`dticket_pg_pool_max_conns{db="catalog",pg_instance="pg-wrcat",pool="request"} 10`,
		`dticket_pg_pool_acquire_total{db="catalog",pg_instance="pg-wrcat",pool="request"} 100`,
		`dticket_pg_pool_acquire_duration_seconds_total{db="catalog",pg_instance="pg-wrcat",pool="request"} 1.5`,
		`dticket_pg_pool_empty_acquire_total{db="catalog",pg_instance="pg-wrcat",pool="request"} 4`,
		`dticket_pg_pool_max_conns{db="catalog",pg_instance="pg-wrcat",pool="sale_lock"} 4`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s in:\n%s", want, out)
		}
	}
}

func TestPoolEmptyInstanceIsUnknown(t *testing.T) {
	RegisterPool("identity", "", "main", func() PoolSnapshot { return PoolSnapshot{Max: 10} })
	if out := scrape(t); !strings.Contains(out, `dticket_pg_pool_max_conns{db="identity",pg_instance="unknown",pool="main"} 10`) {
		t.Errorf("no unknown instance:\n%s", out)
	}
}

func TestPoolDuplicateRegistrationReplacesWithoutPanic(t *testing.T) {
	RegisterPool("ticketing", "pg-core", "main", func() PoolSnapshot { return PoolSnapshot{Max: 1} })
	RegisterPool("ticketing", "pg-core", "main", func() PoolSnapshot { return PoolSnapshot{Max: 8} })
	out := scrape(t)
	if strings.Count(out, `dticket_pg_pool_max_conns{db="ticketing",pg_instance="pg-core",pool="main"}`) != 1 ||
		!strings.Contains(out, `pg_instance="pg-core",pool="main"} 8`) {
		t.Errorf("latest registration must win, once:\n%s", out)
	}
}

func TestPoolSnapshotPanicDoesNotBreakScrape(t *testing.T) {
	RegisterPool("notification", "pg-core", "main", func() PoolSnapshot { panic("closed") })
	if out := scrape(t); !strings.Contains(out, "go_goroutines") {
		t.Errorf("scrape broken:\n%s", out)
	}
}
