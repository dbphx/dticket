package api

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/platform/grpcx"
	"github.com/dticket/backend/internal/platform/kafkax"
)

// CatalogSchema is catalog's schema (its DSN's search_path).
const CatalogSchema = "catalog"

// CatalogConfig is the configuration of the catalog service (cmd/catalog, plan services-split Task 12): the
// public catalog (/v1/events*), the backoffice catalog API (/v1/admin/* but e-mails and risk flags), cover
// images (media.process, media.abandoned), the relay of catalog.outbox and the availability projection.
type CatalogConfig struct {
	// DatabaseURL is CATALOG_DATABASE_URL (required; DATABASE_URL is never read) with search_path catalog: role
	// svc_catalog in deployments. Without a search_path it is set to catalog; any other is refused.
	DatabaseURL string
	// SaleLockDatabaseURL is CATALOG_SALE_LOCK_DATABASE_URL (default DatabaseURL), same search_path rule: the
	// sale-lock pool holds session advisory locks, which a transaction pooler does not keep, so in a pooled
	// deployment it points at postgres directly.
	SaleLockDatabaseURL string
	// HTTPAddr (CATALOG_HTTP_ADDR, default :4022): the routes and /healthz; GRPCAddr (CATALOG_GRPC_ADDR,
	// default :9022, never published): grpc.health.v1 only (no client of CatalogQueryService exists yet);
	// InternalAddr (CATALOG_INTERNAL_ADDR, default :9122, never published or routed): /healthz, /readyz,
	// /metrics.
	HTTPAddr, GRPCAddr, InternalAddr string
	// CommerceGRPCAddr is COMMERCE_GRPC_ADDR (default localhost:9023): commerce's SaleStateService,
	// SaleControlService, InventoryAdminService and ReportService, called as catalog. CommerceGRPCServerName
	// (COMMERCE_GRPC_SERVER_NAME, default commerce) is the name its mTLS certificate must carry.
	CommerceGRPCAddr, CommerceGRPCServerName string
	// GRPCTLS is GRPC_TLS_CERT / _KEY / _CA: catalog's own certificate (SAN catalog), for its server and as
	// the client certificate commerce's allowlist checks. Required outside development / test.
	GRPCTLS      grpcx.TLSFiles
	KafkaBrokers []string
	// KafkaSecurity is KAFKA_TLS / KAFKA_CA_FILE / KAFKA_SASL_* (zero = plaintext).
	KafkaSecurity kafkax.Security
	// PGMaxConns (CATALOG_PG_MAX_CONNS, default 10): the request pool; WorkerPGMaxConns
	// (CATALOG_WORKER_PG_MAX_CONNS, default 4, >= 2): jobs, the relay, the projection consumer;
	// SaleLockPGMaxConns (CATALOG_SALE_LOCK_PG_MAX_CONNS, default 4): the sale commands' advisory locks (one
	// connection per command in flight, held across commerce's call and catalog's transaction, never a
	// request's connection).
	PGMaxConns, WorkerPGMaxConns, SaleLockPGMaxConns int
	// AvailabilitySource is AVAILABILITY_SOURCE: projection, the only value accepted. tables (the Task 11
	// rollback: commerce's counters read across the schemas) is refused since Task 12: svc_catalog cannot read
	// commerce's tables (42501), so it would break /v1/events on the next restart (final review I5). The
	// waiting room's rollback has its own variable, WR_AVAILABILITY_SOURCE.
	AvailabilitySource string
	StaffAuthMode      string // STAFF_AUTH_MODE, as LoadConfig
	// Media: the S3 / CDN settings of LoadConfig (MediaEnabled false: the upload routes answer 503).
	S3Endpoint, S3PublicEndpoint, S3Region, S3AccessKey, S3SecretKey, S3Bucket, S3UploadBucket string
	S3UseSSL                                                                                   bool
	MediaPublicBaseURL, MediaDisabledReason                                                    string
	MediaEnabled                                                                               bool
	LogLevel, AppEnv                                                                           string
	DevEnv                                                                                     bool
}

