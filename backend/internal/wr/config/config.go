// Package config parses the process environment once at startup; anything wrong stops the process with
// one message naming every problem.
package config

import (
	"fmt"
	"math"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/platform/auditlog"
	"github.com/dticket/backend/internal/platform/grpcx"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/keys"
)

// Schema is the waiting room's PG schema (role svc_waitingroom): its DSN's search_path.
const Schema = "waitingroom"

const (
	pgPoolMaxHTTP         = 25
	pgPoolMaxController   = 10
	pgConnectTimeoutHTTP  = 3_000
	internalTokenMinChars = 16
)

type Config struct {
	// Role is "http" or "controller".
	Role string
	Port int
	Host string
	// InternalAddr is WR_HTTP_INTERNAL_ADDR (default ":3090"): the http role's internal listener (/healthz,
	// /readyz, /metrics), never published or routed by the gateway.
	InternalAddr string
	// DatabaseURL is WAITINGROOM_DATABASE_URL (else DATABASE_URL) with search_path=waitingroom.
	DatabaseURL string
	RedisURL    string
	RedisCAFile string // REDIS_CA_FILE: CA of a rediss:// server (empty = system roots)
	NodeEnv     string
	// InternalToken guards POST /internal/redis-events; empty = the route always answers 401.
	InternalToken string
	Qid           string
	// TrustProxyHops is TRUST_PROXY_HOPS (default 1). TrustProxyCIDRs wins when non-nil (TRUST_PROXY_CIDRS set,
	// possibly to an empty list).
	TrustProxyHops        int
	TrustProxyCIDRs       []string
	TrustCloudfrontHeader bool
	// PgPoolMax defaults to 25 for http and 10 for the controller.
	PgPoolMax int
	// RlMe / RlRedeem / RlRelease: WR_RL_ME / WR_RL_REDEEM / WR_RL_RELEASE, "N/window" (e.g. 10/20s): queue-http's
	// per-account limits (GO-API-124 F6); zero = its defaults.
	RlMe, RlRedeem, RlRelease RateLimit
	// FlagChallengeScore is WR_FLAG_CHALLENGE_SCORE: the session flag score at which redeem requires Turnstile
	// (GO-API-124 F7). 0 or less = off, the default; dev with the mock verifier defaults to DevFlagChallengeScore.
	FlagChallengeScore int
	// PgConnectTimeoutMs defaults to 3000 for http; nil (no timeout) for the controller.
	PgConnectTimeoutMs *int
	// AdminEnabled defaults to true outside production, false in production.
	AdminEnabled bool
	Adapters     adapters.Adapters
	// IdentityGRPCAddr is IDENTITY_GRPC (default localhost:9021): identity's
	// CustomerAdminService (the admin block / unblock, the locked set of the blocklist). GRPCTLS are
	// GRPC_TLS_CERT / KEY / CA: the client's mTLS (caller waiting-room), required in production.
	IdentityGRPCAddr string
	// IdentityGRPCServerName is IDENTITY_GRPC_SERVER_NAME (default identity): the certificate name the mTLS
	// client expects. The IDENTITY_MODE=inprocess rollback sets commerce: the api then serves identity's
	// services with its own (commerce) certificate.
	IdentityGRPCServerName string
	GRPCTLS                grpcx.TLSFiles
	// OrderEvents is WR_ORDER_EVENTS: kafka (default; the waitingroom.orders consumer and the carried projection)
	// or outbox (the rollback: the commerce.outbox poll and commerce's tables; ops/grant-commerce-outbox-to-wr.sql).
	OrderEvents string
	// OrderEventsLookback is WR_ORDER_EVENTS_LOOKBACK (Go duration, default 30m, at least 15m): how far back the
	// waitingroom.orders group reads on its first start (no committed offsets). Above the hold TTL (10 min), so the
	// carried projection sees every live hold's order.created; committed offsets always win.
	OrderEventsLookback time.Duration
	// AutoResumeHealthy is WR_AUTO_RESUME_HEALTHY_S (seconds, default 60, 0 = off): how long the cause of an automatic
	// hard pause (PG unwritable / ticket writer lag) must stay healthy before the controller resumes the queue by
	// itself (GO-API-136). A manual hard pause is never resumed automatically.
	AutoResumeHealthy time.Duration
	// AvailabilitySource is WR_AVAILABILITY_SOURCE for status.events: projection (default; the
	// waitingroom.availability consumer) or tables (the rollback: catalog's and commerce's tables, with
	// ops/grant-commerce-outbox-to-wr.sql). The queue's own variable, so its rollback never reaches catalog
	// (final review I5); AVAILABILITY_SOURCE is still read when WR_AVAILABILITY_SOURCE is unset (older configs).
	AvailabilitySource string
	// KafkaBrokers is KAFKA_BROKERS (default 127.0.0.1:19092): the controller's consumers.
	KafkaBrokers []string
	// KafkaSecurity is KAFKA_TLS / KAFKA_CA_FILE / KAFKA_SASL_* (zero = plaintext).
	KafkaSecurity kafkax.Security
	// Audit is the audit log's producer of the http role (AUDITLOG_ENABLED, AUDITLOG_HASH_SALT,
	// AUDITLOG_QUEUE_SIZE, AUDITLOG_KAFKA_BROKERS; platform/auditlog): on by default outside production.
	Audit auditlog.Config
	// Ring and Signer are set for the http role only.
	Ring   *core.TicketKeyring
	Signer *keys.AdmissionSigner
}

