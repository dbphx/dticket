package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
)

// QueueHealthTTL bounds how long the leader's health report outlives it: a report older than this is gone, and the
// admin then says "unknown" (no leader is ticking this queue).
const QueueHealthTTL = 10 * time.Second

// QueueHealth is the queue controller leader's view of its dependencies (GO-API-136), written every tick to
// wr:{qid}:queueHealth (STRING JSON, TTL QueueHealthTTL) and read by the admin API. Queue-internal: not part of the
// wrredis contract (commerce never reads it), never shown to buyers.
type QueueHealth struct {
	// AtMs is the controller's wall clock when written.
	AtMs int64 `json:"atMs"`
	// Pg is "ok" or "down": whether the leader's PG calls of the latest tick all succeeded.
	Pg string `json:"pg"`
	// WriterLagMs is the ticket writers' lag the leader last read (nil = not read).
	WriterLagMs *int64 `json:"writerLagMs,omitempty"`
	// PauseReason is the cause of an automatic hard pause this leader holds but PG has not recorded yet.
	PauseReason *string `json:"pauseReason,omitempty"`
	// AutoResumeAfterS is WR_AUTO_RESUME_HEALTHY_S (0 = auto-resume off).
	AutoResumeAfterS int64 `json:"autoResumeAfterS"`
	// HealthySinceMs / ResumesAtMs: while the session is auto-paused, when its cause became healthy (controller
	// clock) and when the leader will resume it if it stays so; nil while unhealthy (or not auto-paused).
	HealthySinceMs *int64 `json:"healthySinceMs,omitempty"`
	ResumesAtMs    *int64 `json:"resumesAtMs,omitempty"`
}

func (s *Store) queueHealthKey() string { return s.K.Prefix + "queueHealth" }

// WriteQueueHealth stores the leader's report (plain SET with a TTL: a report is a snapshot, the last writer wins).
func (s *Store) WriteQueueHealth(ctx context.Context, h QueueHealth) error {
	b, err := json.Marshal(h)
	if err != nil {
		return err
	}
	return s.r.Set(ctx, s.queueHealthKey(), b, QueueHealthTTL).Err()
}

// ReadQueueHealth returns the latest report; nil when there is none (no leader within QueueHealthTTL).
func (s *Store) ReadQueueHealth(ctx context.Context) (*QueueHealth, error) {
	v, err := s.r.Get(ctx, s.queueHealthKey()).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var h QueueHealth
	if err := json.Unmarshal(v, &h); err != nil {
		return nil, err
	}
	return &h, nil
}
