// Package notification is the notification service (plan services-split Task 6): the ticket e-mail from
// tickets.issued (group notification, internal/mail), its delivery (job email.send over SMTP, or LOGGED) and
// the backoffice e-mail routes (notification/admin), all on the notification schema.
package notification

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dticket/backend/internal/jobs"
	"github.com/dticket/backend/internal/mail"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/platform/outboxrelay"
)

// Schema is the PG schema of the service (role svc_notification).
const Schema = "notification"

// RunOptions configures Run.
type RunOptions struct {
	// Pool reaches the notification schema through its search_path (svc_notification in cmd/notification; the
	// owner with search_path=notification in the api's NOTIFICATION_MODE=inprocess).
	Pool    *pgxpool.Pool
	Brokers []string
	// Sender delivers email.send (SMTP, or mail.LogSender: kept as LOGGED).
	Sender mail.Sender
	Log    *slog.Logger
	// WebBaseURL is the buyer web's origin (WEB_BASE_URL, mail.ParseWebBaseURL): the ticket e-mail links to
	// {WebBaseURL}/tickets.
	WebBaseURL string
	// KafkaSecurity is the client security of the consumer (zero = plaintext).
	KafkaSecurity kafkax.Security
	// PollInterval of the job runner (0 = the runner's default).
	PollInterval time.Duration
}

// Run is the background half of notification: the tickets.issued consumer (group notification, DLQ), the
// email.send job runner and the hourly inbox / outbox cleanup. It returns when ctx is done and all of them
// have stopped. Kafka down: the consumer waits; queued messages are still delivered.
func Run(ctx context.Context, o RunOptions) error {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	mc := mail.NewConsumer(o.Pool, o.Log)
	mc.WebBaseURL = o.WebBaseURL
	cons, err := kafkax.NewConsumer(mc.Config(o.Brokers).WithSecurity(o.KafkaSecurity))
	if err != nil {
		return err
	}
	runner := jobs.NewRunner(o.Pool, o.Log)
	if o.PollInterval > 0 {
		runner.PollInterval = o.PollInterval
	}
	mail.NewService(o.Pool, o.Sender, o.Log).Register(runner)
	runner.Every("outbox.cleanup", time.Hour, func(ctx context.Context) error {
		_, err := outboxrelay.Cleanup(ctx, o.Pool)
		return err
	})
	var wg sync.WaitGroup
	for _, f := range []func(context.Context) error{cons.Run, runner.Run} {
		wg.Add(1)
		go func() { defer wg.Done(); _ = f(ctx) }()
	}
	o.Log.Info("notification running", "group", mail.ConsumerGroup, "topic", mail.TopicTicket)
	wg.Wait()
	return nil
}
