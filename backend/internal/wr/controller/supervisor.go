package controller

// Per-event waiting rooms: WR_ROLE=controller runs one controller role per live queue. `main` always runs
// (and, under WR_ORDER_EVENTS=outbox, carries the process's one OrderConsumer); every other queue id that has a non-ENDED session gets
// its own role (leader key wr:{qid}:leader, its own tick, jobs and cfg sync). Once a queue is no longer
// live its role lingers (its tick keeps writing the OFF status), then stops.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

const (
	// SupervisorPoll is how often the supervisor re-reads the live queues.
	SupervisorPoll = 2 * time.Second
	// SupervisorLinger is how long a role outlives its queue (it keeps serving the OFF status meanwhile).
	SupervisorLinger = 10 * time.Minute
	// SupervisorStopTimeout bounds one role's Stop.
	SupervisorStopTimeout = 10 * time.Second
	// liveQueuesTimeout bounds the LiveQueues read (the controller pool has no query timeout).
	liveQueuesTimeout = 5 * time.Second
)

type SupervisorOptions struct {
	Redis   *redis.Client
	Pool    *pgxpool.Pool
	Metrics adapters.MetricsProvider
	// MetricsFor, when set, gives each queue's role its own brake input (GO-API-124 F1: per-queue api health);
	// Metrics is then unused.
	MetricsFor func(qid string) adapters.MetricsProvider
	Events     adapters.EventAvailabilitySource
	// OrderEvents is WR_ORDER_EVENTS (RoleOptions.OrderEventsMode).
	OrderEvents OrderEvents
	// AutoResumeHealthy is WR_AUTO_RESUME_HEALTHY_S (RoleOptions.AutoResumeHealthy; 0 = off).
	AutoResumeHealthy time.Duration
	Logger            *slog.Logger
	// Poll 0 = SupervisorPoll (2 s); Linger 0 = SupervisorLinger (10 min); StopTimeout 0 = 10 s.
	Poll        time.Duration
	Linger      time.Duration
	StopTimeout time.Duration
}

// role is one queue's controller (*Controller).
type role interface {
	Start(ctx context.Context) error
	Stop(ctx context.Context) error
	ID() string
}

type roleEntry struct {
	r role
	// goneSince: when the queue was first seen not live (zero while live)
	goneSince time.Time
}

// Supervisor keeps one controller role per queue in {main} ∪ LiveQueues.
type Supervisor struct {
	o   SupervisorOptions
	log *slog.Logger

	// seams (tests): build a role, read the live queues, tell whether a queue's status is OFF
	newRole func(qid string) (role, error)
	live    func(ctx context.Context) ([]string, error)
	isOff   func(ctx context.Context, qid string) (bool, error)

	mu    sync.Mutex
	roles map[string]*roleEntry
}

func NewSupervisor(o SupervisorOptions) *Supervisor {
	if o.Poll <= 0 {
		o.Poll = SupervisorPoll
	}
	if o.Linger <= 0 {
		o.Linger = SupervisorLinger
	}
	if o.StopTimeout <= 0 {
		o.StopTimeout = SupervisorStopTimeout
	}
	s := &Supervisor{o: o, log: o.Logger, roles: map[string]*roleEntry{}}
	if s.log == nil {
		s.log = slog.Default().With("component", "supervisor")
	}
	var stores *store.Registry
	if o.Redis != nil {
		stores = store.NewRegistry(o.Redis)
	}
	s.newRole = func(qid string) (role, error) {
		metrics := o.Metrics
		if o.MetricsFor != nil {
			metrics = o.MetricsFor(qid)
		}
		return NewRole(RoleOptions{
			Redis: o.Redis, Pool: o.Pool, Metrics: metrics, Events: o.Events, Qid: qid, Stores: stores, OrderEventsMode: o.OrderEvents,
			AutoResumeHealthy: o.AutoResumeHealthy,
			Logger:            s.log.With("qid", qid),
		})
	}
	if o.Pool != nil {
		repo := pg.NewRepo(o.Pool)
		s.live = repo.LiveQueues
	}
	s.isOff = func(ctx context.Context, qid string) (bool, error) {
		raw, ok, err := stores.For(qid).ReadStatus(ctx)
		if err != nil || !ok {
			return !ok && err == nil, err
		}
		var st struct {
			State core.WrState `json:"state"`
		}
		if err := json.Unmarshal([]byte(raw), &st); err != nil {
			return false, err
		}
		return st.State == core.StateOff, nil
	}
	return s
}

