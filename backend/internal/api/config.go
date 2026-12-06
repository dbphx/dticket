// Package api is the HTTP API process (cmd/api): config, router skeleton and, in later tasks, the guard,
// identity, catalog and order modules mounted on it.
package api

import (
	wradapters "github.com/dticket/backend/internal/wr/adapters"

	"errors"
	"fmt"
	"github.com/dticket/backend/internal/platform"
	"log/slog"
	"net"
	"net/mail"
	"net/url"
	"strconv"
	"strings"
	"time"

	ticketmail "github.com/dticket/backend/internal/mail"
	"github.com/dticket/backend/internal/platform/auditlog"
	"github.com/dticket/backend/internal/platform/grpcx"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/platform/proxyaddr"
	"github.com/dticket/backend/internal/tickets"
	"github.com/dticket/backend/internal/tickets/qr"
)

// Config is the api process configuration, read from the environment by LoadConfig.
type Config struct {
	Port int // API_PORT, legacy API_STUB_PORT, default 4023 (the gateway's facade owns 4020 since Task 8)
	// InternalAddr is API_INTERNAL_ADDR (default ":9020"): the internal listener (/healthz, /readyz,
	// /metrics), never published or routed by the gateway.
	InternalAddr string
	DatabaseURL  string // DATABASE_URL
	RedisURL     string // REDIS_URL
	RedisCAFile  string // REDIS_CA_FILE: CA of a rediss:// server (the dev CA; empty = system roots)
	// KafkaBrokers is KAFKA_BROKERS (comma list of host:port, default 127.0.0.1:19092, the compose EXTERNAL
	// listener). The outbox relay publishes there (never on a request path); the api starts and serves
	// without a reachable Kafka, and the outbox rows wait.
	KafkaBrokers []string
	// KafkaSecurity is KAFKA_TLS / KAFKA_CA_FILE / KAFKA_SASL_* (zero = plaintext).
	KafkaSecurity kafkax.Security
	// Audit is the audit log's producer (AUDITLOG_ENABLED, AUDITLOG_HASH_SALT, AUDITLOG_QUEUE_SIZE,
	// AUDITLOG_KAFKA_BROKERS; platform/auditlog). The zero value is off. The service sets Audit.Service.
	Audit auditlog.Config
	// TicketingMode is TICKETING_MODE: "service" (default: the ticketing service issues the tickets from
	// order.paid on Kafka; the api runs nothing of ticketing) or "inprocess" (the rollback: payments queues
	// tickets.issue in the ticketing schema with PAID and the api runs ticketing itself).
	TicketingMode string
	// TicketSigner signs the ticket QRs when TicketingMode is inprocess (TICKET_SIGNING_KEYS,
	// TICKET_SIGNING_ACTIVE_KID; required then outside development / test; nil in development without them:
	// tickets.issue retries). nil with TicketingMode service (cmd/ticketing signs).
	TicketSigner *qr.Signer
	// NotificationMode is NOTIFICATION_MODE: "service" (default: cmd/notification consumes tickets.issued,
	// sends the ticket e-mail and serves /v1/admin/emails*; the api runs nothing of it) or "inprocess" (the
	// rollback: the api runs the notification consumer, the email.send runner on the notification schema and
	// the e-mail routes; with TICKETING_MODE=inprocess its ticketing also queues the e-mail in the issuing
	// transaction). "kafka" (Task 5's name for the consumer-in-the-api mode) is read as "service".
	NotificationMode string
	// WebBaseURL is WEB_BASE_URL (mail.ParseWebBaseURL), read with NotificationMode inprocess only: the ticket
	// e-mail links to {WebBaseURL}/tickets.
	WebBaseURL string
	// GRPCAddr is API_GRPC_ADDR (default ":9023"): the commerce gRPC server (OrderQueryService ←
	// notification), never published. Outside DevEnv it needs GRPCTLS (mTLS, the caller is the certificate
	// SAN); in dev it is plaintext and the caller is the x-dticket-caller header.
	GRPCAddr string
	GRPCTLS  grpcx.TLSFiles // GRPC_TLS_CERT, GRPC_TLS_KEY, GRPC_TLS_CA
	// CustomerSource is CUSTOMER_SOURCE: "projection" (default: POST /v1/me/orders reads its buyer from
	// commerce.customer_proj, with ProfileService.GetBuyerProfile on a miss or a row older than the token's
	// cv) or "table" (the rollback: identity's customer row, read directly while it shares the database).
	CustomerSource string
	// SaleStateSource is SALE_STATE_SOURCE: "projection" (default since plan services-split Task 10: holds,
	// orders, payments and the guard lock / read commerce.sale_event / sale_show, the orders.cancel_show job
	// closes the orders of a cancel) or "catalog" (the rollback: they read catalog's event / show rows; the
	// cancel job then waits until catalog's rows show the cancel too).
	SaleStateSource string
	// GuardQueueSource is GUARD_QUEUE_SOURCE: "projection" (default since plan services-split Task 14: the
	// guard's PG reads of the waiting room, Resolve and the Redis-down fallbacks, go to commerce.wr_queue /
	// wr_revocation, fed by the consumer group commerce.wr-projection) or "wrpg" (the rollback: the waiting
	// room's own tables, with ops/grant-wr-to-commerce.sql).
	GuardQueueSource string
	// IdentityMode is IDENTITY_MODE: "remote" (default: cmd/identity serves /v1/auth/*, /v1/me, /dev/* and the
	// identity gRPC; the api mounts no identity route, verifies buyer tokens against IdentityJwksURL and calls
	// IdentityGRPCAddr) or "inprocess" (the rollback: the api runs identity on its own pool with
	// search_path=identity, registers its gRPC services on API_GRPC_ADDR and relays identity.outbox). The
	// queue's adapter values of the same variable (mock, real), which a shared env file carries, read as remote.
	IdentityMode string
	// IdentityJwksURL is IDENTITY_JWKS_URL (default http://localhost:4021/v1/auth/.well-known/jwks.json):
	// identity's key set, cached (jwks.BuyerOptions), in remote mode.
	IdentityJwksURL string
	// IdentityGRPCAddr is IDENTITY_GRPC (default localhost:9021 in remote
	// mode): identity's gRPC (ProfileService for the customer_proj fallback, CustomerAdminService for a risk
	// flag's block). inprocess with it unset = this api's own gRPC server.
	IdentityGRPCAddr string
	// IdentityGRPCServerName is IDENTITY_GRPC_SERVER_NAME: the certificate name the mTLS client of identity's
	// gRPC expects. Default: identity when IDENTITY_GRPC names a server, commerce when the api dials its own
	// (inprocess, IDENTITY_GRPC unset). The rollback with IDENTITY_GRPC=api:9023 sets commerce.
	IdentityGRPCServerName string

	WrJwksURL    string // WR_JWKS_URL (admission tokens), default http://localhost:$QUEUE_HTTP_PORT/wr/v1/.well-known/jwks.json
	ApiTaskCount int    // API_TASK_COUNT, default 1: only the fallback replica count for holdRate when Redis is down; commerce counts live replicas (instance heartbeat)
	// Pools (07 §2): requests and background workers (job queue, sweeper) never share connections.
	PGMaxConns int // PG_MAX_CONNS, request pool, default 10
	// WORKER_PG_MAX_CONNS, worker pool, default 8 (>= 2). Sizing rule: ≥ the batch of the busiest queue
	// (hold.expire and payment.query run 8 handlers each, every handler holds ≤ 1 connection at a time); below
	// it an expiry wave at a sale's end waits on the pool instead of on PG.
	WorkerPGMaxConns int

	// Buyer access tokens are issued by the identity module in this process (iss/aud below) and verified
	// against its own key; the queue verifies them through IDENTITY_JWKS_URL (this api's JWKS route).
	IdentityIssuer   string // IDENTITY_ISSUER, default dticket-identity
	IdentityAudience string // IDENTITY_AUDIENCE, default web
	OtpMode          string // OTP_MODE: log (real is refused until a provider exists)
	OtpPepper        string // OTP_PEPPER; required unless DevEnv (then a public dev default)
	IdentityDev      bool   // IDENTITY_DEV=1: /dev/token, /dev/otp/last, /dev/login; only when DevEnv
	CookieInsecure   bool   // COOKIE_INSECURE=1: dt_rt without Secure; only when DevEnv
	PrivateJWK       string // IDENTITY_PRIVATE_JWK (Ed25519 private JWK JSON); required unless DevEnv (then ephemeral)
	Kid              string // IDENTITY_KID, default dticket-identity-1

	// Client IP for per-IP limits (proxyaddr, the queue's semantics): TRUST_PROXY_HOPS (default 0: the
	// socket address; dev sets 1 for nginx :8080), or TRUST_PROXY_CIDRS (comma list, wins when set).
	TrustProxyHops  int
	TrustProxyCIDRs []string

	// StaffAuthMode: STAFF_AUTH_MODE for the admin catalog routes: "real" (default; spec 04 not built, so
	// every staff request is 401) or "mock" (X-Dev-Staff: <uuid>, only when DevEnv).
	StaffAuthMode string

	// Payments (internal/payments, 02 §8). PaymentMethods: PAYMENT_METHODS comma list of MOCK | VNPAY | MOMO
	// (default MOCK in a dev environment, none elsewhere; MOCK is refused outside development / test).
	// PaymentPublicBaseURL: PAYMENT_PUBLIC_BASE_URL, our public origin for gateway return / IPN URLs and the
	// mock pay URL (https outside dev; dev default http://localhost:8080, the buyer edge).
	// PaymentReturnOrigins: PAYMENT_RETURN_ORIGINS, comma list of exact http(s) origins (normalized by
	// NormalizeOrigin; https outside dev) the buyer's browser may be sent back to: the gateway return URL follows
	// the Origin (else Referer) of POST /v1/me/orders/{id}/payments when it is listed, otherwise
	// PaymentPublicBaseURL (the IPN URL is always PaymentPublicBaseURL). Dev default: http://localhost:8080,
	// http://127.0.0.1:8080 and PaymentPublicBaseURL; elsewhere unset means PaymentPublicBaseURL only.
	PaymentMethods       []string
	PaymentPublicBaseURL string
	PaymentReturnOrigins []string
	MockSecret           string // MOCK_SECRET: HMAC key of the mock gateway's IPN form (dev default)
	VNPayTmnCode         string // VNPAY_TMN_CODE
	VNPayHashSecret      string // VNPAY_HASH_SECRET
	VNPayPayURL          string // VNPAY_PAY_URL  (…/paymentv2/vpcpay.html)
	VNPayAPIURL          string // VNPAY_API_URL  (…/merchant_webapi/api/transaction: querydr, refund)
	MoMoPartnerCode      string // MOMO_PARTNER_CODE
	MoMoAccessKey        string // MOMO_ACCESS_KEY
	MoMoSecretKey        string // MOMO_SECRET_KEY
	// PaymentUnconfirmedAfter: PAYMENT_UNCONFIRMED_AFTER (default 30m, ≥ 1m). An attempt with no gateway result
	// this long after its hold expired opens a PAYMENT_UNCONFIRMED incident (payments.Service.UnconfirmedAfter).
	PaymentUnconfirmedAfter time.Duration
	MoMoEndpoint            string // MOMO_ENDPOINT (https://test-payment.momo.vn; /v2/gateway/api/… appended)

	// Media (internal/media, 01 §1.6): the object store over the S3 API (SeaweedFS in dev, AWS S3 in production) and
	// the CDN origin of the stored keys. Incomplete or invalid S3 settings never stop the api: MediaEnabled is
	// false, MediaDisabledReason says why (logged at startup) and the upload routes answer 503 MEDIA_UNAVAILABLE.
	S3Endpoint          string // S3_ENDPOINT: api → store, host[:port] (dev s3:8333 in compose, localhost:9000 on the host)
	S3PublicEndpoint    string // S3_PUBLIC_ENDPOINT: browser → store origin for presigned PUTs (dev http://localhost:9000)
	S3Region            string // S3_REGION, default us-east-1
	S3AccessKey         string // S3_ACCESS_KEY
	S3SecretKey         string // S3_SECRET_KEY
	S3UseSSL            bool   // S3_USE_SSL (true | false), default false in dev, true elsewhere
	S3Bucket            string // S3_BUCKET: public media, processed objects only (dev dticket-media-dev)
	S3UploadBucket      string // S3_UPLOAD_BUCKET: private, presigned PUT target for raw uploads (dev dticket-uploads-dev)
	MediaPublicBaseURL  string // MEDIA_PUBLIC_BASE_URL: CDN origin of media keys (dev http://localhost:8090, the nginx CDN)
	MediaEnabled        bool
	MediaDisabledReason string

	// Checkout anti-bot (07 §8.1, internal/orders antibot.go, internal/risk). CheckoutTurnstile:
	// CHECKOUT_TURNSTILE off | log | enforce (off only in a dev environment, its default there; enforce is the
	// default elsewhere). TurnstileMode: TURNSTILE_MODE mock | real, the queue's variable (mock only in a dev
	// environment, its default there; mock accepts the token "pass"). TurnstileSecret: TURNSTILE_SECRET,
	// required for real unless CheckoutTurnstile is off. RiskBlockScore: RISK_BLOCK_SCORE ≥ 1 (default 80),
	// the (customer, show) score at which new holds are refused.
	CheckoutTurnstile string
	TurnstileMode     string
	TurnstileSecret   string
	RiskBlockScore    int
	// RiskPGMaxConns: RISK_PG_MAX_CONNS ≥ 1 (default 2), the risk evaluations' own pool; it also caps the
	// evaluations in flight (beyond it they are dropped and counted, never queued behind hold expiry).
	RiskPGMaxConns int

	// Ticket e-mail (internal/mail): SMTP_HOST unset → the messages are kept as LOGGED (a log line, no send).
	// SMTP_PORT default 587 (STARTTLS when offered); PLAIN auth only when SMTP_USER is set; SMTP_FROM default
	// "DTicket <no-reply@dticket.local>" (an RFC 5322 address, refused at startup otherwise).
	SMTPHost     string
	SMTPPort     int
	SMTPUser     string
	SMTPPassword string
	SMTPFrom     string

	LogLevel string // LOG_LEVEL
	AppEnv   string // APP_ENV
	// DevEnv: APP_ENV is development or test (and NODE_ENV is not production). Only then are the dev
	// conveniences (IDENTITY_DEV, COOKIE_INSECURE, the dev OTP pepper, an ephemeral signing key) accepted.
	DevEnv bool
}

