package tickets

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dticket/backend/internal/jobs"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/platform/outboxrelay"
	"github.com/dticket/backend/internal/tickets/qr"
)

// RunOptions configures Run.
type RunOptions struct {
	// Pool reaches the ticketing schema through its search_path (svc_ticketing in cmd/ticketing; the owner
	// with search_path=ticketing in cmd/api's TICKETING_MODE=inprocess).
	Pool     *pgxpool.Pool
	Brokers  []string
	Producer *kafkax.Producer // the relay's (ticketing.outbox → dticket.ticketing.ticket.v1)
	Log      *slog.Logger
	// OnIssued: Service.OnIssued.
	OnIssued IssuedHook
	// PollInterval of the job runner (0 = the runner's default).
	PollInterval time.Duration
	// KafkaSecurity is the client security of the consumers (zero = plaintext).
	KafkaSecurity kafkax.Security
	// RelayHolder names the relay in its lease row ("" = host-pid-random).
	RelayHolder string
	// Signer signs the ticket QRs (LoadSigner); nil only in development: tickets.issue then fails and retries.
	// Run records its public keys in ticket_signing_key first (SyncSigningKeys).
	Signer *qr.Signer
	// Dev: development / test (SyncSigningKeys accepts a kid whose dev key was regenerated).
	Dev bool
}

// Run is ticketing: the order consumer (group ticketing), the show schedule projection (group
// ticketing.show-schedule, catalog.event.state → show_schedule), the tickets.issue job runner (with the periodic
// tickets.sign_missing), the relay of the
// ticketing outbox and the hourly cleanups (outbox / inbox; order snapshots past Retention, order states kept). It returns when ctx is done and all of them have stopped. Kafka
// down: the consumer waits, jobs already queued are issued, tickets.issued rows wait in the outbox.
func Run(ctx context.Context, o RunOptions) error {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.Signer != nil {
		if err := SyncSigningKeys(ctx, o.Pool, o.Signer, o.Dev, o.Log); err != nil {
			return fmt.Errorf("ticket signing keys: %w", err)
		}
	}
	cons, err := kafkax.NewConsumer(NewConsumer(o.Pool, o.Log).Config(o.Brokers).WithSecurity(o.KafkaSecurity))
	if err != nil {
		return err
	}
	// catalog.event.state → show_schedule (group ticketing.show-schedule, blocking: no DLQ)
	sched, err := kafkax.NewConsumer((&ScheduleProjection{Pool: o.Pool, Log: o.Log}).Config(o.Brokers).WithSecurity(o.KafkaSecurity))
	if err != nil {
		return err
	}
	runner := jobs.NewRunner(o.Pool, o.Log)
	if o.PollInterval > 0 {
		runner.PollInterval = o.PollInterval
	}
	svc := NewService(o.Pool, o.Log)
	svc.OnIssued = o.OnIssued
	svc.Signer = o.Signer
	svc.Register(runner)
	runner.Every("outbox.cleanup", time.Hour, func(ctx context.Context) error {
		_, err := outboxrelay.Cleanup(ctx, o.Pool)
		return err
	})
	runner.Every("tickets.retention", time.Hour, func(ctx context.Context) error {
		_, err := CleanupOrders(ctx, o.Pool)
		return err
	})
	relay := outboxrelay.New(outboxrelay.Options{Pool: o.Pool, Producer: o.Producer, Routes: outboxrelay.TicketingRoutes,
		Schema: Schema, Holder: o.RelayHolder, Log: o.Log})
	var wg sync.WaitGroup
	for _, f := range []func(context.Context) error{cons.Run, sched.Run, runner.Run, relay.Run} {
		wg.Add(1)
		go func() { defer wg.Done(); _ = f(ctx) }()
	}
	o.Log.Info("ticketing running", "group", ConsumerGroup, "topic", TopicOrder, "scheduleGroup", ScheduleGroup)
	wg.Wait()
	return nil
}
