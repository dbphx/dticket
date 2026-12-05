package httpapi

// Spec 06 §8.2 on queue-http: keeps the recent-activity index in Redis, evaluates the rules after a join or
// redeem, and writes hits to waiting_room_flag in small batches. Nothing here may block or fail a join or
// redeem: evaluation runs detached, and every error is logged and dropped. Flags never revoke anyone.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/dticket/backend/internal/platform/auditlog"
	"github.com/dticket/backend/internal/wr/controller"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/store"
)

const (
	flagFlushInterval = time.Second
	flagMaxBuffer     = 10_000
	deviceTTL         = 86_400 * time.Second
	newAccountTTL     = 3_600 * time.Second
	fastTTL           = 3_600 * time.Second
)

type pendingFlag struct {
	sessionID, customerID string
	hit                   controller.FlagHit
}

var digitsOnly = regexp.MustCompile(`^\d+$`)

// AccountCreatedAtMs reads the `account_created_at` claim: seconds since epoch (number or numeric string)
// or an ISO date. nil = absent.
func AccountCreatedAtMs(claims map[string]any) *int64 {
	switch v := claims["account_created_at"].(type) {
	case float64:
		ms := int64(v * 1000)
		return &ms
	case string:
		if v == "" {
			return nil
		}
		if digitsOnly.MatchString(v) {
			n, err := strconv.ParseInt(v, 10, 64)
			if err == nil {
				ms := n * 1000
				return &ms
			}
		}
		if t, ok := parseJSDate(v); ok {
			ms := t.UnixMilli()
			return &ms
		}
	}
	return nil
}

// parseJSDate covers the ISO forms Date.parse accepts.
func parseJSDate(s string) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// FlagRecorder is flag-recorder.ts. One recorder serves every queue: each call names the queue's keys (the
// activity index and passed/activeClock live under the queue's prefix); hits carry their session id.
type FlagRecorder struct {
	redis redis.Cmdable
	repo  *DeadlineRepo
	log   *slog.Logger

	mu  sync.Mutex
	buf []pendingFlag

	inflight sync.WaitGroup
	flushMu  sync.Mutex

	quit     chan struct{}
	quitOnce sync.Once
	loop     sync.WaitGroup

	// breaker is the Cloudflare health breaker (GO-API-132): it lives here because the recorder is the one piece
	// of background work every queue's service shares, started and stopped with the server.
	breaker *TurnstileBreaker
}

func newFlagRecorder(d Deps, repo *DeadlineRepo, log *slog.Logger) *FlagRecorder {
	return &FlagRecorder{redis: d.Redis, repo: repo, log: log, quit: make(chan struct{}),
		breaker: newTurnstileBreaker(d.Redis, d.Adapters.Turnstile, d.InstanceID, log)}
}

// Breaker is the Cloudflare health breaker (nil-safe: a nil recorder has a nil, always closed, breaker).
func (f *FlagRecorder) Breaker() *TurnstileBreaker {
	if f == nil {
		return nil
	}
	return f.breaker
}

func (f *FlagRecorder) start() {
	f.breaker.start()
	f.loop.Add(1)
	go func() {
		defer f.loop.Done()
		t := time.NewTicker(flagFlushInterval)
		defer t.Stop()
		for {
			select {
			case <-f.quit:
				return
			case <-t.C:
				f.Flush(context.Background())
			}
		}
	}()
}

func (f *FlagRecorder) stop(ctx context.Context) {
	f.breaker.stop()
	f.quitOnce.Do(func() { close(f.quit) })
	f.loop.Wait()
	settled := make(chan struct{})
	go func() { f.Settle(); close(settled) }()
	select {
	case <-settled:
	case <-ctx.Done():
		f.log.Warn("flags: evaluations still running at shutdown; flushing what settled")
	}
	f.Flush(ctx)
}

func joinEvent(kind string, cfg *store.WrCfg, who Caller, at int64) controller.JoinEvent {
	return controller.JoinEvent{
		Kind: kind, Cid: who.Cid, IP: who.IP, DeviceHash: who.DeviceHash, At: at, PrequeueAt: cfg.PrequeueAt,
		AccountCreatedAt: AccountCreatedAtMs(who.Claims),
	}
}

// OnJoin after a successful join in the queue of k. Returns at once; the work runs detached.
func (f *FlagRecorder) OnJoin(k core.Keys, cfg *store.WrCfg, who Caller, at int64) {
	ev := joinEvent("join", cfg, who, at)
	f.detach(k, cfg.SessionID, &ev, func(ctx context.Context) (controller.RecentIndex, error) {
		return f.joinIndex(ctx, k, cfg.SessionID, ev)
	})
}