const devPepper = "dev-otp-pepper-change-me"

// LoadConfig builds a Config from env; it applies defaults and rejects unsafe combinations.
func LoadConfig(env map[string]string) (Config, error) {
	get := func(keys ...string) string {
		for _, k := range keys {
			if v := strings.TrimSpace(env[k]); v != "" {
				return v
			}
		}
		return ""
	}
	atoi := func(def int, name string, keys ...string) (int, error) {
		v := get(keys...)
		if v == "" {
			return def, nil
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			return 0, fmt.Errorf("%s: %q is not an integer", name, v)
		}
		return n, nil
	}
	var c Config
	var err error
	if c.Port, err = atoi(4023, "API_PORT", "API_PORT", "API_STUB_PORT"); err != nil {
		return Config{}, err
	}
	if c.Port < 1 || c.Port > 65535 {
		return Config{}, fmt.Errorf("API_PORT: %d out of range", c.Port)
	}
	c.InternalAddr = ":9020"
	if v := get("API_INTERNAL_ADDR"); v != "" {
		c.InternalAddr = v
	}
	if _, p, err := net.SplitHostPort(c.InternalAddr); err != nil || p == "" {
		return Config{}, fmt.Errorf("API_INTERNAL_ADDR: %q is not host:port or :port", c.InternalAddr)
	} else if p == strconv.Itoa(c.Port) {
		return Config{}, fmt.Errorf("API_INTERNAL_ADDR: %q uses API_PORT", c.InternalAddr)
	}
	if c.ApiTaskCount, err = atoi(1, "API_TASK_COUNT", "API_TASK_COUNT"); err != nil {
		return Config{}, err
	}
	if c.ApiTaskCount < 1 {
		return Config{}, errors.New("API_TASK_COUNT must be >= 1")
	}
	if c.PGMaxConns, err = atoi(10, "PG_MAX_CONNS", "PG_MAX_CONNS"); err != nil {
		return Config{}, err
	}
	if c.PGMaxConns < 1 {
		return Config{}, errors.New("PG_MAX_CONNS must be >= 1")
	}
	if c.WorkerPGMaxConns, err = atoi(8, "WORKER_PG_MAX_CONNS", "WORKER_PG_MAX_CONNS"); err != nil {
		return Config{}, err
	}
	if c.WorkerPGMaxConns < 2 {
		return Config{}, errors.New("WORKER_PG_MAX_CONNS must be >= 2")
	}
	c.DatabaseURL = get("DATABASE_URL")
	if c.DatabaseURL == "" {
		c.DatabaseURL = "postgres://dticket:dticket@localhost:5432/dticket"
	}
	c.RedisURL = get("REDIS_URL")
	if c.RedisURL == "" {
		c.RedisURL = "redis://localhost:6379"
	}
	c.RedisCAFile = get("REDIS_CA_FILE")
	if c.KafkaBrokers, err = kafkax.ParseBrokers(get("KAFKA_BROKERS")); err != nil {
		return Config{}, fmt.Errorf("KAFKA_BROKERS: %w", err)
	}
	if c.KafkaSecurity, err = kafkax.SecurityFromGetter(func(k string) string { return get(k) }); err != nil {
		return Config{}, err
	}
	switch c.TicketingMode = get("TICKETING_MODE"); c.TicketingMode {
	case "":
		c.TicketingMode = "service"
	case "service", "inprocess":
	default:
		return Config{}, fmt.Errorf("TICKETING_MODE: %q is not service or inprocess", c.TicketingMode)
	}
	switch c.NotificationMode = get("NOTIFICATION_MODE"); c.NotificationMode {
	case "", "kafka":
		c.NotificationMode = "service"
	case "service", "inprocess":
	default:
		return Config{}, fmt.Errorf("NOTIFICATION_MODE: %q is not service or inprocess", c.NotificationMode)
	}
	if c.NotificationMode == "inprocess" {
		if c.WebBaseURL, err = ticketmail.ParseWebBaseURL(get("WEB_BASE_URL"), platform.IsDevelopment(env)); err != nil {
			return Config{}, err
		}
	}
	c.GRPCAddr = ":9023"
	if v := get("API_GRPC_ADDR"); v != "" {
		c.GRPCAddr = v
	}
	if _, p, err := net.SplitHostPort(c.GRPCAddr); err != nil || p == "" {
		return Config{}, fmt.Errorf("API_GRPC_ADDR: %q is not host:port or :port", c.GRPCAddr)
	} else if _, ip, _ := net.SplitHostPort(c.InternalAddr); p == strconv.Itoa(c.Port) || p == ip {
		return Config{}, fmt.Errorf("API_GRPC_ADDR: %q uses API_PORT or API_INTERNAL_ADDR's port", c.GRPCAddr)
	}
	switch c.CustomerSource = get("CUSTOMER_SOURCE"); c.CustomerSource {
	case "":
		c.CustomerSource = "projection"
	case "projection", "table":
	default:
		return Config{}, fmt.Errorf("CUSTOMER_SOURCE: %q is not projection or table", c.CustomerSource)
	}
	switch c.SaleStateSource = get("SALE_STATE_SOURCE"); c.SaleStateSource {
	case "":
		c.SaleStateSource = "projection"
	case "catalog", "projection":
	default:
		return Config{}, fmt.Errorf("SALE_STATE_SOURCE: %q is not catalog or projection", c.SaleStateSource)
	}
	switch c.GuardQueueSource = get("GUARD_QUEUE_SOURCE"); c.GuardQueueSource {
	case "":
		c.GuardQueueSource = "projection"
	case "projection", "wrpg":
	default:
		return Config{}, fmt.Errorf("GUARD_QUEUE_SOURCE: %q is not projection or wrpg", c.GuardQueueSource)
	}
	switch c.IdentityMode = get("IDENTITY_MODE"); c.IdentityMode {
	case "", "mock", "real": // unset, or the queue's adapter mode from a shared env file
		c.IdentityMode = "remote"
	case "remote", "inprocess":
	default:
		return Config{}, fmt.Errorf("IDENTITY_MODE: %q is not remote or inprocess", c.IdentityMode)
	}
	// IDENTITY_GRPC only: IDENTITY_GRPC_ADDR is cmd/identity's own listen address (Task 7's api name for this
	// client is gone, so a shared env file cannot point the api at a bare ":9021")
	if c.IdentityGRPCAddr = get("IDENTITY_GRPC"); c.IdentityGRPCAddr == "" && c.IdentityMode == "remote" {
		c.IdentityGRPCAddr = "localhost:9021"
	}
	if c.IdentityGRPCAddr != "" {
		if _, p, err := net.SplitHostPort(c.IdentityGRPCAddr); err != nil || p == "" {
			return Config{}, fmt.Errorf("IDENTITY_GRPC: %q is not host:port", c.IdentityGRPCAddr)
		}
	}
	if c.IdentityGRPCServerName = get("IDENTITY_GRPC_SERVER_NAME"); c.IdentityGRPCServerName == "" {
		c.IdentityGRPCServerName = "identity"
		if c.IdentityGRPCAddr == "" {
			c.IdentityGRPCServerName = "commerce" // its own server, its own certificate
		}
	}
	if c.IdentityJwksURL = get("IDENTITY_JWKS_URL"); c.IdentityJwksURL == "" {
		c.IdentityJwksURL = "http://localhost:4021/v1/auth/.well-known/jwks.json"
	}
	if u, err := url.Parse(c.IdentityJwksURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return Config{}, fmt.Errorf("IDENTITY_JWKS_URL: %q is not an http(s) URL", c.IdentityJwksURL)
	}
	c.GRPCTLS = grpcx.TLSFiles{Cert: get("GRPC_TLS_CERT"), Key: get("GRPC_TLS_KEY"), CA: get("GRPC_TLS_CA")}
	if err := c.GRPCTLS.Validate(); err != nil {
		return Config{}, err
	}
	c.WrJwksURL = get("WR_JWKS_URL")
	if c.WrJwksURL == "" {
		qp := get("QUEUE_HTTP_PORT")
		if qp == "" {
			qp = "3000"
		}
		c.WrJwksURL = "http://localhost:" + qp + "/wr/v1/.well-known/jwks.json"
	}
	c.AppEnv = get("APP_ENV")
	c.DevEnv = platform.IsDevelopment(env) // one switch for api and queue (round 5 M2)
	// the audit log (platform/auditlog): on by default in development and test, off in production until
	// AUDITLOG_ENABLED=true (then AUDITLOG_HASH_SALT is required)
	if c.Audit, err = auditlog.FromEnv(func(k string) string { return get(k) }, "", c.KafkaBrokers, c.KafkaSecurity, !c.DevEnv, nil); err != nil {
		return Config{}, err
	}
	if c.TicketingMode == "inprocess" {
		if c.TicketSigner, err = tickets.LoadSigner(func(k string) string { return env[k] }, c.DevEnv, slog.Default()); err != nil {
			return Config{}, fmt.Errorf("TICKETING_MODE=inprocess: %w", err)
		}
	}
	switch c.StaffAuthMode = get("STAFF_AUTH_MODE"); c.StaffAuthMode {
	case "", "real":
		c.StaffAuthMode = "real"
	case "mock":
		if !c.DevEnv {
			return Config{}, fmt.Errorf("STAFF_AUTH_MODE=mock is only accepted with APP_ENV=development or test (APP_ENV=%q)", c.AppEnv)
		}
	default:
		return Config{}, fmt.Errorf("STAFF_AUTH_MODE: unknown %q (mock | real)", c.StaffAuthMode)
	}
	if err := loadPayments(&c, get); err != nil {
		return Config{}, err
	}
	// identity's own settings: always the token's iss / aud (BuyerAuth checks them) and the client-IP rule;
	// the signing key, OTP and dev switches only when identity runs here (the rollback): cmd/identity checks
	// them otherwise (LoadIdentityConfig)
	if err := loadIdentity(&c, get, atoi, c.IdentityMode == "inprocess"); err != nil {
		return Config{}, err
	}
	c.LogLevel = get("LOG_LEVEL")
	if err := loadAntiBot(&c, get); err != nil {
		return Config{}, err
	}
	loadMedia(&c, get)
	if err := loadSMTP(&c, get, atoi); err != nil {
		return Config{}, err
	}
	if !c.DevEnv && !c.GRPCTLS.Set() {
		return Config{}, errors.New("GRPC_TLS_CERT, GRPC_TLS_KEY and GRPC_TLS_CA are required outside development / test (the gRPC server's mTLS)")
	}
	return c, nil
}

