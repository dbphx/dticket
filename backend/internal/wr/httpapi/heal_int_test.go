//go:build int

package httpapi

// Port of apps/queue/test/http/heal.int.test.ts: stranded reservations self-heal, ambiguous INSERTs are
// adopted, firstTryAt survives a Redis loss, the client IP cannot be spoofed, Redis outages answer 503.

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

func TestHeal(t *testing.T) {
	e := startEnv(t)
	post := func(a *app, url, auth string, body any, more ...string) *resp {
		return a.do("POST", url, body, authH(auth, more...))
	}
	tk := func(c caller) map[string]any { return map[string]any{"ticket": c.ticket} }

	// ---------- stranded reservation (review 1) ----------
	t.Run("commit fails 3× → 503 (not 500); the next join and redeem self-heal and return the PG token", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		c := e.joinCalled(t, a)
		a.st.commitAdmission = func(context.Context, string, string, string) (bool, error) {
			return false, errors.New("Connection is closed.")
		}
		r := post(a, "/wr/v1/redeem", c.auth, tk(c))
		require.Equal(t, 503, r.code)
		require.Equal(t, "WR_RECOVERING", r.errCode(t))
		require.Equal(t, int32(3), a.st.commitCalls.Load())
		rows := e.admissionRows(t, c.cid)
		require.Len(t, rows, 1)
		en := e.entry(t, c.cid)
		require.Equal(t, core.EntryAdmitted, en.Status)
		require.Nil(t, en.AdmJwt)
		a.st.commitAdmission = nil

		r = post(a, "/wr/v1/join", c.auth, map[string]any{"existingTicket": c.ticket})
		require.Equal(t, 200, r.code, string(r.body))
		require.Equal(t, "ADMITTED", r.json(t)["status"])
		require.Equal(t, rows[0].token, r.json(t)["admission"])
		require.Equal(t, rows[0].token, *e.entry(t, c.cid).AdmJwt)
		r = post(a, "/wr/v1/redeem", c.auth, tk(c))
		require.Equal(t, 200, r.code)
		require.Equal(t, rows[0].token, r.json(t)["admission"])
	})

	t.Run("redeem self-heals too (no join in between)", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		c := e.joinCalled(t, a)
		a.st.commitAdmission = func(context.Context, string, string, string) (bool, error) { return false, errors.New("boom") }
		require.Equal(t, 503, post(a, "/wr/v1/redeem", c.auth, tk(c)).code)
		a.st.commitAdmission = nil
		r := post(a, "/wr/v1/redeem", c.auth, tk(c))
		require.Equal(t, 200, r.code)
		require.Equal(t, e.admissionRows(t, c.cid)[0].token, r.json(t)["admission"])
	})

	t.Run("crash between reserve and INSERT: reservation > 5 s old, no PG row → rolled back and redeemed in the same request", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		c := e.joinCalled(t, a)
		out, err := e.st.Redeem(bg, c.cid, c.seq, "dead0000-0000-7000-8000-000000000000")
		require.NoError(t, err)
		require.Equal(t, store.RedeemReserved, out.Kind)
		r := post(a, "/wr/v1/redeem", c.auth, tk(c))
		require.Equal(t, 429, r.code)
		require.LessOrEqual(t, r.errDetails(t)["retryAfterMs"].(float64), float64(1000))
		require.NoError(t, e.rdb.HSet(bg, e.k.Entry(c.cid), "resAt", time.Now().UnixMilli()-6_000).Err())
		r = post(a, "/wr/v1/redeem", c.auth, tk(c))
		require.Equal(t, 200, r.code, string(r.body))
		jti := decodeClaims(t, r.json(t)["admission"].(string))["jti"].(string)
		require.NotEqual(t, "dead0000-0000-7000-8000-000000000000", jti)
		require.Equal(t, []string{jti}, e.activeMembers(t))
		require.Len(t, e.admissionRows(t, c.cid), 1)
	})

	t.Run("join after the crash: stale reservation rolled back → the customer keeps their number", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		c := e.joinCalled(t, a)
		_, err := e.st.Redeem(bg, c.cid, c.seq, "dead0000-0000-7000-8000-000000000001")
		require.NoError(t, err)
		require.NoError(t, e.rdb.HSet(bg, e.k.Entry(c.cid), "resAt", time.Now().UnixMilli()-6_000).Err())
		r := post(a, "/wr/v1/join", c.auth, map[string]any{"existingTicket": c.ticket})
		require.Equal(t, 200, r.code)
		require.Equal(t, "WAITING", r.json(t)["status"])
		require.Equal(t, float64(c.seq), r.json(t)["seq"])
		require.Empty(t, e.activeMembers(t))
	})

	// ---------- ambiguous INSERT (review 2) ----------
	t.Run("23505: an earlier attempt committed in PG → adopted, 200 with that token", func(t *testing.T) {
		sid := e.seed(t, "")
		a := e.makeApp(t, nil)
		c := e.joinCalled(t, a)
		exp := time.Now().Add(800 * time.Second).Truncate(time.Millisecond)
		jti := e.pgAdmission(t, sid, c.cid, c.seq, func(r *pg.AdmissionRow) { r.Token = "earlier-token"; r.ExpiresAt = exp })
		r := post(a, "/wr/v1/redeem", c.auth, tk(c))
		require.Equal(t, 200, r.code, string(r.body))
		b := r.json(t)
		require.Equal(t, []string{"admission", "expiresAt", "serverTime"}, sortedKeys(b))
		require.Equal(t, "earlier-token", b["admission"])
		require.Equal(t, exp.UTC().Format("2006-01-02T15:04:05.000Z"), b["expiresAt"])
		require.Equal(t, []string{jti}, e.activeMembers(t))
		en := e.entry(t, c.cid)
		require.Equal(t, core.EntryAdmitted, en.Status)
		require.Equal(t, jti, *en.Jti)
		require.Equal(t, "earlier-token", *en.AdmJwt)
		require.Len(t, e.admissionRows(t, c.cid), 1)
	})

	t.Run("INSERT committed but the client saw an error → adopted in the same request", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		c := e.joinCalled(t, a)
		first := firstOnly()
		a.repo.insertAdmission = func(ctx context.Context, row pg.AdmissionRow) error {
			if err := e.repo.InsertAdmission(ctx, row); err != nil {
				return err
			}
			if first() {
				return errors.New("Connection terminated unexpectedly")
			}
			return nil
		}
		r := post(a, "/wr/v1/redeem", c.auth, tk(c))
		require.Equal(t, 200, r.code, string(r.body))
		rows := e.admissionRows(t, c.cid)
		require.Len(t, rows, 1)
		require.Equal(t, rows[0].token, r.json(t)["admission"])
		require.Equal(t, rows[0].token, *e.entry(t, c.cid).AdmJwt)
	})

	revokeOnCommit := func(a *app) {
		first := firstOnly()
		a.st.commitAdmission = func(ctx context.Context, cid, jti, jwt string) (bool, error) {
			if !first() {
				return e.st.CommitAdmission(ctx, cid, jti, jwt)
			}
			if err := e.rdb.Set(bg, e.k.RvCid(cid), "1", time.Hour).Err(); err != nil {
				return false, err
			}
			if err := e.rdb.HSet(bg, e.k.Entry(cid), "status", "REVOKED").Err(); err != nil {
				return false, err
			}
			return false, nil
		}
	}

	t.Run("commit answers 0 because the customer was revoked meanwhile → 403 WR_REVOKED", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		c := e.joinCalled(t, a)
		revokeOnCommit(a)
		r := post(a, "/wr/v1/redeem", c.auth, tk(c))
		require.Equal(t, 403, r.code)
		require.Equal(t, "WR_REVOKED", r.errCode(t))
	})

	// ---------- firstTryAt survives Redis loss (review 3) ----------
	t.Run("WR_BUSY persists firstTryAt; FLUSHALL + recovery; the customer is not expired", func(t *testing.T) {
		sid := e.seed(t, "")
		a := e.makeApp(t, nil)
		c := e.joinCalled(t, a)
		e.addPassed(t, 1_000, c.seq)
		e.setActiveClock(t, 101_000)
		require.NoError(t, e.rdb.HSet(bg, e.k.Bucket1, "tokens", "0", "ts", time.Now().UnixMilli()+60_000).Err())
		r := post(a, "/wr/v1/redeem", c.auth, tk(c))
		require.Equal(t, 429, r.code)
		require.NoError(t, a.writer.Flush(bg))
		row := e.ticketRow(t, sid, c.cid)
		require.Equal(t, core.EntryWaiting, row.Status)
		require.Equal(t, int64(101_000), *row.FirstTryAtClock)

		require.NoError(t, e.repo.AppendServingLog(bg, pg.ServingLogRow{SessionID: sid, ActiveClockMs: 1_000, Serving: c.seq, Issued: c.seq}))
		require.NoError(t, e.repo.AppendServingLog(bg, pg.ServingLogRow{SessionID: sid, ActiveClockMs: 701_000, Serving: c.seq, Issued: c.seq}))
		require.NoError(t, e.rdb.FlushAll(bg).Err())
		// TS runs WrRecoveryJob.run('BOOT_MISSING') here; the Go recovery job is Task 8. This replays the
		// steps that matter for the http layer from the same PG rows: cfg, serving log (2a), counters (2b),
		// entries from waiting_room_ticket (2c), boot.
		recoverFromPG(t, e, sid)
		en := e.entry(t, c.cid)
		require.Equal(t, core.EntryWaiting, en.Status)
		require.Equal(t, int64(101_000), *en.FirstTryAt)

		again := post(a, "/wr/v1/redeem", c.auth, tk(c))
		require.Equal(t, 200, again.code, string(again.body))
	})

	t.Run("ADMITTED → USED_UP flip is persisted", func(t *testing.T) {
		sid := e.seed(t, "")
		a := e.makeApp(t, nil)
		cid, auth := e.token(t)
		jti, old := uuid.NewString(), "old"
		e.putEntry(t, cid, store.Entry{Seq: i64(3), Status: core.EntryAdmitted, Jti: &jti, AdmExp: i64(time.Now().UnixMilli() - 60_000), AdmJwt: &old})
		r := post(a, "/wr/v1/redeem", auth, map[string]any{"ticket": e.ticketFor(t, cid, i64(3), ticketOver{})})
		require.Equal(t, 410, r.code)
		require.Equal(t, map[string]any{"reason": "USED_UP"}, r.errDetails(t))
		require.NoError(t, a.writer.Flush(bg))
		row := e.ticketRow(t, sid, cid)
		require.Equal(t, core.EntryUsedUp, row.Status)
		require.Equal(t, int64(3), *row.Seq)
	})

	// ---------- trusted client IP (review 4) ----------
	t.Run("1 proxy hop: a spoofed X-Forwarded-For yields the proxy-appended address", func(t *testing.T) {
		sid := e.seed(t, "")
		a := e.makeApp(t, func(d *Deps) { d.TrustProxyHops = i(1) })
		cid, auth := e.token(t)
		post(a, "/wr/v1/join", auth, map[string]any{"turnstileToken": "pass"}, "x-forwarded-for", "6.6.6.6, 198.51.100.7")
		require.NoError(t, a.writer.Flush(bg))
		require.Equal(t, "198.51.100.7", *e.ticketRow(t, sid, cid).ClientIP)
	})

	t.Run("CloudFront-Viewer-Address only when TRUST_CLOUDFRONT_HEADER", func(t *testing.T) {
		sid := e.seed(t, "")
		h := []string{"x-forwarded-for", "198.51.100.7", "cloudfront-viewer-address", "2001:db8::5:51234"}
		a := e.makeApp(t, func(d *Deps) { d.TrustProxyHops = i(1) })
		c1, a1 := e.token(t)
		post(a, "/wr/v1/join", a1, map[string]any{"turnstileToken": "pass"}, h...)
		a.close(t)
		b := e.makeApp(t, func(d *Deps) { d.TrustProxyHops = i(1); d.TrustCloudfrontHeader = true })
		c2, a2 := e.token(t)
		post(b, "/wr/v1/join", a2, map[string]any{"turnstileToken": "pass"}, h...)
		require.NoError(t, b.writer.Flush(bg))
		require.Equal(t, "2001:db8::5", *e.ticketRow(t, sid, c2).ClientIP)
		// the first app's writer flushed on close
		require.Equal(t, "198.51.100.7", *e.ticketRow(t, sid, c1).ClientIP)
	})

	// ---------- Redis outage errors (minor) ----------
	for _, msg := range []string{"Connection is closed.", "READONLY You can't write against a read only replica.", "LOADING Redis is loading"} {
		t.Run(msg+" → 503 WR_RECOVERING", func(t *testing.T) {
			e.seed(t, "")
			a := e.makeApp(t, nil)
			c := e.joinCalled(t, a)
			first := firstOnly()
			a.st.redeem = func(ctx context.Context, cid string, seq int64, jti string) (store.RedeemOutcome, error) {
				if first() {
					return store.RedeemOutcome{}, errors.New(msg)
				}
				return e.st.Redeem(ctx, cid, seq, jti)
			}
			r := post(a, "/wr/v1/redeem", c.auth, tk(c))
			require.Equal(t, 503, r.code)
			require.Equal(t, "WR_RECOVERING", r.errCode(t))
			require.Equal(t, "5", r.header.Get("Retry-After"))
		})
	}

	t.Run("ECONNREFUSED / pool timeout / closed client → 503", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		c := e.joinCalled(t, a)
		for _, err := range []error{
			&net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED},
			redis.ErrPoolTimeout,
			redis.ErrClosed,
		} {
			first := firstOnly()
			a.st.redeem = func(ctx context.Context, cid string, seq int64, jti string) (store.RedeemOutcome, error) {
				if first() {
					return store.RedeemOutcome{}, err
				}
				return e.st.Redeem(ctx, cid, seq, jti)
			}
			require.Equal(t, 503, post(a, "/wr/v1/redeem", c.auth, tk(c)).code, err.Error())
		}
	})

	// ---------- fix round 2 ----------
	t.Run("I-1: R1 stalls in INSERT, R2 decides rollback, R1 commits, then R2 rolls back → no-op; one live jti", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		c := e.joinCalled(t, a)
		insertGate, rollbackGate := make(chan struct{}), make(chan struct{})
		var inInsert, inRollback atomic.Bool
		a.repo.insertAdmission = func(ctx context.Context, row pg.AdmissionRow) error {
			inInsert.Store(true)
			<-insertGate
			return e.repo.InsertAdmission(ctx, row)
		}
		a.st.rollbackAdmission = func(ctx context.Context, cid, jti string) (bool, error) {
			inRollback.Store(true)
			<-rollbackGate
			return e.st.RollbackAdmission(ctx, cid, jti)
		}
		r1, r2 := make(chan *resp, 1), make(chan *resp, 1)
		go func() { r1 <- post(a, "/wr/v1/redeem", c.auth, tk(c)) }()
		until(t, inInsert.Load, 5*time.Second)
		require.NoError(t, e.rdb.HSet(bg, e.k.Entry(c.cid), "resAt", time.Now().UnixMilli()-6_000).Err())
		go func() { r2 <- post(a, "/wr/v1/redeem", c.auth, tk(c)) }()
		until(t, inRollback.Load, 5*time.Second)
		close(insertGate)
		res1 := <-r1
		require.Equal(t, 200, res1.code, string(res1.body))
		// valve 1 is empty now: if the stale rollback reset the committed entry, R2's re-redeem could not
		// repair it (429) and `active` would be one short while the customer holds a valid token
		require.NoError(t, e.rdb.HSet(bg, e.k.Bucket1, "tokens", "0", "ts", time.Now().UnixMilli()+60_000).Err())
		close(rollbackGate)
		res2 := <-r2
		require.Equal(t, 200, res2.code, string(res2.body))
		token1 := res1.json(t)["admission"].(string)
		require.Equal(t, token1, res2.json(t)["admission"])
		jti1 := decodeClaims(t, token1)["jti"].(string)
		require.Equal(t, []string{jti1}, e.activeMembers(t))
		en := e.entry(t, c.cid)
		require.Equal(t, core.EntryAdmitted, en.Status)
		require.Equal(t, jti1, *en.Jti)
		require.Equal(t, token1, *en.AdmJwt)
		require.Len(t, e.admissionRows(t, c.cid), 1)
	})

	t.Run("M-2: a released PG admission is used up: 410 USED_UP, jti not put back into active", func(t *testing.T) {
		sid := e.seed(t, "")
		a := e.makeApp(t, nil)
		c := e.joinCalled(t, a)
		now := time.Now()
		jti := e.pgAdmission(t, sid, c.cid, c.seq, func(r *pg.AdmissionRow) { r.ReleasedAt = &now })
		r := post(a, "/wr/v1/redeem", c.auth, tk(c))
		require.Equal(t, 410, r.code)
		require.Equal(t, map[string]any{"reason": "USED_UP"}, r.errDetails(t))
		require.Empty(t, e.activeMembers(t))
		require.NotContains(t, e.activeMembers(t), jti)
		en := e.entry(t, c.cid)
		require.Equal(t, core.EntryUsedUp, en.Status)
		require.Equal(t, c.seq, *en.Seq)
		require.NoError(t, a.writer.Flush(bg))
		require.Equal(t, core.EntryUsedUp, e.ticketRow(t, sid, c.cid).Status)
	})

	t.Run("M-4: a revoked PG admission → 403 and the reservation leaves active", func(t *testing.T) {
		sid := e.seed(t, "")
		a := e.makeApp(t, nil)
		c := e.joinCalled(t, a)
		now := time.Now()
		e.pgAdmission(t, sid, c.cid, c.seq, func(r *pg.AdmissionRow) { r.RevokedAt = &now })
		r := post(a, "/wr/v1/redeem", c.auth, tk(c))
		require.Equal(t, 403, r.code)
		require.Equal(t, "WR_REVOKED", r.errCode(t))
		require.Empty(t, e.activeMembers(t))
	})

	t.Run("M-4: commit answers 0 after a revocation → the reserved jti leaves active", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		c := e.joinCalled(t, a)
		revokeOnCommit(a)
		require.Equal(t, 403, post(a, "/wr/v1/redeem", c.auth, tk(c)).code)
		require.Empty(t, e.activeMembers(t))
	})

	t.Run("M-5: join over an expired PG admission → USED_UP, re-queued with a new seq in the same request", func(t *testing.T) {
		sid := e.seed(t, "")
		a := e.makeApp(t, nil)
		c := e.joinCalled(t, a)
		_, err := e.st.Redeem(bg, c.cid, c.seq, uuid.NewString())
		require.NoError(t, err)
		e.pgAdmission(t, sid, c.cid, c.seq, func(r *pg.AdmissionRow) { r.ExpiresAt = time.Now().Add(-60 * time.Second) })
		r := post(a, "/wr/v1/join", c.auth, map[string]any{"existingTicket": c.ticket})
		require.Equal(t, 200, r.code, string(r.body))
		b := r.json(t)
		require.Equal(t, "WAITING", b["status"])
		require.Greater(t, b["seq"].(float64), float64(c.seq))
		require.Empty(t, e.activeMembers(t))
	})

	t.Run("M-3: RESERVED + firstTryAt with a full writer: enqueued once, after commit; the reservation is not stranded", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		c := e.joinCalled(t, a)
		a.writer.mu.Lock()
		a.writer.calls = nil
		a.writer.enqueue = func(string, pg.TicketRow) error { return pg.ErrBufferFull }
		a.writer.mu.Unlock()
		r := post(a, "/wr/v1/redeem", c.auth, tk(c))
		require.Equal(t, 503, r.code)
		a.writer.mu.Lock()
		calls := a.writer.calls
		a.writer.enqueue = nil
		a.writer.mu.Unlock()
		require.Len(t, calls, 1)
		require.Equal(t, core.EntryAdmitted, calls[0].Status)
		require.NotNil(t, calls[0].FirstTryAtClock)
		again := post(a, "/wr/v1/redeem", c.auth, tk(c))
		require.Equal(t, 200, again.code)
		require.Equal(t, e.admissionRows(t, c.cid)[0].token, again.json(t)["admission"])
	})
}