// parseNum mimics zod's z.coerce.number() + .int() + .min(): it returns the value and the error messages.
func parseNum(name, raw string, min, max *int) (int, []string) {
	f, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsNaN(f) {
		return 0, []string{name + " must be a number"}
	}
	var msgs []string
	if f != math.Trunc(f) || math.IsInf(f, 0) {
		msgs = append(msgs, name+" must be an integer")
	}
	n := int(f)
	if min != nil && f < float64(*min) {
		if max != nil {
			msgs = append(msgs, fmt.Sprintf("%s must be %d..%d", name, *min, *max))
		} else {
			msgs = append(msgs, fmt.Sprintf("%s must be >= %d", name, *min))
		}
	}
	if max != nil && f > float64(*max) {
		msgs = append(msgs, fmt.Sprintf("%s must be %d..%d", name, *min, *max))
	}
	return n, msgs
}

func ip(n int) *int { return &n }

func validURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Scheme != ""
}

// Load parses env (blank values count as unset). The error lists every problem.
func Load(rawEnv map[string]string) (Config, error) {
	env := make(map[string]string, len(rawEnv))
	for k, v := range rawEnv {
		if v != "" {
			env[k] = v
		}
	}
	var problems []string
	var c Config
	c.Qid = "main"

	role := env["WR_ROLE"]
	if role != "http" && role != "controller" {
		problems = append(problems, `WR_ROLE must be "http" or "controller"`)
	}
	c.Role = role
	// the waiting room's own DSN (plan services-split Task 14): role svc_waitingroom in deployments,
	// search_path=waitingroom always (added when the URL names none), so unqualified SQL lands in its tables only
	dbKey := "WAITINGROOM_DATABASE_URL"
	c.DatabaseURL = env[dbKey]
	if c.DatabaseURL == "" {
		dbKey, c.DatabaseURL = "DATABASE_URL", env["DATABASE_URL"]
	}
	switch {
	case c.DatabaseURL == "":
		problems = append(problems, "WAITINGROOM_DATABASE_URL (or DATABASE_URL) is required")
	case !validURL(c.DatabaseURL):
		problems = append(problems, dbKey+" must be a URL")
	default:
		switch sp := platform.SearchPathOf(c.DatabaseURL); sp {
		case "":
			u, err := platform.WithSearchPath(c.DatabaseURL, Schema)
			if err != nil {
				problems = append(problems, dbKey+": "+err.Error())
			}
			c.DatabaseURL = u
		case Schema:
		default:
			problems = append(problems, fmt.Sprintf("%s: search_path %q, want %q", dbKey, sp, Schema))
		}
	}
	if v, ok := env["REDIS_URL"]; !ok {
		problems = append(problems, "REDIS_URL is required")
	} else if !validURL(v) {
		problems = append(problems, "REDIS_URL must be a URL")
	}
	c.RedisURL = env["REDIS_URL"]
	c.RedisCAFile = env["REDIS_CA_FILE"]

	c.Port = 3000
	portRaw, hasPort := env["PORT"]
	if !hasPort {
		portRaw, hasPort = env["QUEUE_HTTP_PORT"]
	}
	if hasPort {
		n, msgs := parseNum("PORT", portRaw, ip(1), ip(65535))
		problems = append(problems, msgs...)
		c.Port = n
	}
	c.Host = "0.0.0.0"
	if h, ok := env["HOST"]; ok {
		c.Host = h
	}
	c.InternalAddr = ":3090"
	if v := strings.TrimSpace(env["WR_HTTP_INTERNAL_ADDR"]); v != "" {
		c.InternalAddr = v
	}
	if _, p, err := net.SplitHostPort(c.InternalAddr); err != nil || p == "" {
		problems = append(problems, "WR_HTTP_INTERNAL_ADDR must be host:port or :port")
	} else if p == strconv.Itoa(c.Port) {
		problems = append(problems, "WR_HTTP_INTERNAL_ADDR must not use the public PORT")
	}
	c.IdentityGRPCAddr = "localhost:9021"
	if v := strings.TrimSpace(env["IDENTITY_GRPC"]); v != "" {
		c.IdentityGRPCAddr = v
	}
	if _, p, err := net.SplitHostPort(c.IdentityGRPCAddr); err != nil || p == "" {
		problems = append(problems, "IDENTITY_GRPC must be host:port")
	}
	if c.IdentityGRPCServerName = strings.TrimSpace(env["IDENTITY_GRPC_SERVER_NAME"]); c.IdentityGRPCServerName == "" {
		c.IdentityGRPCServerName = "identity"
	}
	switch c.OrderEvents = strings.TrimSpace(env["WR_ORDER_EVENTS"]); c.OrderEvents {
	case "":
		c.OrderEvents = "kafka"
	case "kafka", "outbox":
	default:
		problems = append(problems, `WR_ORDER_EVENTS must be "kafka" or "outbox"`)
	}
	c.OrderEventsLookback = 30 * time.Minute
	c.AutoResumeHealthy = 60 * time.Second
	if v, ok := env["WR_AUTO_RESUME_HEALTHY_S"]; ok {
		n, msgs := parseNum("WR_AUTO_RESUME_HEALTHY_S", v, ip(0), ip(86_400))
		problems = append(problems, msgs...)
		c.AutoResumeHealthy = time.Duration(n) * time.Second
	}
	if v := strings.TrimSpace(env["WR_ORDER_EVENTS_LOOKBACK"]); v != "" {
		d, err := time.ParseDuration(v)
		switch {
		case err != nil:
			problems = append(problems, "WR_ORDER_EVENTS_LOOKBACK must be a duration (e.g. 30m)")
		case d < 15*time.Minute:
			problems = append(problems, "WR_ORDER_EVENTS_LOOKBACK must be at least 15m (above the 10 min hold TTL)")
		default:
			c.OrderEventsLookback = d
		}
	}
	c.AvailabilitySource = strings.TrimSpace(env["WR_AVAILABILITY_SOURCE"])
	if c.AvailabilitySource == "" {
		c.AvailabilitySource = strings.TrimSpace(env["AVAILABILITY_SOURCE"])
	}
	switch c.AvailabilitySource {
	case "":
		c.AvailabilitySource = "projection"
	case "projection", "tables":
	default:
		problems = append(problems, `WR_AVAILABILITY_SOURCE must be "projection" or "tables"`)
	}
	if b, err := kafkax.ParseBrokers(env["KAFKA_BROKERS"]); err != nil {
		problems = append(problems, "KAFKA_BROKERS: "+err.Error())
	} else {
		c.KafkaBrokers = b
	}
	if s, err := kafkax.SecurityFromEnv(env); err != nil {
		problems = append(problems, err.Error())
	} else {
		c.KafkaSecurity = s
	}
	c.GRPCTLS = grpcx.TLSFilesFromEnv(env)
	if err := c.GRPCTLS.Validate(); err != nil {
		problems = append(problems, err.Error())
	}
	// NodeEnv is the production switch the routes read: "production" under APP_ENV=production too (one
	// switch for api and queue, adapters.IsProduction)
	c.NodeEnv = env["NODE_ENV"]
	if adapters.IsProduction(env) {
		c.NodeEnv = "production"
	}
	if a, err := auditlog.FromEnv(func(k string) string { return env[k] }, "queue-http", c.KafkaBrokers, c.KafkaSecurity,
		adapters.IsProduction(env), nil); err != nil {
		problems = append(problems, err.Error())
	} else {
		c.Audit = a
	}
	c.InternalToken = env["INTERNAL_TOKEN"]

	c.TrustProxyHops = 1
	if v, ok := env["TRUST_PROXY_HOPS"]; ok {
		n, msgs := parseNum("TRUST_PROXY_HOPS", v, ip(0), nil)
		problems = append(problems, msgs...)
		c.TrustProxyHops = n
	}
	adminSet := false
	if v, ok := env["ADMIN_ENABLED"]; ok {
		if v != "true" && v != "false" {
			problems = append(problems, `ADMIN_ENABLED must be "true" or "false"`)
		}
		adminSet = true
	}
	if v, ok := env["TRUST_CLOUDFRONT_HEADER"]; ok {
		if v != "true" && v != "false" {
			problems = append(problems, `TRUST_CLOUDFRONT_HEADER must be "true" or "false"`)
		}
		c.TrustCloudfrontHeader = v == "true"
	}
	for name, dst := range map[string]*RateLimit{"WR_RL_ME": &c.RlMe, "WR_RL_REDEEM": &c.RlRedeem, "WR_RL_RELEASE": &c.RlRelease} {
		if v, ok := env[name]; ok {
			l, err := ParseRateLimit(v)
			if err != nil {
				problems = append(problems, name+": "+err.Error())
			}
			*dst = l
		}
	}
	challengeSet := false
	if v, ok := env["WR_FLAG_CHALLENGE_SCORE"]; ok {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			problems = append(problems, "WR_FLAG_CHALLENGE_SCORE must be an integer")
		}
		c.FlagChallengeScore, challengeSet = n, true
	}
	poolSet, timeoutSet := false, false
	var pool, timeout int
	if v, ok := env["PG_POOL_MAX"]; ok {
		var msgs []string
		pool, msgs = parseNum("PG_POOL_MAX", v, ip(1), nil)
		problems = append(problems, msgs...)
		poolSet = true
	}
	if v, ok := env["PG_CONNECT_TIMEOUT_MS"]; ok {
		var msgs []string
		timeout, msgs = parseNum("PG_CONNECT_TIMEOUT_MS", v, ip(1), nil)
		problems = append(problems, msgs...)
		timeoutSet = true
	}

	prod := adapters.IsProduction(env)
	if v, ok := env["TRUST_PROXY_CIDRS"]; ok {
		c.TrustProxyCIDRs = []string{}
		for _, s := range strings.Split(v, ",") {
			if s = strings.TrimSpace(s); s != "" {
				c.TrustProxyCIDRs = append(c.TrustProxyCIDRs, s)
			}
		}
	}

	ad, err := adapters.New(env)
	if err != nil {
		problems = append(problems, err.Error())
	}
	c.Adapters = ad
	// The flag challenge (GO-API-124 F7, review round 1): off unless configured. Dev (APP_ENV development / test with
	// the mock Turnstile verifier, which accepts the waiting page's dev token) defaults it on. With a real verifier
	// it needs WR_FLAG_CHALLENGE_PAGE_READY=true: the waiting page solves a wr-redeem challenge on BOT_CHECK_FAILED
	// FLAGGED since GO-API-132, but only when its build has VITE_TURNSTILE_SITE_KEY; the flag confirms that build
	// is deployed. Otherwise the queue refuses to start, since every flagged buyer would be refused forever.
	_, mockTurnstile := ad.Turnstile.(adapters.MockTurnstileVerifier)
	devEnv := env["APP_ENV"] == "development" || env["APP_ENV"] == "test"
	if !challengeSet && devEnv && mockTurnstile {
		c.FlagChallengeScore = DevFlagChallengeScore
	}
	if c.FlagChallengeScore > 0 && !mockTurnstile && env["WR_FLAG_CHALLENGE_PAGE_READY"] != "true" {
		problems = append(problems, "WR_FLAG_CHALLENGE_SCORE > 0 with a real Turnstile verifier needs WR_FLAG_CHALLENGE_PAGE_READY=true "+
			"(set it once the deployed waiting page is built with VITE_TURNSTILE_SITE_KEY: it then solves the wr-redeem challenge, GO-API-132)")
	}
	if role == "http" {
		ring, err := keys.LoadTicketKeyring(env)
		if err != nil {
			problems = append(problems, err.Error())
		} else {
			c.Ring = &ring
		}
		signer, err := keys.LoadAdmissionSigner(env)
		if err != nil {
			problems = append(problems, err.Error())
		} else {
			c.Signer = signer
		}
		if prod && len(env["INTERNAL_TOKEN"]) < internalTokenMinChars {
			problems = append(problems, "INTERNAL_TOKEN (>= 16 chars) is required in production")
		}
		if prod && !c.GRPCTLS.Set() {
			problems = append(problems, "GRPC_TLS_CERT, GRPC_TLS_KEY and GRPC_TLS_CA are required in production (mTLS to identity)")
		}
	}
	if len(problems) > 0 {
		return Config{}, fmt.Errorf("invalid configuration:\n  - %s", strings.Join(problems, "\n  - "))
	}

	switch {
	case poolSet:
		c.PgPoolMax = pool
	case role == "http":
		c.PgPoolMax = pgPoolMaxHTTP
	default:
		c.PgPoolMax = pgPoolMaxController
	}
	switch {
	case timeoutSet:
		c.PgConnectTimeoutMs = ip(timeout)
	case role == "http":
		c.PgConnectTimeoutMs = ip(pgConnectTimeoutHTTP)
	}
	if adminSet {
		c.AdminEnabled = env["ADMIN_ENABLED"] == "true"
	} else {
		c.AdminEnabled = !prod
	}
	return c, nil
}

// DevFlagChallengeScore: the flag challenge score dev gets by default (DEVICE_FANOUT alone, or IP_FANOUT plus
// another signal).
const DevFlagChallengeScore = 50

// RateLimit is N requests per Window.
type RateLimit struct {
	N      int
	Window time.Duration
}

// ParseRateLimit reads "N/window" (N ≥ 0, window a Go duration > 0), e.g. "10/20s".
func ParseRateLimit(v string) (RateLimit, error) {
	n, w, ok := strings.Cut(strings.TrimSpace(v), "/")
	if !ok {
		return RateLimit{}, fmt.Errorf("want N/window, e.g. 10/20s, got %q", v)
	}
	count, err := strconv.Atoi(n)
	if err != nil || count < 0 {
		return RateLimit{}, fmt.Errorf("want N/window, e.g. 10/20s, got %q", v)
	}
	d, err := time.ParseDuration(w)
	if err != nil || d <= 0 {
		return RateLimit{}, fmt.Errorf("want N/window, e.g. 10/20s, got %q", v)
	}
	return RateLimit{N: count, Window: d}, nil
}