// loadIdentity reads the identity settings (see Config.IdentityIssuer …). own: identity runs in this process,
// so its signing key, OTP and dev switches are read and checked too. Uses c.DevEnv and c.AppEnv.
func loadIdentity(c *Config, get func(...string) string, atoi func(int, string, ...string) (int, error), own bool) error {
	var err error
	c.IdentityIssuer = get("IDENTITY_ISSUER")
	if c.IdentityIssuer == "" {
		c.IdentityIssuer = "dticket-identity"
	}
	c.IdentityAudience = get("IDENTITY_AUDIENCE")
	if c.IdentityAudience == "" {
		c.IdentityAudience = "web"
	}
	c.OtpMode = get("OTP_MODE")
	switch c.OtpMode {
	case "":
		c.OtpMode = "log"
	case "log":
	case "real":
		return errors.New("OTP_MODE=real: no SMS/email provider yet; use OTP_MODE=log")
	default:
		return fmt.Errorf("OTP_MODE: unknown %q", c.OtpMode)
	}
	if c.TrustProxyHops, err = atoi(0, "TRUST_PROXY_HOPS", "TRUST_PROXY_HOPS"); err != nil {
		return err
	}
	if c.TrustProxyHops < 0 {
		return errors.New("TRUST_PROXY_HOPS must be >= 0")
	}
	if v := get("TRUST_PROXY_CIDRS"); v != "" {
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); p != "" {
				c.TrustProxyCIDRs = append(c.TrustProxyCIDRs, p)
			}
		}
		if _, err := proxyaddr.New(nil, c.TrustProxyCIDRs); err != nil {
			return fmt.Errorf("TRUST_PROXY_CIDRS: %w", err)
		}
	}
	if c.Kid = get("IDENTITY_KID"); c.Kid == "" {
		c.Kid = "dticket-identity-1"
	}
	if !own {
		return nil
	}
	c.IdentityDev = get("IDENTITY_DEV") == "1"
	if c.IdentityDev && !c.DevEnv {
		return fmt.Errorf("IDENTITY_DEV=1 is only accepted with APP_ENV=development or test (APP_ENV=%q)", c.AppEnv)
	}
	c.CookieInsecure = get("COOKIE_INSECURE") == "1"
	if c.CookieInsecure && !c.DevEnv {
		return fmt.Errorf("COOKIE_INSECURE=1 is only accepted with APP_ENV=development or test (APP_ENV=%q)", c.AppEnv)
	}
	c.OtpPepper = get("OTP_PEPPER")
	if c.OtpPepper == "" {
		if !c.DevEnv {
			return errors.New("OTP_PEPPER is required unless APP_ENV=development or test")
		}
		c.OtpPepper = devPepper
	}
	c.PrivateJWK = get("IDENTITY_PRIVATE_JWK")
	if c.PrivateJWK == "" && !c.DevEnv {
		return errors.New("IDENTITY_PRIVATE_JWK is required unless APP_ENV=development or test")
	}
	if c.OtpMode == "log" && !c.DevEnv {
		return fmt.Errorf("OTP_MODE=log prints OTP codes to the log: only accepted with APP_ENV=development or test (APP_ENV=%q)", c.AppEnv)
	}
	return nil
}