// SaleLockViaPooler reports a deployment (not development / test) whose sale-lock pool shares the catalog DSN:
// CATALOG_SALE_LOCK_DATABASE_URL is unset, so the session advisory locks would go through the transaction
// pooler, which does not keep them. cmd/catalog logs a WARN at startup.
func (c CatalogConfig) SaleLockViaPooler() bool {
	return !c.DevEnv && c.SaleLockDatabaseURL == c.DatabaseURL
}

// LoadCatalogConfig builds a CatalogConfig from env; it applies defaults and rejects unsafe combinations.
// INVENTORY_ADMIN=inprocess is refused (commerce's inventory is another process since Task 12).
func LoadCatalogConfig(env map[string]string) (CatalogConfig, error) {
	get := func(keys ...string) string {
		for _, k := range keys {
			if v := strings.TrimSpace(env[k]); v != "" {
				return v
			}
		}
		return ""
	}
	c := CatalogConfig{AppEnv: get("APP_ENV"), DevEnv: platform.IsDevelopment(env), LogLevel: get("LOG_LEVEL"),
		HTTPAddr: ":4022", GRPCAddr: ":9022", InternalAddr: ":9122", CommerceGRPCAddr: "localhost:9023",
		CommerceGRPCServerName: "commerce", PGMaxConns: 10, WorkerPGMaxConns: 4, SaleLockPGMaxConns: 4}
	// its own database only (GO-API-147): no DATABASE_URL fallback, no default
	if c.DatabaseURL = get("CATALOG_DATABASE_URL"); c.DatabaseURL == "" {
		return c, errors.New("CATALOG_DATABASE_URL is required")
	}
	var err error
	if c.DatabaseURL, err = catalogSearchPath("CATALOG_DATABASE_URL", c.DatabaseURL); err != nil {
		return c, err
	}
	c.SaleLockDatabaseURL = c.DatabaseURL
	if v := get("CATALOG_SALE_LOCK_DATABASE_URL"); v != "" {
		if c.SaleLockDatabaseURL, err = catalogSearchPath("CATALOG_SALE_LOCK_DATABASE_URL", v); err != nil {
			return c, err
		}
	}
	ports := map[string]string{}
	for _, a := range []struct {
		name string
		v    *string
	}{{"CATALOG_HTTP_ADDR", &c.HTTPAddr}, {"CATALOG_GRPC_ADDR", &c.GRPCAddr}, {"CATALOG_INTERNAL_ADDR", &c.InternalAddr}} {
		if v := get(a.name); v != "" {
			*a.v = v
		}
		_, p, err := net.SplitHostPort(*a.v)
		if err != nil || p == "" {
			return c, fmt.Errorf("%s: %q is not host:port or :port", a.name, *a.v)
		}
		if other, dup := ports[p]; dup {
			return c, fmt.Errorf("%s and %s use the same port %s", a.name, other, p)
		}
		ports[p] = a.name
	}
	if v := get("COMMERCE_GRPC_ADDR"); v != "" {
		c.CommerceGRPCAddr = v
	}
	if _, p, err := net.SplitHostPort(c.CommerceGRPCAddr); err != nil || p == "" {
		return c, fmt.Errorf("COMMERCE_GRPC_ADDR: %q is not host:port", c.CommerceGRPCAddr)
	}
	if v := get("COMMERCE_GRPC_SERVER_NAME"); v != "" {
		c.CommerceGRPCServerName = v
	}
	for _, n := range []struct {
		name string
		v    *int
		min  int
	}{{"CATALOG_PG_MAX_CONNS", &c.PGMaxConns, 1}, {"CATALOG_WORKER_PG_MAX_CONNS", &c.WorkerPGMaxConns, 2},
		{"CATALOG_SALE_LOCK_PG_MAX_CONNS", &c.SaleLockPGMaxConns, 1}} {
		if v := get(n.name); v != "" {
			i, err := strconv.Atoi(v)
			if err != nil || i < n.min {
				return c, fmt.Errorf("%s: %q is not an integer >= %d", n.name, v, n.min)
			}
			*n.v = i
		}
	}
	if c.KafkaBrokers, err = kafkax.ParseBrokers(get("KAFKA_BROKERS")); err != nil {
		return c, fmt.Errorf("KAFKA_BROKERS: %w", err)
	}
	if c.KafkaSecurity, err = kafkax.SecurityFromGetter(func(k string) string { return get(k) }); err != nil {
		return c, err
	}
	c.GRPCTLS = grpcx.TLSFiles{Cert: get("GRPC_TLS_CERT"), Key: get("GRPC_TLS_KEY"), CA: get("GRPC_TLS_CA")}
	if err := c.GRPCTLS.Validate(); err != nil {
		return c, err
	}
	if !c.DevEnv && !c.GRPCTLS.Set() {
		return c, errors.New("GRPC_TLS_CERT, GRPC_TLS_KEY and GRPC_TLS_CA are required outside development / test (catalog's mTLS certificate)")
	}
	switch v := get("INVENTORY_ADMIN"); v {
	case "", "grpc":
	case "inprocess":
		return c, errors.New("INVENTORY_ADMIN=inprocess: commerce's inventory runs in cmd/commerce since plan services-split Task 12 " +
			"(rollback: the previous images, docs/system/operations.md)")
	default:
		return c, fmt.Errorf("INVENTORY_ADMIN: %q is not grpc", v)
	}
	switch c.AvailabilitySource = get("AVAILABILITY_SOURCE"); c.AvailabilitySource {
	case "":
		c.AvailabilitySource = "projection"
	case "projection":
	case "tables":
		return c, errors.New("AVAILABILITY_SOURCE=tables: catalog reads commerce's counters only through availability_proj since " +
			"plan services-split Task 12 (svc_catalog cannot read commerce's tables); the waiting room's rollback is " +
			"WR_AVAILABILITY_SOURCE=tables (docs/system/operations.md)")
	default:
		return c, fmt.Errorf("AVAILABILITY_SOURCE: %q is not projection", c.AvailabilitySource)
	}
	switch c.StaffAuthMode = get("STAFF_AUTH_MODE"); c.StaffAuthMode {
	case "", "real":
		c.StaffAuthMode = "real"
	case "mock":
		if !c.DevEnv {
			return c, fmt.Errorf("STAFF_AUTH_MODE=mock is only accepted with APP_ENV=development or test (APP_ENV=%q)", c.AppEnv)
		}
	default:
		return c, fmt.Errorf("STAFF_AUTH_MODE: unknown %q (mock | real)", c.StaffAuthMode)
	}
	m := Config{DevEnv: c.DevEnv}
	loadMedia(&m, get)
	c.S3Endpoint, c.S3PublicEndpoint, c.S3Region, c.S3AccessKey, c.S3SecretKey = m.S3Endpoint, m.S3PublicEndpoint, m.S3Region, m.S3AccessKey, m.S3SecretKey
	c.S3Bucket, c.S3UploadBucket, c.S3UseSSL = m.S3Bucket, m.S3UploadBucket, m.S3UseSSL
	c.MediaPublicBaseURL, c.MediaEnabled, c.MediaDisabledReason = m.MediaPublicBaseURL, m.MediaEnabled, m.MediaDisabledReason
	return c, nil
}

// catalogSearchPath returns raw with search_path catalog: set when it names none, refused when it names another.
func catalogSearchPath(name, raw string) (string, error) {
	switch sp := platform.SearchPathOf(raw); sp {
	case "":
		u, err := platform.WithSearchPath(raw, CatalogSchema)
		if err != nil {
			return "", fmt.Errorf("%s: %w", name, err)
		}
		return u, nil
	case CatalogSchema:
		return raw, nil
	default:
		return "", fmt.Errorf("%s: search_path %q, want %q", name, sp, CatalogSchema)
	}
}
