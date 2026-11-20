//go:build int

package identity

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

// lockProbe is a go-redis hook: before every command it checks, from another PG connection, whether the
// watched challenge row is locked (SELECT … FOR UPDATE NOWAIT → 55P03). A hit means a Redis call was made
// while VerifyOtp's transaction held the row lock and a pool connection (I4).
type lockProbe struct {
	pool  *pgxpool.Pool
	mu    sync.Mutex
	watch string
	hits  []string
}

func (p *lockProbe) check(ctx context.Context, name string) {
	p.mu.Lock()
	id := p.watch
	p.mu.Unlock()
	if id == "" {
		return
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `SELECT id FROM otp_challenge WHERE id = $1 FOR UPDATE NOWAIT`, id)
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "55P03" {
		p.mu.Lock()
		p.hits = append(p.hits, name)
		p.mu.Unlock()
	}
}

func (p *lockProbe) DialHook(next redis.DialHook) redis.DialHook { return next }
func (p *lockProbe) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		p.check(context.WithoutCancel(ctx), cmd.Name())
		return next(ctx, cmd)
	}
}
func (p *lockProbe) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func TestVerifyOtpMakesNoRedisCallUnderTheRowLock(t *testing.T) {
	e := startEnv(t)
	probe := &lockProbe{pool: e.pool}
	rdb := redis.NewClient(e.rdb.Options())
	rdb.AddHook(probe)
	t.Cleanup(func() { _ = rdb.Close() })
	e.reset(t, func(o *Options) { o.Redis = rdb })

	dest := "lock@probe.test"
	require.Equal(t, 200, e.request(dest, reqOpt{}).code)
	id, code := e.lastCode(t, dest)
	probe.mu.Lock()
	probe.watch = id
	probe.mu.Unlock()

	r := e.verify(id, wrong(code))
	require.Equal(t, 400, r.code, r.raw)
	r = e.verify(id, code)
	require.Equal(t, 200, r.code, r.raw)
	probe.mu.Lock()
	defer probe.mu.Unlock()
	require.Empty(t, probe.hits, "Redis commands issued while the otp_challenge row was locked")
}
