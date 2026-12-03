//go:build int

package main

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/dticket/backend/internal/outbox"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/platform/outboxrelay"
	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/internal/wr/config"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

// The controller process under both WR_ORDER_EVENTS values (plan services-split Task 13): an order.paid that
// commerce writes to commerce.outbox frees the buyer's checkout slot within the e2e budget (3 s) — through the
// relay and the waitingroom.orders consumer (kafka, the default), or through the main role's outbox poll
// (outbox, the rollback) — and the process stops within its budget either way.
func TestControllerOrderEventsModes(t *testing.T) {
	for _, mode := range []string{"kafka", "outbox"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			base, rurl := testkit.StartPG(t), testkit.StartRedis(t)
			// the queue's own role and schema (Task 14); the outbox rollback runs with its ops script, as in production
			env := map[string]string{"WR_ROLE": "controller", "DATABASE_URL": testkit.ServiceURL(t, base, "waitingroom"), "REDIS_URL": rurl,
				"APP_ENV": "test", "WR_ORDER_EVENTS": mode, "KAFKA_BROKERS": "127.0.0.1:1"}
			if mode == "outbox" {
				testkit.ApplyOps(t, base, "grant-commerce-outbox-to-wr.sql")
			}
			if mode == "kafka" {
				brokers := testkit.StartKafka(t)
				env["KAFKA_BROKERS"] = brokers
				cl, err := kgo.NewClient(kgo.SeedBrokers(brokers))
				require.NoError(t, err)
				require.NoError(t, kafkax.EnsureTopics(context.Background(), kadm.NewClient(cl), "development"))
				cl.Close()
				// commerce's relay (another process in the stack)
				curl, err := platform.WithSearchPath(base, "commerce")
				require.NoError(t, err)
				cp, err := platform.NewPGPool(context.Background(), curl, 4, 5*time.Second)
				require.NoError(t, err)
				t.Cleanup(cp.Close)
				prod, err := kafkax.NewProducer(kafkax.ProducerConfig{Brokers: []string{brokers}, ClientID: "test"})
				require.NoError(t, err)
				t.Cleanup(prod.Close)
				rctx, rcancel := context.WithCancel(context.Background())
				rdone := make(chan struct{})
				go func() {
					_ = outboxrelay.New(outboxrelay.Options{Pool: cp, Producer: prod, Routes: outboxrelay.CommerceRoutes, Schema: "commerce"}).Run(rctx)
					close(rdone)
				}()
				t.Cleanup(func() { rcancel(); <-rdone })
			}
			cfg, err := config.Load(env)
			require.NoError(t, err)
			pool, err := platform.NewPGPool(context.Background(), base, 4, 5*time.Second)
			require.NoError(t, err)
			t.Cleanup(pool.Close)
			rdb, err := platform.NewRedis(rurl, platform.RedisTuning{})
			require.NoError(t, err)
			t.Cleanup(func() { _ = rdb.Close() })

			// a main session with one admitted buyer
			repo := pg.NewRepo(pool)
			row, err := repo.CreateSession(context.Background(), pg.NewSession{PrequeueAt: time.Now().Add(-time.Hour),
				OpensAt: time.Now().Add(-time.Minute), Rate: 5, CreatedBy: uuid.NewString(), QueueID: core.MainQid}, nil)
			require.NoError(t, err)
			_, err = pool.Exec(context.Background(), `UPDATE waiting_room_session SET state = 'ACTIVE' WHERE id = $1`, row.ID)
			require.NoError(t, err)
			cid, jti := uuid.NewString(), uuid.NewString()
			exp := time.Now().UnixMilli() + 600_000
			require.NoError(t, repo.InsertAdmission(context.Background(), pg.AdmissionRow{JTI: jti, SessionID: row.ID, CustomerID: cid,
				Seq: 1, KID: "k", Token: "jwt", RedeemedAt: time.Now().Add(-2 * time.Minute), ExpiresAt: time.UnixMilli(exp)}))
			k := core.NewKeys(core.MainQid)
			one, tok := int64(1), "jwt"
			require.NoError(t, rdb.HSet(context.Background(), k.Entry(cid), store.EntryToHash(store.Entry{Seq: &one,
				Status: core.EntryAdmitted, Jti: &jti, AdmExp: &exp, AdmJwt: &tok})).Err())
			require.NoError(t, rdb.ZAdd(context.Background(), k.Active, redis.Z{Score: float64(exp), Member: jti}).Err())

			runCtx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- run(runCtx, cfg, runOptions{Log: slog.New(slog.DiscardHandler)}) }()
			time.Sleep(1500 * time.Millisecond) // the main role leads
			if mode == "kafka" { // the consumer group joined and handles records (start-up, not the budget below)
				wid := uuid.NewString()
				require.NoError(t, pgx.BeginFunc(context.Background(), pool, func(tx pgx.Tx) error {
					if _, err := tx.Exec(context.Background(), `SET LOCAL search_path = commerce`); err != nil {
						return err
					}
					return outbox.Add(context.Background(), tx, "order", wid, "order.cancelled", map[string]any{"orderId": wid})
				}))
				require.Eventually(t, func() bool {
					var n int
					_ = pool.QueryRow(context.Background(), `SELECT count(*) FROM waitingroom.carried_order WHERE order_id = $1`, wid).Scan(&n)
					return n == 1
				}, 60*time.Second, 50*time.Millisecond)
			}

			oid := uuid.NewString()
			require.NoError(t, pgx.BeginFunc(context.Background(), pool, func(tx pgx.Tx) error {
				if _, err := tx.Exec(context.Background(), `SET LOCAL search_path = commerce`); err != nil {
					return err
				}
				return outbox.Add(context.Background(), tx, "order", oid, "order.paid", map[string]any{"orderId": oid, "customerId": cid})
			}))
			start := time.Now()
			require.Eventually(t, func() bool {
				_, err := rdb.ZScore(context.Background(), k.Active, jti).Result()
				var rel *time.Time
				_ = pool.QueryRow(context.Background(), `SELECT released_at FROM waiting_room_admission WHERE jti = $1`, jti).Scan(&rel)
				return err == redis.Nil && rel != nil
			}, 3*time.Second, 20*time.Millisecond, "released within 3 s (%s)", mode)
			t.Logf("%s: released %v after the commit", mode, time.Since(start).Round(time.Millisecond))
			if mode == "kafka" {
				// the same handler writes the projection right after the release
				require.Eventually(t, func() bool {
					var st string
					_ = pool.QueryRow(context.Background(), `SELECT status FROM waitingroom.carried_order WHERE order_id = $1`, oid).Scan(&st)
					return st == "PAID"
				}, 2*time.Second, 20*time.Millisecond, "the carried projection saw the order.paid")
			}

			stopAt := time.Now()
			cancel()
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(ShutdownTimeout):
				t.Fatal("controller did not stop within the shutdown budget")
			}
			require.Less(t, time.Since(stopAt), ControllerStopTimeout, strings.ToUpper(mode))
		})
	}
}