// OnRedeem after a successful redeem of seq in the queue of k. Returns at once; the work runs detached.
func (f *FlagRecorder) OnRedeem(k core.Keys, cfg *store.WrCfg, who Caller, seq int64, at int64) {
	ev := joinEvent("redeem", cfg, who, at)
	f.detach(k, cfg.SessionID, &ev, func(ctx context.Context) (controller.RecentIndex, error) {
		return f.redeemIndex(ctx, k, cfg.SessionID, &ev, seq)
	})
}

// Settle waits for every detached evaluation started so far (tests, shutdown).
func (f *FlagRecorder) Settle() { f.inflight.Wait() }

// Flush writes the buffered hits; one (session, customer, rule) is stored once. Failures drop the batch.
func (f *FlagRecorder) Flush(ctx context.Context) {
	f.flushMu.Lock()
	defer f.flushMu.Unlock()
	f.mu.Lock()
	batch := f.buf
	f.buf = nil
	f.mu.Unlock()
	if len(batch) == 0 {
		return
	}
	ids, sids, cids, rules := make([]string, len(batch)), make([]string, len(batch)), make([]string, len(batch)), make([]string, len(batch))
	scores, details := make([]int32, len(batch)), make([]string, len(batch))
	for i, x := range batch {
		ids[i], sids[i], cids[i], rules[i] = uuid.NewString(), x.sessionID, x.customerID, string(x.hit.Rule)
		scores[i] = int32(x.hit.Score)
		b, _ := json.Marshal(x.hit.Details)
		details[i] = string(b)
	}
	err := f.repo.Exec(ctx, `INSERT INTO waiting_room_flag (id, session_id, customer_id, rule, score, details)
         SELECT * FROM unnest($1::uuid[], $2::uuid[], $3::uuid[], $4::text[], $5::int[], $6::jsonb[])
         ON CONFLICT (session_id, customer_id, rule) DO NOTHING`, ids, sids, cids, rules, scores, details)
	if err != nil {
		f.log.Warn("flags: batch write failed; dropped", "err", err.Error(), "n", len(batch))
	}
}

// detach runs index then the rules; index may fill ev (redeem latency) before they read it.
func (f *FlagRecorder) detach(k core.Keys, sessionID string, ev *controller.JoinEvent, index func(context.Context) (controller.RecentIndex, error)) {
	if sessionID == "" {
		return
	}
	f.inflight.Add(1)
	go func() {
		defer f.inflight.Done()
		defer func() {
			if r := recover(); r != nil {
				f.log.Warn("flags: evaluation failed", "err", r)
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		recent, err := index(ctx)
		if err != nil {
			f.log.Warn("flags: evaluation failed", "err", err.Error())
			return
		}
		for _, hit := range controller.EvaluateFlags(*ev, recent) {
			f.push(pendingFlag{sessionID: sessionID, customerID: ev.Cid, hit: hit})
			// the flag as a limit record of the audit log (this goroutine is detached from the request)
			if auditlog.Enabled() {
				auditlog.Emit(ctx, auditlog.Record{Kind: auditlog.KindLimit, Rule: "wr.flag." + string(hit.Rule), Status: "FLAGGED",
					CustomerID: ev.Cid, IP: strOr(ev.IP, ""), DeviceHash: strOr(ev.DeviceHash, ""),
					Attrs: map[string]string{"wrSessionId": sessionID, "score": strconv.Itoa(hit.Score), "on": ev.Kind}})
			}
			if err := f.addScore(ctx, k, sessionID, ev.Cid, hit); err != nil {
				f.log.Warn("flags: score update failed", "err", err.Error())
			}
		}
	}()
}

func (f *FlagRecorder) push(p pendingFlag) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.buf) >= flagMaxBuffer {
		f.log.Warn("flags: buffer full; hit dropped", "rule", string(p.hit.Rule))
		return
	}
	f.buf = append(f.buf, p)
}

// flKey is an activity-index key of one session: fl:{sessionId}:{kind}:{value}. Keyed by session so the
// previous session's joins never count toward the next one's fan-out rules (they expire by TTL).
func flKey(k core.Keys, sessionID, kind, value string) string {
	return k.Prefix + "fl:" + sessionID + ":" + kind + ":" + value
}