// loadSMTP reads the SMTP_* settings (see Config.SMTPHost).
func loadSMTP(c *Config, get func(...string) string, atoi func(int, string, ...string) (int, error)) error {
	c.SMTPHost, c.SMTPUser, c.SMTPPassword = get("SMTP_HOST"), get("SMTP_USER"), get("SMTP_PASSWORD")
	var err error
	if c.SMTPPort, err = atoi(587, "SMTP_PORT", "SMTP_PORT"); err != nil {
		return err
	}
	if c.SMTPPort < 1 || c.SMTPPort > 65535 {
		return fmt.Errorf("SMTP_PORT: %d out of range", c.SMTPPort)
	}
	if c.SMTPFrom = get("SMTP_FROM"); c.SMTPFrom == "" {
		c.SMTPFrom = "DTicket <no-reply@dticket.local>"
	}
	if strings.ContainsAny(c.SMTPFrom, "\r\n") {
		return errors.New("SMTP_FROM: CR / LF not allowed")
	}
	if _, err := mail.ParseAddress(c.SMTPFrom); err != nil {
		return fmt.Errorf("SMTP_FROM: %q is not an e-mail address: %w", c.SMTPFrom, err)
	}
	return nil
}

// loadAntiBot reads the checkout anti-bot settings (see Config.CheckoutTurnstile). Uses c.DevEnv.
func loadAntiBot(c *Config, get func(...string) string) error {
	switch c.CheckoutTurnstile = strings.ToLower(get("CHECKOUT_TURNSTILE")); c.CheckoutTurnstile {
	case "":
		c.CheckoutTurnstile = "enforce"
		if c.DevEnv {
			c.CheckoutTurnstile = "off"
		}
	case "off":
		if !c.DevEnv {
			return fmt.Errorf("CHECKOUT_TURNSTILE=off is only accepted with APP_ENV=development or test (APP_ENV=%q); use log to stop enforcing", c.AppEnv)
		}
	case "log", "enforce":
	default:
		return fmt.Errorf("CHECKOUT_TURNSTILE: unknown %q (off | log | enforce)", c.CheckoutTurnstile)
	}
	switch c.TurnstileMode = strings.ToLower(get("TURNSTILE_MODE")); c.TurnstileMode {
	case "":
		c.TurnstileMode = "real"
		if c.DevEnv {
			c.TurnstileMode = "mock"
		}
	case "mock":
		if !c.DevEnv {
			return fmt.Errorf("TURNSTILE_MODE=mock is only accepted with APP_ENV=development or test (APP_ENV=%q)", c.AppEnv)
		}
	case "real":
	default:
		return fmt.Errorf("TURNSTILE_MODE: unknown %q (mock | real)", c.TurnstileMode)
	}
	c.TurnstileSecret = get("TURNSTILE_SECRET")
	if !c.DevEnv && wradapters.IsTurnstileTestSecret(c.TurnstileSecret) {
		// GO-API-132: Cloudflare's test secrets pass (or fail) every token: never outside development / test
		return fmt.Errorf("TURNSTILE_SECRET is a Cloudflare test secret: refused outside APP_ENV=development or test (APP_ENV=%q)", c.AppEnv)
	}
	if c.TurnstileMode == "real" && c.CheckoutTurnstile != "off" && c.TurnstileSecret == "" {
		return fmt.Errorf("TURNSTILE_SECRET is required when TURNSTILE_MODE=real and CHECKOUT_TURNSTILE=%s", c.CheckoutTurnstile)
	}
	c.RiskBlockScore = 80
	if v := get("RISK_BLOCK_SCORE"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return fmt.Errorf("RISK_BLOCK_SCORE: %q must be an integer >= 1", v)
		}
		c.RiskBlockScore = n
	}
	c.RiskPGMaxConns = 2
	if v := get("RISK_PG_MAX_CONNS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return fmt.Errorf("RISK_PG_MAX_CONNS: %q must be an integer >= 1", v)
		}
		c.RiskPGMaxConns = n
	}
	return nil
}