// Queues are the queue ids that have a running role, sorted.
func (s *Supervisor) Queues() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.roles))
	for q := range s.roles {
		out = append(out, q)
	}
	sort.Strings(out)
	return out
}

// Run starts the main role, then polls the live queues every Poll until ctx is done; then it stops every
// role (in parallel, each bounded by StopTimeout) and returns. Only a main role that cannot start at all
// is an error; any other role's failure is logged and retried on the next poll.
func (s *Supervisor) Run(ctx context.Context) error {
	if s.newRole == nil || s.live == nil {
		return errors.New("supervisor: Redis and Pool are required")
	}
	if err := s.start(ctx, core.MainQid); err != nil {
		return err
	}
	t := time.NewTicker(s.o.Poll)
	defer t.Stop()
	for {
		s.poll(ctx)
		select {
		case <-ctx.Done():
			return s.stopAll(ctx)
		case <-t.C:
		}
	}
}

// start builds and starts qid's role; the loop lives until Stop, not until ctx.
func (s *Supervisor) start(ctx context.Context, qid string) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("controller role %s panicked: %v", qid, p)
		}
	}()
	r, err := s.newRole(qid)
	if err != nil {
		return fmt.Errorf("controller role %s: %w", qid, err)
	}
	if err := r.Start(context.WithoutCancel(ctx)); err != nil {
		return fmt.Errorf("controller role %s start: %w", qid, err)
	}
	s.mu.Lock()
	s.roles[qid] = &roleEntry{r: r}
	s.mu.Unlock()
	s.log.Info("queue controller started", "qid", qid, "id", r.ID())
	return nil
}

func (s *Supervisor) ensure(ctx context.Context, qid string) {
	s.mu.Lock()
	// a role in the map is always running: only the supervisor stops roles, and it takes them out of the map
	// first; a tick that panics is recovered inside the role's loop (safeTick), so it never stops by itself
	e := s.roles[qid]
	if e != nil {
		e.goneSince = time.Time{}
	}
	s.mu.Unlock()
	if e != nil {
		return
	}
	if err := s.start(ctx, qid); err != nil {
		s.log.Error("queue controller failed to start; retrying on the next poll", "qid", qid, "err", err)
	}
}

func (s *Supervisor) poll(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	s.ensure(ctx, core.MainQid)
	lctx, cancel := context.WithTimeout(ctx, liveQueuesTimeout)
	qs, err := s.live(lctx)
	cancel()
	if err != nil {
		// unknown is not "none live": keep every role as it is
		s.log.Warn("live queues read failed; roles unchanged", "err", err)
		return
	}
	live := map[string]bool{core.MainQid: true}
	for _, q := range qs {
		if !core.ValidQid(q) {
			s.log.Error("live session in an invalid queue id; ignored", "qid", q)
			continue
		}
		live[q] = true
		if q != core.MainQid {
			s.ensure(ctx, q)
		}
	}

	now := time.Now()
	var expired []string
	s.mu.Lock()
	for q, e := range s.roles {
		if live[q] {
			continue
		}
		if e.goneSince.IsZero() {
			e.goneSince = now
			continue
		}
		if now.Sub(e.goneSince) >= s.o.Linger {
			expired = append(expired, q)
		}
	}
	s.mu.Unlock()
	for _, q := range expired {
		// the status must already say OFF (this role's tick, or the leader's elsewhere) before the role goes
		off, err := s.isOff(ctx, q)
		if err != nil || !off {
			s.log.Debug("queue ended but status not OFF yet; role kept", "qid", q, "err", err)
			continue
		}
		s.mu.Lock()
		e := s.roles[q]
		delete(s.roles, q)
		s.mu.Unlock()
		if e != nil {
			s.stopRole(ctx, q, e.r)
		}
	}
}

func (s *Supervisor) stopRole(ctx context.Context, qid string, r role) error {
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.o.StopTimeout)
	defer cancel()
	if err := r.Stop(sctx); err != nil {
		s.log.Error("queue controller stop failed", "qid", qid, "id", r.ID(), "err", err)
		return fmt.Errorf("controller role %s: %w", qid, err)
	}
	s.log.Info("queue controller stopped", "qid", qid, "id", r.ID())
	return nil
}

func (s *Supervisor) stopAll(ctx context.Context) error {
	s.mu.Lock()
	roles := s.roles
	s.roles = map[string]*roleEntry{}
	s.mu.Unlock()
	var wg sync.WaitGroup
	var mu sync.Mutex
	var errs []error
	for q, e := range roles {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.stopRole(ctx, q, e.r); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	return nil
}
