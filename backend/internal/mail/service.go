package mail

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dticket/backend/internal/jobs"
)

// QueueSend is the job that delivers one email_message.
const QueueSend = "email.send"

// MaxAttempts is how many sends a message gets before it is FAILED (the order is not touched).
const MaxAttempts = 5

// retryDelays is the wait after the n-th failed send (index n-1): the whole schedule spans ~1 h 21 min, so an SMTP
// outage of an hour during an on-sale does not FAIL every ticket mail.
var retryDelays = [...]time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour}

// RetryDelay is the wait before the next send after the n-th failed attempt (n ≥ 1; the last step repeats).
func RetryDelay(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	if attempts > len(retryDelays) {
		attempts = len(retryDelays)
	}
	return retryDelays[attempts-1]
}

// maxErrLen bounds email_message.last_error.
const maxErrLen = 500

type sendJob struct {
	MessageID string `json:"messageId"`
}

// EnqueueSend queues the delivery of message id in the caller's tx (dedupe "email.send:{id}").
func EnqueueSend(ctx context.Context, tx pgx.Tx, id string, at time.Time) error {
	return jobs.Enqueue(ctx, tx, QueueSend, QueueSend+":"+id, sendJob{MessageID: id}, at)
}

// EnqueueResend queues one more delivery of message id (a staff resend): the old job row keeps its dedupe key,
// so this one gets a fresh key.
func EnqueueResend(ctx context.Context, tx pgx.Tx, id string, at time.Time) error {
	return jobs.Enqueue(ctx, tx, QueueSend, QueueSend+":"+id+":"+uuid.NewString(), sendJob{MessageID: id}, at)
}

// Service runs the email.send job.
type Service struct {
	pool   *pgxpool.Pool
	sender Sender
	log    *slog.Logger
	now    func() time.Time
}

func NewService(pool *pgxpool.Pool, sender Sender, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{pool: pool, sender: sender, log: log, now: time.Now}
}

// Register adds the email.send handler (lease 1 min: a send is bounded by the SMTP timeouts, ≤ 40 s).
func (s *Service) Register(r *jobs.Runner) { r.Handle(QueueSend, s.HandleSend, time.Minute, 4) }

// HandleSend delivers one QUEUED message: success → SENT / LOGGED with sent_at; a failure counts an attempt
// (last_error kept) and retries on RetryDelay (1 min, 5 min, 15 min, 1 h) until MaxAttempts, then the message is FAILED; a
// permanent failure (IsPermanent) is FAILED at once. A send cut by the lease deadline counts as a failure; one
// cut by the runner's shutdown does not.
// Any other status is done (idempotent). The row is not locked during the send (no tx held over the
// network); the finishing updates are conditional on status QUEUED.
func (s *Service) HandleSend(ctx context.Context, payload json.RawMessage) error {
	var j sendJob
	if err := json.Unmarshal(payload, &j); err != nil || j.MessageID == "" {
		s.log.Error("email.send: bad payload", "payload", string(payload))
		return nil // never retried: it cannot succeed
	}
	var m Message
	var status string
	err := s.pool.QueryRow(ctx, `SELECT id::text, to_addr, subject, html, text, status FROM email_message WHERE id = $1`,
		j.MessageID).Scan(&m.ID, &m.To, &m.Subject, &m.HTML, &m.Text, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		s.log.Warn("email.send: no such message", "messageId", j.MessageID)
		return nil
	}
	if err != nil {
		return err
	}
	if status != "QUEUED" {
		return nil
	}
	d, serr := s.sender.Send(ctx, m)
	if serr != nil && errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err() // runner shutdown: not the message's fault, the job is retried after its lease
	}
	// the finishing writes outlive a send cut by the lease deadline: the row must not stay QUEUED behind a job
	// that the runner then reschedules or dead-letters
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if serr == nil {
		_, err := s.pool.Exec(wctx, `UPDATE email_message SET status = $2, sent_at = $3, last_error = NULL
            WHERE id = $1 AND status = 'QUEUED'`, m.ID, string(d), s.now())
		return err
	}
	limit := MaxAttempts
	if IsPermanent(serr) {
		limit = 0 // a retry cannot fix it: FAILED at once
	}
	var attempts int
	if err := s.pool.QueryRow(wctx, `UPDATE email_message SET attempts = attempts + 1, last_error = $2,
        status = CASE WHEN attempts + 1 >= $3 THEN 'FAILED' ELSE status END
        WHERE id = $1 AND status = 'QUEUED' RETURNING attempts, status`, m.ID, truncate(MaskErr(serr), maxErrLen), limit).
		Scan(&attempts, &status); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // finished elsewhere meanwhile
		}
		return err
	}
	if status == "FAILED" {
		s.log.Error("email.send: failed permanently", "messageId", m.ID, "attempts", attempts, "permanent", limit == 0, "err", MaskErr(serr))
		return nil
	}
	s.log.Warn("email.send: failed, will retry", "messageId", m.ID, "attempts", attempts, "err", MaskErr(serr))
	return jobs.ErrRetryAt{At: s.now().Add(RetryDelay(attempts))}
}

// truncate cuts s to at most n bytes on a rune boundary.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}