// loadMedia reads the S3 / CDN settings; it never fails (see Config.MediaEnabled).
func loadMedia(c *Config, get func(...string) string) {
	c.S3Endpoint, c.S3PublicEndpoint = get("S3_ENDPOINT"), strings.TrimRight(get("S3_PUBLIC_ENDPOINT"), "/")
	c.S3AccessKey, c.S3SecretKey, c.S3Bucket = get("S3_ACCESS_KEY"), get("S3_SECRET_KEY"), get("S3_BUCKET")
	c.S3UploadBucket = get("S3_UPLOAD_BUCKET")
	c.S3Region = get("S3_REGION")
	if c.S3Region == "" {
		c.S3Region = "us-east-1"
	}
	c.S3UseSSL = !c.DevEnv
	disable := func(why string) { c.MediaEnabled, c.MediaDisabledReason = false, why }
	// first: the CDN base alone builds the coverUrls of images already stored, whatever the S3 settings say
	if base := strings.TrimRight(get("MEDIA_PUBLIC_BASE_URL"), "/"); base != "" {
		if why := originErr("MEDIA_PUBLIC_BASE_URL", base, c.DevEnv); why != "" {
			disable(why)
			return
		}
		c.MediaPublicBaseURL = base
	}
	if v := get("S3_USE_SSL"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			disable(fmt.Sprintf("S3_USE_SSL: %q is not a boolean", v))
			return
		}
		c.S3UseSSL = b
	}
	var missing []string
	for _, kv := range [][2]string{{"S3_ENDPOINT", c.S3Endpoint}, {"S3_ACCESS_KEY", c.S3AccessKey}, {"S3_SECRET_KEY", c.S3SecretKey},
		{"S3_BUCKET", c.S3Bucket}, {"S3_UPLOAD_BUCKET", c.S3UploadBucket}, {"MEDIA_PUBLIC_BASE_URL", c.MediaPublicBaseURL}} {
		if kv[1] == "" {
			missing = append(missing, kv[0])
		}
	}
	if len(missing) > 0 {
		disable("not configured: " + strings.Join(missing, ", ") + " unset")
		return
	}
	if c.S3UploadBucket == c.S3Bucket {
		// the media bucket is anonymously readable (behind the CDN): raw uploads must never land in it
		disable(fmt.Sprintf("S3_UPLOAD_BUCKET: %q must differ from S3_BUCKET (raw uploads stay private)", c.S3UploadBucket))
		return
	}
	if strings.Contains(c.S3Endpoint, "/") {
		disable(fmt.Sprintf("S3_ENDPOINT: %q must be host[:port] (no scheme; S3_USE_SSL picks https)", c.S3Endpoint))
		return
	}
	if c.S3PublicEndpoint != "" {
		if why := originErr("S3_PUBLIC_ENDPOINT", c.S3PublicEndpoint, c.DevEnv); why != "" {
			disable(why)
			return
		}
	}
	c.MediaEnabled = true
}