// joinIndex: IP: ZSET of cids (10 min window). Device: SET. New accounts in the /24: ZSET (only burst
// candidates). One MULTI. All per session (flKey).
func (f *FlagRecorder) joinIndex(ctx context.Context, k core.Keys, sessionID string, ev controller.JoinEvent) (controller.RecentIndex, error) {
	var r controller.RecentIndex
	var ipCard, devCard, newCard *redis.IntCmd
	subnet := controller.SubnetOf(ev.IP)
	burst := subnet != nil && controller.IsNewAccountBurstCandidate(ev.AccountCreatedAt, ev.At, ev.PrequeueAt)
	hasIP := ev.IP != nil && *ev.IP != ""
	hasDev := ev.DeviceHash != nil && *ev.DeviceHash != ""
	if !hasIP && !hasDev && !burst {
		return r, nil
	}
	_, err := f.redis.TxPipelined(ctx, func(p redis.Pipeliner) error {
		if hasIP {
			key := flKey(k, sessionID, "ip", *ev.IP)
			p.ZAdd(ctx, key, redis.Z{Score: float64(ev.At), Member: ev.Cid})
			p.ZRemRangeByScore(ctx, key, "-inf", strconv.FormatInt(ev.At-controller.IPWindowMs, 10))
			ipCard = p.ZCard(ctx, key)
			p.PExpire(ctx, key, controller.IPWindowMs*time.Millisecond)
		}
		if hasDev {
			key := flKey(k, sessionID, "dev", *ev.DeviceHash)
			p.SAdd(ctx, key, ev.Cid)
			devCard = p.SCard(ctx, key)
			p.Expire(ctx, key, deviceTTL)
		}
		if burst {
			key := flKey(k, sessionID, "new", *subnet)
			p.ZAdd(ctx, key, redis.Z{Score: float64(ev.At), Member: ev.Cid})
			newCard = p.ZCard(ctx, key)
			p.Expire(ctx, key, newAccountTTL)
		}
		return nil
	})
	if err != nil {
		return r, err
	}
	if ipCard != nil {
		r.IPAccounts = ipCard.Val()
	}
	if devCard != nil {
		r.DeviceAccounts = devCard.Val()
	}
	if newCard != nil {
		r.NewAccountsSameSubnet = newCard.Val()
	}
	return r, nil
}

// redeemIndex: latency = activeClock now − activeClock when the number was called (`passed`). activeClock
// moves once per tick, so a redeem within the tick of the call reads 0 (coarse, flag-only).
func (f *FlagRecorder) redeemIndex(ctx context.Context, k core.Keys, sessionID string, ev *controller.JoinEvent, seq int64) (controller.RecentIndex, error) {
	var r controller.RecentIndex
	hit, err := f.redis.ZRangeByScoreWithScores(ctx, k.Passed, &redis.ZRangeBy{Min: strconv.FormatInt(seq, 10), Max: "+inf", Offset: 0, Count: 1}).Result()
	if err != nil {
		return r, err
	}
	clock, err := f.redis.Get(ctx, k.ActiveClock).Result()
	if err == redis.Nil {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	if len(hit) == 0 {
		return r, nil
	}
	member, _ := hit[0].Member.(string)
	calledAt, err1 := strconv.ParseInt(member, 10, 64)
	now, err2 := strconv.ParseInt(clock, 10, 64)
	if err1 != nil || err2 != nil {
		return r, nil
	}
	latency := max(0, now-calledAt)
	ev.RedeemLatencyMs = &latency
	if latency >= controller.SuperhumanMs {
		return r, nil
	}
	// GO-API-124 F7: fast redeems are counted per device only (an IP is shared by real buyers behind CGNAT)
	var keys []string
	if ev.DeviceHash != nil && *ev.DeviceHash != "" {
		keys = append(keys, flKey(k, sessionID, "fast:dev", *ev.DeviceHash))
	}
	if len(keys) == 0 {
		return r, nil
	}
	cards := make([]*redis.IntCmd, len(keys))
	_, err = f.redis.TxPipelined(ctx, func(p redis.Pipeliner) error {
		for i, key := range keys {
			p.SAdd(ctx, key, ev.Cid)
			cards[i] = p.SCard(ctx, key)
			p.Expire(ctx, key, fastTTL)
		}
		return nil
	})
	if err != nil {
		return r, err
	}
	for _, c := range cards {
		r.FastRedeemAccounts = max(r.FastRedeemAccounts, c.Val())
	}
	return r, nil
}

// scoreKey is the session's flag score per customer: HASH {cid: Σ score of its distinct rules} (GO-API-124 F7), plus
// u:{cid} for a customer whose join skipped Turnstile (GO-API-132, unverifiedField).
func scoreKey(k core.Keys, sessionID string) string { return k.Prefix + "fl:" + sessionID + ":score" }

// addScore adds hit's score to the customer's session score once per rule (the rule set dedupes, like the
// waiting_room_flag unique key).
func (f *FlagRecorder) addScore(ctx context.Context, k core.Keys, sessionID, cid string, hit controller.FlagHit) error {
	rules := flKey(k, sessionID, "rules", cid)
	added, err := f.redis.SAdd(ctx, rules, string(hit.Rule)).Result()
	if err != nil || added == 0 {
		return err
	}
	_, err = f.redis.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.Expire(ctx, rules, deviceTTL)
		p.HIncrBy(ctx, scoreKey(k, sessionID), cid, int64(hit.Score))
		p.Expire(ctx, scoreKey(k, sessionID), deviceTTL)
		return nil
	})
	return err
}

