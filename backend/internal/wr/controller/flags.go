// Package controller is the waiting-room controller role. This file: spec 06
// §8.2 bot-detection rules. Pure: they only produce flags, never revoke. The recent-activity counts come
// from the Redis index the http role keeps (httpapi flag recorder).
package controller

import (
	"regexp"
	"strings"
)

type FlagRule string

const (
	FlagIPFanout          FlagRule = "IP_FANOUT"
	FlagDeviceFanout      FlagRule = "DEVICE_FANOUT"
	FlagNewAccountBurst   FlagRule = "NEW_ACCOUNT_BURST"
	FlagSuperhumanRedeem  FlagRule = "SUPERHUMAN_REDEEM"
	FlagTurnstileLowScore FlagRule = "TURNSTILE_LOWSCORE"
	// FlagTurnstileUnverified (GO-API-132): the join skipped Turnstile because siteverify could not answer
	// (fail open). Not a §8.2 detection rule (not in FlagScores): recorded with score 0, it is not a sign of a bot;
	// it makes redeem challenge the customer instead (httpapi FlagRecorder.OnUnverified).
	FlagTurnstileUnverified FlagRule = "TURNSTILE_UNVERIFIED"
)

// FlagScores is FLAG_SCORES.
var FlagScores = map[FlagRule]int{
	FlagIPFanout: 30, FlagDeviceFanout: 50, FlagNewAccountBurst: 40, FlagSuperhumanRedeem: 40, FlagTurnstileLowScore: 20,
}

// FlagPriorityScore: total score at or above which a customer is listed first (§8.2).
const FlagPriorityScore = 60

const (
	IPWindowMs         = 10 * 60_000
	ipMaxAccounts      = 8 // more than 8 accounts on one IP in 10 min
	deviceMaxAccounts  = 3 // more than 3 accounts on one device_hash
	NewAccountAgeMs    = 24 * 3_600_000
	NewAccountWindowMs = 2 * 60_000 // first 2 minutes of PREQUEUE
	subnetMaxOthers    = 20         // more than 20 other new accounts in the /24
	SuperhumanMs       = 300
	// superhumanMinAccts: "repeated across several accounts" of one device (GO-API-124 F7: was 2 accounts of
	// one IP or device; the waiting page redeems on its own as soon as it sees the call, so a same-tick redeem
	// is normal, and behind CGNAT many real buyers share an IP: 251 real buyers were flagged in the stress run)
	superhumanMinAccts = 3
	flagKindJoin       = "join"
)

// JoinEvent is a join or a successful redeem, as seen by the rules.
type JoinEvent struct {
	Kind       string // "join" | "redeem"
	Cid        string
	IP         *string
	DeviceHash *string
	// At is wall clock ms.
	At         int64
	PrequeueAt int64
	// AccountCreatedAt is from the access-token claim account_created_at; nil = unknown → NEW_ACCOUNT_BURST skipped.
	AccountCreatedAt *int64
	// RedeemLatencyMs (redeem only): activeClock ms between the call of the number and the redeem.
	RedeemLatencyMs *int64
	// TurnstileLowScore: Turnstile reported unusual interaction (no verifier reports it yet).
	TurnstileLowScore bool
}

// RecentIndex holds counts from the recent-activity index, each including the current customer.
type RecentIndex struct {
	IPAccounts            int64
	DeviceAccounts        int64
	NewAccountsSameSubnet int64
	FastRedeemAccounts    int64
}

type FlagHit struct {
	Rule    FlagRule
	Score   int
	Details map[string]any
}

func hit(rule FlagRule, details map[string]any) FlagHit {
	return FlagHit{Rule: rule, Score: FlagScores[rule], Details: details}
}

func strOrNil(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

// IsNewAccountBurstCandidate: the account is < 24 h old and joined within the first 2 min of PREQUEUE.
func IsNewAccountBurstCandidate(accountCreatedAt *int64, at, prequeueAt int64) bool {
	if accountCreatedAt == nil {
		return false
	}
	if at-*accountCreatedAt >= NewAccountAgeMs {
		return false
	}
	return at >= prequeueAt && at-prequeueAt <= NewAccountWindowMs
}

func EvaluateFlags(ev JoinEvent, recent RecentIndex) []FlagHit {
	out := []FlagHit{}
	if ev.Kind == flagKindJoin {
		if ev.IP != nil && *ev.IP != "" && recent.IPAccounts > ipMaxAccounts {
			out = append(out, hit(FlagIPFanout, map[string]any{"ip": *ev.IP, "accounts": recent.IPAccounts}))
		}
		if ev.DeviceHash != nil && *ev.DeviceHash != "" && recent.DeviceAccounts > deviceMaxAccounts {
			out = append(out, hit(FlagDeviceFanout, map[string]any{"deviceHash": *ev.DeviceHash, "accounts": recent.DeviceAccounts}))
		}
		if IsNewAccountBurstCandidate(ev.AccountCreatedAt, ev.At, ev.PrequeueAt) && recent.NewAccountsSameSubnet-1 > subnetMaxOthers {
			out = append(out, hit(FlagNewAccountBurst, map[string]any{"ip": strOrNil(ev.IP), "accounts": recent.NewAccountsSameSubnet}))
		}
	} else if ev.RedeemLatencyMs != nil && *ev.RedeemLatencyMs < SuperhumanMs && recent.FastRedeemAccounts >= superhumanMinAccts {
		out = append(out, hit(FlagSuperhumanRedeem, map[string]any{"latencyMs": *ev.RedeemLatencyMs, "accounts": recent.FastRedeemAccounts}))
	}
	if ev.TurnstileLowScore {
		out = append(out, hit(FlagTurnstileLowScore, map[string]any{}))
	}
	return out
}

var v4Subnet = regexp.MustCompile(`(?i)^(?:::ffff:)?(\d{1,3}\.\d{1,3}\.\d{1,3})\.\d{1,3}$`)

// SubnetOf is the /24 of an IPv4 address ("a.b.c"), or the /48 of an IPv6 one; nil when not an IP.
func SubnetOf(ip *string) *string {
	if ip == nil || *ip == "" {
		return nil
	}
	if m := v4Subnet.FindStringSubmatch(*ip); m != nil {
		return &m[1]
	}
	if strings.Contains(*ip, ":") {
		parts := strings.Split(strings.ToLower(*ip), ":")
		if len(parts) > 3 {
			parts = parts[:3]
		}
		s := strings.Join(parts, ":")
		return &s
	}
	return nil
}