// originErr: "" when v is an http(s) origin (https outside a dev environment).
func originErr(name, v string, dev bool) string {
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
		return fmt.Sprintf("%s: %q is not an http(s) origin", name, v)
	}
	if u.Scheme != "https" && !dev {
		return name + " must be https outside development / test"
	}
	return ""
}

const devMockSecret = "dev-mock-payment-secret"

// loadPayments reads the payment gateway settings (see Config). A gateway listed in PAYMENT_METHODS must
// have all of its credentials; MOCK only runs in a dev environment.
func loadPayments(c *Config, get func(...string) string) error {
	list := get("PAYMENT_METHODS")
	if list == "" && c.DevEnv {
		list = "MOCK"
	}
	seen := map[string]bool{}
	for _, m := range strings.Split(list, ",") {
		m = strings.ToUpper(strings.TrimSpace(m))
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true
		need := map[string][]string{
			"MOCK":  nil,
			"VNPAY": {"VNPAY_TMN_CODE", "VNPAY_HASH_SECRET", "VNPAY_PAY_URL", "VNPAY_API_URL"},
			"MOMO":  {"MOMO_PARTNER_CODE", "MOMO_ACCESS_KEY", "MOMO_SECRET_KEY", "MOMO_ENDPOINT"},
		}
		keys, ok := need[m]
		if !ok {
			return fmt.Errorf("PAYMENT_METHODS: unknown method %q (MOCK | VNPAY | MOMO)", m)
		}
		if m == "MOCK" && !c.DevEnv {
			return fmt.Errorf("PAYMENT_METHODS=MOCK is only accepted with APP_ENV=development or test (APP_ENV=%q)", c.AppEnv)
		}
		for _, k := range keys {
			if get(k) == "" {
				return fmt.Errorf("PAYMENT_METHODS has %s: %s is required", m, k)
			}
		}
		c.PaymentMethods = append(c.PaymentMethods, m)
	}
	c.VNPayTmnCode, c.VNPayHashSecret = get("VNPAY_TMN_CODE"), get("VNPAY_HASH_SECRET")
	c.VNPayPayURL, c.VNPayAPIURL = get("VNPAY_PAY_URL"), get("VNPAY_API_URL")
	c.MoMoPartnerCode, c.MoMoAccessKey = get("MOMO_PARTNER_CODE"), get("MOMO_ACCESS_KEY")
	c.MoMoSecretKey, c.MoMoEndpoint = get("MOMO_SECRET_KEY"), get("MOMO_ENDPOINT")
	c.PaymentUnconfirmedAfter = 30 * time.Minute
	if v := get("PAYMENT_UNCONFIRMED_AFTER"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < time.Minute {
			return fmt.Errorf("PAYMENT_UNCONFIRMED_AFTER: %q is not a duration of at least 1m", v)
		}
		c.PaymentUnconfirmedAfter = d
	}
	c.MockSecret = get("MOCK_SECRET")
	if c.MockSecret == "" && c.DevEnv {
		c.MockSecret = devMockSecret
	}
	base := strings.TrimRight(get("PAYMENT_PUBLIC_BASE_URL"), "/")
	if base == "" && c.DevEnv {
		base = "http://localhost:8080"
	}
	if base == "" {
		if len(c.PaymentMethods) > 0 {
			return errors.New("PAYMENT_PUBLIC_BASE_URL is required when PAYMENT_METHODS is set")
		}
		return nil
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
		return fmt.Errorf("PAYMENT_PUBLIC_BASE_URL: %q is not an http(s) origin", base)
	}
	if u.Scheme != "https" && !c.DevEnv {
		return errors.New("PAYMENT_PUBLIC_BASE_URL must be https outside development / test")
	}
	c.PaymentPublicBaseURL = base
	return loadReturnOrigins(c, get("PAYMENT_RETURN_ORIGINS"))
}

