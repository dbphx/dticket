// Package httpapi is the queue-http role: the public waiting-room API (spec 06
// §7.1–7.5), the internal routes, and the http-owned background work (ticket writer, writer lag, flags).
package httpapi

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/admin"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/keys"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

// HTTPPGQueryTimeout is HTTP_PG_QUERY_TIMEOUT_MS (main.ts): the http role's pool fails a PG call rather than
// waiting silently (redeem INSERTs synchronously, and a reservation older than 5 s without a PG row is
// treated as stranded by the next request). Applied by DeadlineRepo.
const HTTPPGQueryTimeout = 3 * time.Second

// Store is the Redis surface the http role uses (*store.Store).
type Store interface {
	ReadCfg(ctx context.Context) (*store.WrCfg, error)
	ReadStatus(ctx context.Context) (string, bool, error)
	GetEntry(ctx context.Context, cid string) (*store.Entry, error)
	Join(ctx context.Context, cid string, ticketSeq *int64) (store.JoinOutcome, error)
	Redeem(ctx context.Context, cid string, ticketSeq int64, jti string) (store.RedeemOutcome, error)
	PendingAdmission(ctx context.Context, cid string) (*store.PendingAdmission, error)
	RollbackAdmission(ctx context.Context, cid, jti string) (bool, error)
	ReleaseReservation(ctx context.Context, cid, jti string, status core.EntryStatus) (core.EntryStatus, error)
	SettleAdmission(ctx context.Context, cid, oldJti, jti string, expMs int64, token string) (bool, error)
	CommitAdmission(ctx context.Context, cid, jti, admJwt string) (bool, error)
	CidRevoked(ctx context.Context, cid string) (bool, error)
	Leave(ctx context.Context, cid string) (bool, error)
	ReleaseAdmission(ctx context.Context, cid, jti string) (bool, error)
	StatsWindow(ctx context.Context, fromSec, toSec int64) (map[store.StatsField]int64, error)
	PublishFailoverEvent(ctx context.Context, ev adapters.RedisEvent) error
}

// Repo is the PG surface the http role uses (*pg.Repo). NewServer wraps it in a DeadlineRepo.
type Repo interface {
	LiveSession(ctx context.Context, qid string) (*pg.SessionRow, error)
	AdmissionForSeq(ctx context.Context, sessionID, cid string, seq int64) (*pg.AdmissionRow, error)
	InsertAdmission(ctx context.Context, a pg.AdmissionRow) error
	ReleaseAdmission(ctx context.Context, sessionID, cid, jti string) (bool, error)
	// LiveQueueSessions: every queue with a live session and its prequeue_at (the live-queue snapshot).
	LiveQueueSessions(ctx context.Context) ([]pg.LiveQueue, error)
	Pool() *pgxpool.Pool
}

// Signer mints admission JWTs (keys.AdmissionSigner via NewSigner).
type Signer interface {
	Sign(ctx context.Context, c keys.AdmissionClaims) (string, error)
	JWKS() []byte
	Kid() string
}

type admissionSigner struct{ *keys.AdmissionSigner }

func (s admissionSigner) Kid() string { return s.ActiveKid }

// NewSigner adapts *keys.AdmissionSigner to Signer.
func NewSigner(s *keys.AdmissionSigner) Signer { return admissionSigner{s} }

// Writer is the ticket writer the http role owns (*pg.TicketWriter).
type Writer interface {
	// Enqueue returns pg.ErrBufferFull (wrapped) when the buffer is full → 503 (ruling 8).
	Enqueue(sessionID string, row pg.TicketRow) error
	Start()
	Stop(ctx context.Context) error
	LagMs() int64
}

// EntryRestorer is the surface of controller.EntryRestorer the http role calls (ruling R1).
type EntryRestorer interface {
	RestoreEntryFromPG(ctx context.Context, sessionID, cid string, ticketSeq *int64) (*store.Entry, error)
}

// Deps is everything the http role needs (deps.ts HttpDeps); cmd/queue builds it from config, tests by hand.
type Deps struct {
	Redis    redis.Cmdable
	Store    Store
	Repo     Repo
	Ring     core.TicketKeyring
	Signer   Signer
	Adapters adapters.Adapters
	// Blocked: the session-independent block marker (blocklist.Checker.Blocked, round 4 I2); nil = the
	// token's blocked claim only.
	Blocked func(ctx context.Context, cid string) (bool, error)
	// Customers is identity's customer administration (admin.GRPCCustomers): the admin block / unblock.
	Customers admin.CustomerAdmin
	// Writer is started by NewServer and stopped (final flush) by Server.Close.
	Writer Writer
	// Restorer should read PG through a DeadlineRepo (controller.NewEntryRestorer(st, NewDeadlineRepo(repo, 0), nil));
	// the service also caps the whole restore at 3 × PGTimeout. It is the restorer of queue Qid (on Store).
	Restorer EntryRestorer
	// RestorerFor builds the restorer of another queue on that queue's store; nil = controller.NewEntryRestorer
	// on the DeadlineRepo around Repo (needs Repo to be a *pg.Repo or to have its restorer reads).
	RestorerFor func(qid string, st *store.Store) EntryRestorer
	// InternalToken guards POST /internal/redis-events; "" = always 401.
	InternalToken string
	// NodeEnv "production" disables the /internal/dev/* routes.
	NodeEnv string
	// InstanceID is the field name in `wr:{qid}:writerLag`.
	InstanceID string
	// Qid is the default queue (no `q`), served on Store/Restorer; every other queue gets a store of its own.
	// The writer lag and the dev health hash are global and stay under this queue's keys.
	Qid string
	// TrustProxyHops (nil = 1, the TS default) or TrustProxyCIDRs (non-nil wins): Fastify trustProxy. The
	// client IP is the address the trusted proxy appended, never a client-supplied X-Forwarded-For entry.
	TrustProxyHops  *int
	TrustProxyCIDRs []string
	// TrustCloudfrontHeader prefers CloudFront-Viewer-Address (only behind CloudFront, which overwrites it).
	TrustCloudfrontHeader bool
	// AdminEnabled: admin routes (spec 06 §7.7, internal/wr/admin); nil = on unless NodeEnv is production.
	// Production deployments that set it must also restrict /admin/* at the edge.
	AdminEnabled *bool
	// AdminRepo / AdminStore are the admin API's PG and Redis; nil = Repo / Store when they implement
	// admin.Repo / admin.Store (*pg.Repo and *store.Store do). Admin PG calls get the PGTimeout deadline.
	AdminRepo  admin.Repo
	AdminStore admin.Store
	// WriterLagInterval: 0 = 5 s.
	WriterLagInterval time.Duration
	// PGTimeout: deadline of every PG call on the http path; 0 = HTTPPGQueryTimeout.
	PGTimeout time.Duration
	Log       *slog.Logger
	// AccountLimits: per-account limits of /me, /redeem, /release (GO-API-124 F6); zero = DefaultAccountLimits.
	AccountLimits AccountLimits
	// FlagChallengeScore: the session flag score at which redeem requires Turnstile (WR_FLAG_CHALLENGE_SCORE);
	// 0 = DefaultFlagChallengeScore, negative = off (GO-API-124 F7).
	FlagChallengeScore int
	// AfterReserve is a test hook: called right after redeem.lua reserved an admission.
	AfterReserve func(cid, jti string)
}