func i(v int) *int { return &v }

// recoverFromPG replays recovery steps 1, 2a–2c and 3 (spec 06 §9.1) with the store primitives, standing in
// for controller.WrRecoveryJob until Task 8 ports it.
func recoverFromPG(t *testing.T, e *env, sid string) {
	t.Helper()
	ok, err := e.st.AcquireLeader(bg, "L", time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	c := defaultCfg()
	c.SessionID = sid
	ok, err = e.st.WriteCfg(bg, c, "L")
	require.NoError(t, err)
	require.True(t, ok)
	last, err := e.repo.LatestServing(bg, sid)
	require.NoError(t, err)
	pts, err := e.repo.ServingLog(bg, sid, last.ActiveClockMs-2*3_600_000)
	require.NoError(t, err)
	rows := make([]store.PassedRow, 0, len(pts))
	for _, p := range pts {
		rows = append(rows, store.PassedRow{ActiveClockMs: p.ActiveClockMs, Serving: p.Serving})
	}
	require.NoError(t, e.st.RestorePassed(bg, "L", rows))
	require.NoError(t, e.repo.RaiseCeiling(bg, sid, 1_000_000))
	_, _, err = e.st.RestoreCounters(bg, "L", store.RestoreCountersArgs{Serving: last.Serving, ActiveClock: last.ActiveClockMs, KnownIssued: last.Issued})
	require.NoError(t, err)
	_, err = e.st.SetCeiling(bg, "L", 1_000_000)
	require.NoError(t, err)
	for lot, err := range e.repo.TicketsForRestore(bg, sid) {
		require.NoError(t, err)
		rt := make([]store.RestoreTicket, 0, len(lot))
		for _, x := range lot {
			rt = append(rt, store.RestoreTicket{Cid: x.CustomerID, UpdatedAtMs: x.UpdatedAt.UnixMilli(), Seq: x.Seq,
				Status: x.Status, FirstTryAt: x.FirstTryAtClock})
		}
		_, err = e.st.RestoreEntries(bg, "L", rt)
		require.NoError(t, err)
	}
	ok, err = e.st.SetBoot(bg, "L", "")
	require.NoError(t, err)
	require.True(t, ok)
}
