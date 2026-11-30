//go:build int

package catalogadmin

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	commercev1 "github.com/dticket/backend/gen/dticket/commerce/v1"
	"github.com/dticket/backend/internal/orders/saleproj"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/wr/adapters"
)

// gatedSale is commerce's SaleStateService in front of the real one: each call reports that it entered, then
// waits for the test's go-ahead (one per call), so the test sees which commands run at the same time.
type gatedSale struct {
	commercev1.SaleStateServiceClient
	entered chan string
	proceed chan struct{}
}

func (g *gatedSale) gate(what string) {
	g.entered <- what
	<-g.proceed
}

func (g *gatedSale) StopSale(ctx context.Context, in *commercev1.StopSaleRequest, o ...grpc.CallOption) (*commercev1.StopSaleResponse, error) {
	g.gate("stop " + in.GetEventId())
	return g.SaleStateServiceClient.StopSale(ctx, in, o...)
}

func (g *gatedSale) CancelEvent(ctx context.Context, in *commercev1.CancelEventRequest, o ...grpc.CallOption) (*commercev1.CancelEventResponse, error) {
	g.gate("cancel " + in.GetEventId())
	return g.SaleStateServiceClient.CancelEvent(ctx, in, o...)
}

// The sale commands of one event run one at a time (from the check before commerce's command to the end of
// catalog's transaction), on the sale lock's own small pool: while a command waits for commerce, it holds no
// connection of the request pool, a second command of the same event waits for it (and then sees its
// result: the stop's repeat is refused as a state transition, the cancel goes on from SOLD_OUT), and a
// command of another event is not held up. A command whose lock does not come within 5 s is 503
// ADMIN_BUSY_RETRY.
func TestSaleCommandsOfOneEventSerialized(t *testing.T) {
	e := startSeatEnv(t)
	a, b := gaEvent(t, e, "khoa-mot"), gaEvent(t, e, "khoa-hai")
	for _, id := range []string{a, b} {
		require.Equal(t, 200, e.api("POST", "/v1/admin/events/"+id+"/start-sale", nil).code)
	}
	lockPool, err := platform.NewPGPool(bg, e.poolURL, 2, 3*time.Second)
	require.NoError(t, err)
	t.Cleanup(lockPool.Close)
	g := &gatedSale{SaleStateServiceClient: saleproj.LocalSaleState(e.commerce, slog.New(slog.DiscardHandler)),
		entered: make(chan string, 4), proceed: make(chan struct{})}
	// a failed assertion must not leave a command parked in the gate (its connections would block the pools'
	// Close): runs before the pools' cleanups
	t.Cleanup(func() {
		for {
			select {
			case g.proceed <- struct{}{}:
			case <-time.After(2 * time.Second):
				return
			}
		}
	})
	rt := chi.NewRouter()
	New(NewRepo(e.pool).WithSaleLockPool(lockPool), adapters.MockStaffAuth{}, slog.New(slog.DiscardHandler)).
		WithSaleState(g).WithSaleControl(saleproj.LocalSaleControl(e.commerce)).Mount(rt)
	post := func(path string) chan *httptest.ResponseRecorder {
		out := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			body := "{}"
			if strings.HasSuffix(path, "/cancel") {
				body = `{"reason":"Huỷ do thời tiết"}`
			}
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Dev-Staff", staff)
			rec := httptest.NewRecorder()
			rt.ServeHTTP(rec, req)
			out <- rec
		}()
		return out
	}

	stopA := post("/v1/admin/events/" + a + "/stop-sale")
	require.Equal(t, "stop "+a, <-g.entered)
	// while commerce works on the stop: the lock is on its own pool, no request connection is held
	require.Equal(t, int32(1), lockPool.Stat().AcquiredConns())
	require.Zero(t, e.pool.Stat().AcquiredConns(), "no request-pool connection across commerce's call")
	cancelA := post("/v1/admin/events/" + a + "/cancel")
	stopA2 := post("/v1/admin/events/" + a + "/stop-sale")
	stopB := post("/v1/admin/events/" + b + "/stop-sale")
	require.Equal(t, "stop "+b, <-g.entered, "another event is not held up")
	select {
	case what := <-g.entered:
		t.Fatalf("%s entered commerce while the stop of %s ran", what, a)
	case <-time.After(300 * time.Millisecond):
	}
	g.proceed <- struct{}{} // stop A
	g.proceed <- struct{}{} // stop B
	require.Equal(t, 200, (<-stopA).Code)
	require.Equal(t, 200, (<-stopB).Code)

	// the two waiting commands of A now run one after the other, each after the other's catalog transaction
	// (from here on every command goes straight through the gate)
	var mu sync.Mutex
	var through []string
	go func() {
		for what := range g.entered {
			mu.Lock()
			through = append(through, what)
			mu.Unlock()
			g.proceed <- struct{}{}
		}
	}()
	rec := <-cancelA
	require.Equal(t, 200, rec.Code, rec.Body.String())
	rec = <-stopA2
	require.Equal(t, 409, rec.Code, "the second stop sees SOLD_OUT or CANCELLED: %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), "INVALID_STATE_TRANSITION")
	mu.Lock()
	require.NotContains(t, through, "stop "+a, "the stop's repeat is refused before commerce")
	mu.Unlock()
	require.Equal(t, "CANCELLED", e.scalar(`SELECT status::text FROM event WHERE id = $1`, a))
	var cancelled bool
	require.NoError(t, e.commerce.QueryRow(bg, `SELECT cancelled FROM sale_event WHERE id = $1`, a).Scan(&cancelled))
	require.True(t, cancelled)
	require.Zero(t, lockPool.Stat().AcquiredConns(), "every lock released")

	// busy: a lock held elsewhere (another catalog instance's command) for longer than 5 s → 503, nothing ran
	held, err := lockPool.Acquire(bg)
	require.NoError(t, err)
	_, err = held.Exec(bg, `SELECT pg_advisory_lock($1::int, hashtext($2))`, saleLockClass, b)
	require.NoError(t, err)
	start := time.Now()
	rec = <-post("/v1/admin/events/" + b + "/resume-sale")
	require.Equal(t, 503, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "ADMIN_BUSY_RETRY")
	require.GreaterOrEqual(t, time.Since(start), 4*time.Second)
	_, err = held.Exec(bg, `SELECT pg_advisory_unlock($1::int, hashtext($2))`, saleLockClass, b)
	require.NoError(t, err)
	held.Release()
	require.Equal(t, "SOLD_OUT", e.scalar(`SELECT status::text FROM event WHERE id = $1`, b))
}