// unverifiedField: the field of the score hash marking a customer whose join skipped Turnstile (GO-API-132).
func unverifiedField(cid string) string { return "u:" + cid }

// MarkUnverified writes, synchronously and before the join is answered (review I2), the marker that makes redeem
// challenge a customer whose join skipped Turnstile. An error means the join must not go on (503). Degraded
// mode: a Redis FLUSH / failover recovery loses the marker, and that customer redeems without the challenge (the
// PG flag row of OnUnverified remains for staff).
func (f *FlagRecorder) MarkUnverified(ctx context.Context, k core.Keys, sessionID, cid string) error {
	if f == nil || sessionID == "" {
		// no recorder or no session: nowhere to keep the marker, so no unverified join (review minor)
		return errNoUnverifiedMarker
	}
	key := scoreKey(k, sessionID)
	_, err := f.redis.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.HSet(ctx, key, unverifiedField(cid), 1)
		p.Expire(ctx, key, deviceTTL)
		return nil
	})
	return err
}

var errNoUnverifiedMarker = errors.New("turnstile: no session to keep the unverified marker in")

// OnUnverified after such a join: the TURNSTILE_UNVERIFIED flag (waiting_room_flag) and its audit record.
// Detached; the marker itself is MarkUnverified's.
func (f *FlagRecorder) OnUnverified(cfg *store.WrCfg, who Caller) {
	if f == nil || cfg.SessionID == "" {
		return
	}
	sessionID := cfg.SessionID
	f.inflight.Add(1)
	go func() {
		defer f.inflight.Done()
		defer func() {
			if r := recover(); r != nil {
				f.log.Warn("flags: unverified flag failed", "err", r)
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		hit := controller.FlagHit{Rule: controller.FlagTurnstileUnverified, Score: 0,
			Details: map[string]any{"reason": "siteverify_unavailable"}}
		f.push(pendingFlag{sessionID: sessionID, customerID: who.Cid, hit: hit})
		if auditlog.Enabled() {
			auditlog.Emit(ctx, auditlog.Record{Kind: auditlog.KindLimit, Rule: "wr.flag." + string(hit.Rule), Status: "FLAGGED",
				CustomerID: who.Cid, IP: strOr(who.IP, ""), DeviceHash: strOr(who.DeviceHash, ""),
				Attrs: map[string]string{"wrSessionId": sessionID, "score": "0", "on": "join"}})
		}
	}()
}

// Challenge reads, in one command, the customer's flag score in the session and whether its join skipped
// Turnstile. A read error counts as unverified (review minor: challenge rather than skip; the challenge itself
// may fail open only while the breaker is open globally).
func (f *FlagRecorder) Challenge(ctx context.Context, k core.Keys, sessionID, cid string) (int, bool) {
	if f == nil || sessionID == "" {
		return 0, false
	}
	v, err := f.redis.HMGet(ctx, scoreKey(k, sessionID), cid, unverifiedField(cid)).Result()
	if err != nil || len(v) != 2 {
		return 0, true
	}
	score := 0
	if s, ok := v[0].(string); ok {
		score, _ = strconv.Atoi(s)
	}
	return score, v[1] != nil
}

// Score is the customer's flag score in the session (0 when none or unreadable: a Redis error never blocks).
func (f *FlagRecorder) Score(ctx context.Context, k core.Keys, sessionID, cid string) int {
	if f == nil || sessionID == "" {
		return 0
	}
	n, err := f.redis.HGet(ctx, scoreKey(k, sessionID), cid).Int()
	if err != nil {
		return 0
	}
	return n
}
