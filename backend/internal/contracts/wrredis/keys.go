// Package wrredis is the Redis contract between the waiting room (its owner: the queue's store and Lua) and
// commerce, which reads and writes some of the same keys on the buy path (plan services-split, "Shared
// Redis": the guard's cfg / boot / e:{cid} / rv / rvc / bucket2 / stats reads and hold_budget.lua, and
// wr/apihealth's route health). It is the documented exception to "no shared state": moving valve 2 behind
// gRPC would add a hop to every order. Both sides build their key names and load the shared scripts from
// here only; TestKeysGolden and TestScriptsHashStable pin them, so a change is a deliberate contract change.
package wrredis

import (
	"strconv"
	"strings"
)

// Keys holds the Redis key names for one queue (spec 06 §5.3), all prefixed "wr:{qid}:".
type Keys struct {
	Prefix, Cfg, Boot, Issued, Ceiling, Serving, ActiveClock, Passed, Pre, PreSnap string
	Active, Bucket1, Bucket2, Health, Leader, OpenLock                             string
	// OpenSeal is a HASH {base,size} written by the seal (§6.2 step 1).
	OpenSeal string
	// Gap is a ZSET of recovery gaps (§5.5), member 'from:to', score from.
	Gap, Status string
	// FailoverEvent is a STRING JSON {type,at,id} (§9.1).
	FailoverEvent string
	// WriterLag is a HASH {<http instance id>: ticket writer lag ms}, TTL 30 s (§9.2).
	WriterLag string
	// ApiHealth is a HASH {<api pod id>: JSON {ts,total,err5xx,p95Ms}}, the brake's input (§6.4, apihealth).
	ApiHealth string
	// Touched is the entry change feed, a ZSET {cid: updatedAt} written by touch (common.lua) and read by
	// the controller's Redis→PG ticket reconcile (chaos CH-14).
	Touched string
	// TouchedCursor is a STRING "<ms>:<cid>", the reconcile's position in Touched (leader-written).
	TouchedCursor string
	// Carried is a ZSET, the companion of Active: the same carry:{orderId} members with the same scores
	// (sync_carried.lua), so the carried buyers are counted and diffed without scanning Active.
	Carried string
	// Armed is a STRING "<epoch>:<sessionId>": the event gate switched on in PG, written by queue-http's gate ON
	// right after its commit, before the controller has written cfg (fix round 2). Commerce's guard reads it with
	// cfg as the witness of a gate its projection has not seen; it is ignored once the projection holds that
	// epoch (or a later one). Deleted by gate OFF and by the controller when it ends the session (ArmedValue).
	Armed string
	// Door is a ZSET {cid: last valve-1 refusal ms}: called buyers waiting for valve 1 (redeem.lua; queue-only,
	// GO-API-124 F2). Its live members (refused within core.DoorLiveMs) are the stepper's backlog and the retry hint.
	Door string
	// Line is a ZSET {cid: seq} of WAITING buyers with a number (queue-only, GO-API-142): written by join,
	// assignOpen, restore, rollback and redeem's refusals (common.lua line_add), cleared on admission / leave /
	// expiry, stale members pruned lazily. redeem.lua reads the called part to keep the checkout FIFO (§7.3 10a).
	Line string
}

// ArmedValue is the Armed marker of session sessionID of epoch epoch.
func ArmedValue(epoch int64, sessionID string) string {
	return strconv.FormatInt(epoch, 10) + ":" + sessionID
}

// ParseArmed splits an Armed marker; ok is false for anything else.
func ParseArmed(v string) (epoch int64, sessionID string, ok bool) {
	e, sid, found := strings.Cut(v, ":")
	if !found || sid == "" {
		return 0, "", false
	}
	n, err := strconv.ParseInt(e, 10, 64)
	if err != nil || n <= 0 {
		return 0, "", false
	}
	return n, sid, true
}

func NewKeys(qid string) Keys {
	p := "wr:" + qid + ":"
	return Keys{
		Prefix: p, Cfg: p + "cfg", Boot: p + "boot", Issued: p + "issued", Ceiling: p + "ceiling",
		Serving: p + "serving", ActiveClock: p + "activeClock", Passed: p + "passed", Pre: p + "pre",
		PreSnap: p + "pre:snap", Active: p + "active", Bucket1: p + "bucket1", Bucket2: p + "bucket2",
		Health: p + "health", Leader: p + "leader", OpenLock: p + "openLock", OpenSeal: p + "openSeal",
		Gap: p + "gap", Status: p + "status", FailoverEvent: p + "failoverEvent", WriterLag: p + "writerLag",
		ApiHealth: p + "apiHealth", Touched: p + "touched", TouchedCursor: p + "touchedCursor", Carried: p + "carried",
		Armed: p + "armed", Door: p + "door", Line: p + "line",
	}
}

func (k Keys) Entry(cid string) string { return k.Prefix + "e:" + cid }
func (k Keys) RvJti(jti string) string { return k.Prefix + "rv:" + jti }
func (k Keys) RvCid(cid string) string { return k.Prefix + "rvc:" + cid }
func (k Keys) Stats(sec int64) string  { return k.Prefix + "stats:" + strconv.FormatInt(sec, 10) }

// RlJoin is the STRING counter for the per-account join rate limit (§7.2 step 1).
func (k Keys) RlJoin(cid string) string { return k.Prefix + "rl:join:" + cid }