// DeadlineRepo runs every PG call under its own deadline (the TS http pool's query_timeout).
type DeadlineRepo struct {
	inner   Repo
	restore restorerRepo
	timeout time.Duration
}

// restorerRepo is the extra surface controller.EntryRestorer reads (satisfied by *pg.Repo).
type restorerRepo interface {
	Ticket(ctx context.Context, sessionID, cid string) (*pg.TicketRow, error)
	IsRevoked(ctx context.Context, sessionID, cid string) (bool, error)
	ActiveAdmissionFor(ctx context.Context, sessionID, cid string, now time.Time) (*pg.AdmissionRow, error)
}

// NewDeadlineRepo wraps r; timeout 0 = HTTPPGQueryTimeout. The restorer methods work when r also has them
// (*pg.Repo does).
func NewDeadlineRepo(r Repo, timeout time.Duration) *DeadlineRepo {
	if d, ok := r.(*DeadlineRepo); ok {
		return d
	}
	if timeout <= 0 {
		timeout = HTTPPGQueryTimeout
	}
	rr, _ := r.(restorerRepo)
	return &DeadlineRepo{inner: r, restore: rr, timeout: timeout}
}

func (d *DeadlineRepo) ctx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, d.timeout)
}

func (d *DeadlineRepo) LiveSession(ctx context.Context, qid string) (*pg.SessionRow, error) {
	ctx, cancel := d.ctx(ctx)
	defer cancel()
	return d.inner.LiveSession(ctx, qid)
}

func (d *DeadlineRepo) AdmissionForSeq(ctx context.Context, sessionID, cid string, seq int64) (*pg.AdmissionRow, error) {
	ctx, cancel := d.ctx(ctx)
	defer cancel()
	return d.inner.AdmissionForSeq(ctx, sessionID, cid, seq)
}

func (d *DeadlineRepo) InsertAdmission(ctx context.Context, a pg.AdmissionRow) error {
	ctx, cancel := d.ctx(ctx)
	defer cancel()
	return d.inner.InsertAdmission(ctx, a)
}

func (d *DeadlineRepo) ReleaseAdmission(ctx context.Context, sessionID, cid, jti string) (bool, error) {
	ctx, cancel := d.ctx(ctx)
	defer cancel()
	return d.inner.ReleaseAdmission(ctx, sessionID, cid, jti)
}

func (d *DeadlineRepo) LiveQueueSessions(ctx context.Context) ([]pg.LiveQueue, error) {
	ctx, cancel := d.ctx(ctx)
	defer cancel()
	return d.inner.LiveQueueSessions(ctx)
}

func (d *DeadlineRepo) Pool() *pgxpool.Pool { return d.inner.Pool() }

// hasRestorerReads: the restorer methods below work (the wrapped repo has them).
func (d *DeadlineRepo) hasRestorerReads() bool { return d.restore != nil }

// Exec runs one statement on the pool under the deadline (flag batches).
func (d *DeadlineRepo) Exec(ctx context.Context, sql string, args ...any) error {
	ctx, cancel := d.ctx(ctx)
	defer cancel()
	_, err := d.inner.Pool().Exec(ctx, sql, args...)
	return err
}

func (d *DeadlineRepo) Ticket(ctx context.Context, sessionID, cid string) (*pg.TicketRow, error) {
	ctx, cancel := d.ctx(ctx)
	defer cancel()
	return d.restore.Ticket(ctx, sessionID, cid)
}

func (d *DeadlineRepo) IsRevoked(ctx context.Context, sessionID, cid string) (bool, error) {
	ctx, cancel := d.ctx(ctx)
	defer cancel()
	return d.restore.IsRevoked(ctx, sessionID, cid)
}

func (d *DeadlineRepo) ActiveAdmissionFor(ctx context.Context, sessionID, cid string, now time.Time) (*pg.AdmissionRow, error) {
	ctx, cancel := d.ctx(ctx)
	defer cancel()
	return d.restore.ActiveAdmissionFor(ctx, sessionID, cid, now)
}