// loadReturnOrigins reads PAYMENT_RETURN_ORIGINS (see Config.PaymentReturnOrigins) once the public base is known.
func loadReturnOrigins(c *Config, list string) error {
	if list == "" {
		if !c.DevEnv {
			return nil // the public base only
		}
		list = "http://localhost:8080,http://127.0.0.1:8080," + c.PaymentPublicBaseURL
	}
	seen := map[string]bool{}
	for _, v := range strings.Split(list, ",") {
		if v = strings.TrimSpace(v); v == "" {
			continue
		}
		o, ok := NormalizeOrigin(v)
		if !ok {
			return fmt.Errorf("PAYMENT_RETURN_ORIGINS: %q is not an http(s) origin (scheme://host[:port], no path)", v)
		}
		if !c.DevEnv && !strings.HasPrefix(o, "https://") {
			return fmt.Errorf("PAYMENT_RETURN_ORIGINS: %q must be https outside development / test", v)
		}
		if !seen[o] {
			seen[o] = true
			c.PaymentReturnOrigins = append(c.PaymentReturnOrigins, o)
		}
	}
	return nil
}

// LoadIdentityConfig is the configuration of the identity service (cmd/identity): the identity settings of
// LoadConfig, all of them checked (its signing key, OTP and dev switches included), plus REDIS_URL,
// KAFKA_BROKERS (its outbox relay), GRPC_TLS_* (its gRPC server's mTLS, required outside development / test),
// LOG_LEVEL and the environment switch. DatabaseURL is left to the caller (IDENTITY_DATABASE_URL).
func LoadIdentityConfig(env map[string]string) (Config, error) {
	get := func(keys ...string) string {
		for _, k := range keys {
			if v := strings.TrimSpace(env[k]); v != "" {
				return v
			}
		}
		return ""
	}
	atoi := func(def int, name string, keys ...string) (int, error) {
		v := get(keys...)
		if v == "" {
			return def, nil
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			return 0, fmt.Errorf("%s: %q is not an integer", name, v)
		}
		return n, nil
	}
	c := Config{AppEnv: get("APP_ENV"), DevEnv: platform.IsDevelopment(env), LogLevel: get("LOG_LEVEL"), IdentityMode: "inprocess"}
	if c.RedisURL = get("REDIS_URL"); c.RedisURL == "" {
		c.RedisURL = "redis://localhost:6379"
	}
	c.RedisCAFile = get("REDIS_CA_FILE")
	var err error
	if c.KafkaBrokers, err = kafkax.ParseBrokers(get("KAFKA_BROKERS")); err != nil {
		return Config{}, fmt.Errorf("KAFKA_BROKERS: %w", err)
	}
	if c.KafkaSecurity, err = kafkax.SecurityFromGetter(func(k string) string { return get(k) }); err != nil {
		return Config{}, err
	}
	if c.Audit, err = auditlog.FromEnv(func(k string) string { return get(k) }, "", c.KafkaBrokers, c.KafkaSecurity, !c.DevEnv, nil); err != nil {
		return Config{}, err
	}
	c.GRPCTLS = grpcx.TLSFiles{Cert: get("GRPC_TLS_CERT"), Key: get("GRPC_TLS_KEY"), CA: get("GRPC_TLS_CA")}
	if err := c.GRPCTLS.Validate(); err != nil {
		return Config{}, err
	}
	if err := loadIdentity(&c, get, atoi, true); err != nil {
		return Config{}, err
	}
	if !c.DevEnv && !c.GRPCTLS.Set() {
		return Config{}, errors.New("GRPC_TLS_CERT, GRPC_TLS_KEY and GRPC_TLS_CA are required outside development / test (the gRPC server's mTLS)")
	}
	return c, nil
}
