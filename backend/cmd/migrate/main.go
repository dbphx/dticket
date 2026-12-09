// Command migrate applies the dticket database migrations (spec 2026-12-09-db-per-service §5). The mode comes
// from the environment:
//
// Per-service mode (any <SVC>_OWNER_DATABASE_URL set, migrations.Databases): -service=all (the default: the six
// service databases) or -service=<svc>[,<svc>…] applies each service's chain (migrations/<svc>/) to its own
// database on its owner URL. A selected service without its owner URL, an unknown name, or an external database
// (kratos_customer, kratos_staff: "external database: migrated by its own tool") is refused with exit 2 before
// any database is touched.
//   - -create-databases first creates, per instance, each selected service database and every external database
//     whose owner URL is set, with its role and ACL (migrations.CreateDatabases). Idempotent.
//   - -seed (APP_ENV=development or test only) then loads each selected service's dev seed (seed/<svc>.sql); with
//     SVC_DB_PASSWORD set it gives the roles of those databases and of the external ones present LOGIN with that
//     password, once per instance.
//   - -backfill-event-state then writes the current catalog.event.state snapshot of every event to catalog's
//     outbox and applies each one to commerce's sale projection (catalog pool from CATALOG_OWNER_DATABASE_URL,
//     commerce pool from COMMERCE_OWNER_DATABASE_URL). Idempotent: run it on deploy.
//   - -down-to=N -service=<svc> rolls that service's chain back to version N ≥ 1 (the baseline is not
//     reversible), printing each step, and exits. -down-service is refused (the baseline's Down refuses).
//   - Dev cutover (tools/dev/db-split/split.sh, spec §6.1, §6.3), each alone, -service narrowing them, the legacy
//     monolith from LEGACY_DATABASE_URL (read only):
//   - -schema-scratch (re)creates split_check_<svc> at the service's baseline version 1 on its instance;
//   - -verify-schema=DIR compares DIR/<svc>.legacy.sql with DIR/<svc>.baseline.sql (pg_dump --schema-only of the
//     legacy schema and of the scratch database) and the schema facts (migrations.VerifySchema), drops the
//     scratch databases and prints the report as JSON: exit 1 on any mismatch;
//   - -verify-copy compares the copied rows, sequences and domain invariants with the legacy database
//     (migrations.VerifyCopy) and prints the report as JSON: exit 1 on any mismatch.
//
// Legacy mode (DEPRECATED: only DATABASE_URL set, or nothing: postgres://dticket:dticket@localhost:5432/dticket)
// applies the legacy chains of the single monolith database (package legacy), as before the split: -service
// picks the service schemas after the legacy chain, -down-service=<schema> rolls one schema's chain to 0,
// -down-to=N rolls the legacy chain (or -service=<schema>'s) back to N. Both modes' variables set → exit 2.
// Removed by the follow-up ticket after the prod cutover.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/catalog"
	"github.com/dticket/backend/internal/orders/saleproj"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/migrations"
)

const (
	modeLegacy   = "legacy"
	modeServices = "services"

	defaultLegacyURL = "postgres://dticket:dticket@localhost:5432/dticket"
)

func main() {
	env := map[string]string{}
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		env[k] = v
	}
	os.Exit(run(context.Background(), os.Args[1:], env, os.Stdout, os.Stderr))
}

// usageError is a refusal before any database is touched: exit 2.
type usageError struct{ err error }

func (e usageError) Error() string { return e.err.Error() }
func (e usageError) Unwrap() error { return e.err }

func usagef(format string, a ...any) error { return usageError{fmt.Errorf(format, a...)} }

// options are the parsed flags.
type options struct {
	seed, backfill, createDBs bool
	verifyCopy, schemaScratch bool
	verifySchema              string
	service, downService      string
	downTo                    int64
	serviceSet, downToSet     bool
}

// run is the command without os.Exit: it returns the exit code (0 ok, 1 failed, 2 refused).
func run(ctx context.Context, args []string, env map[string]string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var o options
	fs.BoolVar(&o.seed, "seed", false, "dev: also load the dev seed (migrations/seed/<svc>.sql; idempotent)")
	fs.StringVar(&o.service, "service", "all", "all (the six service databases), or <svc>[,<svc>…] (legacy mode: one service schema)")
	fs.StringVar(&o.downService, "down-service", "", "legacy mode only: roll one service schema's chain back to 0 and exit")
	fs.BoolVar(&o.backfill, "backfill-event-state", false, "then write every event's catalog.event.state snapshot and apply it to commerce's sale projection")
	fs.Int64Var(&o.downTo, "down-to", 0, "roll one chain back to this version and exit: -service=<svc> (legacy mode: no -service = the legacy chain)")
	fs.BoolVar(&o.createDBs, "create-databases", false, "per-service mode: first create the databases, roles and ACLs whose owner URL is set (idempotent)")
	fs.BoolVar(&o.verifyCopy, "verify-copy", false, "cutover: compare the copied service databases with LEGACY_DATABASE_URL (JSON; exit 1 on a mismatch)")
	fs.BoolVar(&o.schemaScratch, "schema-scratch", false, "cutover: (re)create split_check_<svc> at baseline version 1 for the schema preflight")
	fs.StringVar(&o.verifySchema, "verify-schema", "", "cutover: compare DIR/<svc>.legacy.sql with DIR/<svc>.baseline.sql and the schema facts (JSON; exit 1 on a mismatch)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	fs.Visit(func(f *flag.Flag) {
		o.serviceSet = o.serviceSet || f.Name == "service"
		o.downToSet = o.downToSet || f.Name == "down-to"
	})
	err := func() error {
		mode, err := pickMode(env)
		if err != nil {
			return usageError{err}
		}
		if o.cutover() {
			if err := checkCutover(o, mode, env); err != nil {
				return usageError{err}
			}
			return runCutover(ctx, o, env, stdout)
		}
		if err := checkDownTo(o.downToSet, o.downTo, o.downService != "" || o.seed || o.backfill || o.createDBs); err != nil {
			return usageError{err}
		}
		if o.seed {
			// refuse before touching the database at all
			if err := seedAllowed(env); err != nil {
				return err
			}
		}
		if mode == modeLegacy {
			fmt.Fprintln(stderr, "DEPRECATED: legacy monolith mode (DATABASE_URL)")
			return runLegacy(ctx, o, env, stdout, stderr)
		}
		return runServices(ctx, o, env, stdout, stderr)
	}()
	if err == nil {
		return 0
	}
	fmt.Fprintln(stderr, "migrate:", err)
	if errors.As(err, new(usageError)) {
		return 2
	}
	return 1
}

// pickMode: "services" when any registry owner URL is set, "legacy" otherwise (DATABASE_URL, or nothing: the
// default URL); both kinds set → error.
func pickMode(env map[string]string) (string, error) {
	var owners []string
	for _, d := range migrations.Databases {
		if env[d.OwnerEnv()] != "" {
			owners = append(owners, d.OwnerEnv())
		}
	}
	switch {
	case len(owners) > 0 && env["DATABASE_URL"] != "":
		return "", fmt.Errorf("both DATABASE_URL (legacy monolith mode) and %s (per-service mode) are set: unset one", strings.Join(owners, ", "))
	case len(owners) > 0:
		return modeServices, nil
	default:
		return modeLegacy, nil
	}
}

// legacyURL is the legacy mode's database: DATABASE_URL, else today's default.
func legacyURL(env map[string]string) string {
	if u := env["DATABASE_URL"]; u != "" {
		return u
	}
	return defaultLegacyURL
}

// selectServices resolves -service (all, or a comma list) to registry entries in registry order. An external
// database, an unknown name, or a selected service without its owner URL in dsns is refused (usageError).
func selectServices(spec string, dsns migrations.ServiceDSNs) ([]migrations.Database, error) {
	want := map[string]bool{}
	all := strings.TrimSpace(spec) == "all"
	if !all {
		for _, n := range strings.Split(spec, ",") {
			n = strings.TrimSpace(n)
			d, ok := migrations.Lookup(n)
			switch {
			case n == "" || n == "all":
				return nil, usagef("-service=%q: all, or a comma list of service databases", spec)
			case !ok:
				return nil, usagef("-service: unknown database %q", n)
			case d.Kind == migrations.KindExternal:
				return nil, usageError{fmt.Errorf("-service=%s: %w", n, migrations.ErrExternalDatabase)}
			}
			want[n] = true
		}
	}
	var out []migrations.Database
	for _, d := range migrations.Services() {
		if !all && !want[d.Name] {
			continue
		}
		if _, ok := dsns[d.Name]; !ok {
			return nil, usagef("%s: %s is not set", d.Name, d.OwnerEnv())
		}
		out = append(out, d)
	}
	return out, nil
}

func logf(w io.Writer) func(string, ...any) {
	return func(f string, a ...any) { fmt.Fprintf(w, f+"\n", a...) }
}

// runServices is the per-service mode.
func runServices(ctx context.Context, o options, env map[string]string, stdout, stderr io.Writer) error {
	if o.downService != "" {
		return usagef("-down-service is legacy mode only (a baseline's Down refuses): use -down-to=N -service=<svc>")
	}
	dsns, err := migrations.ServiceDSNsFromEnv(env)
	if err != nil {
		return usageError{err}
	}
	if o.downToSet {
		if !o.serviceSet || strings.TrimSpace(o.service) == "all" {
			return usagef("-down-to takes -service=<svc> (one service database)")
		}
		if strings.Contains(o.service, ",") {
			return usagef("-down-to takes one service database, not %q", o.service)
		}
		if o.downTo < 1 {
			return usagef("-down-to=%d: the baseline (version 1) is not reversible: drop the database", o.downTo)
		}
	}
	sel, err := selectServices(o.service, dsns)
	if err != nil {
		return err
	}
	if o.backfill {
		for _, n := range []string{"catalog", "commerce"} {
			if _, ok := dsns[n]; !ok {
				d, _ := migrations.Lookup(n)
				return usagef("-backfill-event-state: %s is not set", d.OwnerEnv())
			}
		}
	}
	// what -create-databases and the role seed cover: the selected services and every external database present
	scope := migrations.ServiceDSNs{}
	for _, d := range sel {
		scope[d.Name] = dsns[d.Name]
	}
	for _, d := range migrations.Databases {
		if u, ok := dsns[d.Name]; ok && d.Kind == migrations.KindExternal {
			scope[d.Name] = u
		}
	}
	retry := func(fn func() error) error { return migrations.RetryLockTimeout(ctx, nil, logf(stderr), fn) }

	if o.downToSet {
		d := sel[0]
		return retry(func() error {
			return migrations.DownServiceTo(ctx, d, dsns[d.Name], o.downTo, func(line string) { fmt.Fprintln(stdout, line) })
		})
	}
	if o.createDBs {
		if err := migrations.CreateDatabases(ctx, scope); err != nil {
			return fmt.Errorf("create databases: %w", err)
		}
		insts, _ := scope.Instances()
		for _, in := range insts {
			fmt.Fprintf(stdout, "databases ready on %s: %s\n", in.Addr, strings.Join(in.Databases, ", "))
		}
	}
	for _, d := range sel {
		// a step that times out on a hot table's lock (lock_timeout) is retried: the run is idempotent
		if err := retry(func() error { return migrations.UpService(ctx, d, dsns[d.Name]) }); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "migrations applied: %s\n", d.Name)
	}
	if o.seed {
		for _, d := range sel {
			if err := migrations.SeedService(ctx, d.Name, dsns[d.Name]); err != nil {
				return err
			}
		}
		fmt.Fprintln(stdout, "seed applied")
		if pw := env["SVC_DB_PASSWORD"]; pw != "" {
			insts, err := scope.Instances()
			if err != nil {
				return err
			}
			for _, in := range insts {
				var roles []string
				for _, n := range in.Databases {
					d, _ := migrations.Lookup(n)
					roles = append(roles, d.Role())
				}
				if err := migrations.SeedRoles(ctx, scope[in.Databases[0]], pw, roles...); err != nil {
					return fmt.Errorf("instance %s: %w", in.Addr, err)
				}
				fmt.Fprintf(stdout, "roles LOGIN on %s (password from SVC_DB_PASSWORD): %s\n", in.Addr, strings.Join(roles, ", "))
			}
		} else {
			fmt.Fprintln(stdout, "service roles: NOLOGIN (SVC_DB_PASSWORD not set)")
		}
	}
	if o.backfill {
		n, err := backfillEventState(ctx, dsns["catalog"], dsns["commerce"], true)
		if err != nil {
			return fmt.Errorf("event state backfill: %w", err)
		}
		fmt.Fprintf(stdout, "event state backfill: %d events\n", n)
	}
	return nil
}

// runLegacy is the deprecated legacy monolith mode: today's behaviour on the one DATABASE_URL.
func runLegacy(ctx context.Context, o options, env map[string]string, stdout, stderr io.Writer) error {
	if o.createDBs {
		return usagef("-create-databases needs the per-service owner URLs (<SVC>_OWNER_DATABASE_URL), not DATABASE_URL")
	}
	url := legacyURL(env)
	retry := func(fn func() error) error { return migrations.RetryLockTimeout(ctx, nil, logf(stderr), fn) }
	if o.downToSet {
		schema := ""
		if o.serviceSet && o.service != "all" {
			schema = o.service
		} else if o.serviceSet {
			return usagef("-down-to takes no -service (legacy chain) or -service=<one schema>, not all")
		}
		return retry(func() error {
			return migrations.DownTo(ctx, url, schema, o.downTo, func(line string) { fmt.Fprintln(stdout, line) })
		})
	}
	if o.downService != "" {
		if err := retry(func() error { return migrations.DownService(ctx, url, o.downService) }); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "schema %s rolled back to 0\n", o.downService)
		return nil
	}
	// a step that times out on a hot table's lock (lock_timeout) is retried: the run is idempotent
	if err := retry(func() error { return migrations.UpAll(ctx, url, o.service) }); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "migrations applied (service=%s)\n", o.service)
	if o.seed {
		if err := migrations.Seed(ctx, url); err != nil {
			return err
		}
		fmt.Fprintln(stdout, "seed applied")
		if pw := env["SVC_DB_PASSWORD"]; pw != "" {
			if err := migrations.SeedRoles(ctx, url, pw); err != nil {
				return err
			}
			fmt.Fprintln(stdout, "service roles: LOGIN (password from SVC_DB_PASSWORD)")
		} else {
			fmt.Fprintln(stdout, "service roles: NOLOGIN (SVC_DB_PASSWORD not set)")
		}
	}
	if o.backfill {
		n, err := backfillEventState(ctx, url, url, false)
		if err != nil {
			return fmt.Errorf("event state backfill: %w", err)
		}
		fmt.Fprintf(stdout, "event state backfill: %d events\n", n)
	}
	return nil
}

// cutover: one of the dev cutover modes was asked for.
func (o options) cutover() bool { return o.verifyCopy || o.schemaScratch || o.verifySchema != "" }

// checkCutover: a cutover mode runs alone, in per-service mode, with LEGACY_DATABASE_URL when it reads the legacy
// database (-verify-copy, -verify-schema).
func checkCutover(o options, mode string, env map[string]string) error {
	n := 0
	for _, on := range []bool{o.verifyCopy, o.schemaScratch, o.verifySchema != ""} {
		if on {
			n++
		}
	}
	switch {
	case n > 1:
		return errors.New("-verify-copy, -schema-scratch and -verify-schema run one at a time")
	case o.seed || o.backfill || o.createDBs || o.downToSet || o.downService != "":
		return errors.New("-verify-copy / -schema-scratch / -verify-schema cannot be combined with -seed, -backfill-event-state, -create-databases, -down-to or -down-service")
	case mode != modeServices:
		return errors.New("-verify-copy / -schema-scratch / -verify-schema need the per-service owner URLs (<SVC>_OWNER_DATABASE_URL)")
	case !o.schemaScratch && env["LEGACY_DATABASE_URL"] == "":
		return errors.New("-verify-copy / -verify-schema need LEGACY_DATABASE_URL (the legacy monolith, database dticket)")
	}
	return nil
}

// runCutover runs the cutover mode o asks for on the -service selection.
func runCutover(ctx context.Context, o options, env map[string]string, stdout io.Writer) error {
	dsns, err := migrations.ServiceDSNsFromEnv(env)
	if err != nil {
		return usageError{err}
	}
	sel, err := selectServices(o.service, dsns)
	if err != nil {
		return err
	}
	var names []string
	for _, d := range sel {
		names = append(names, d.Name)
	}
	if o.schemaScratch {
		if err := migrations.BuildSchemaScratch(ctx, dsns, names); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "scratch databases at baseline version 1: %s%s\n", migrations.ScratchPrefix,
			strings.Join(names, ", "+migrations.ScratchPrefix))
		return nil
	}
	var rep migrations.Report
	if o.verifyCopy {
		rep, err = migrations.VerifyCopy(ctx, env["LEGACY_DATABASE_URL"], dsns, names)
	} else {
		rep, err = migrations.VerifySchema(ctx, env["LEGACY_DATABASE_URL"], dsns, names, func(svc string) (string, string, error) {
			l, err := os.ReadFile(filepath.Join(o.verifySchema, svc+".legacy.sql"))
			if err != nil {
				return "", "", err
			}
			b, err := os.ReadFile(filepath.Join(o.verifySchema, svc+".baseline.sql"))
			return string(l), string(b), err
		})
		if err == nil {
			err = migrations.DropSchemaScratch(ctx, dsns, names)
		}
	}
	if err != nil {
		return err
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(rep); err != nil {
		return err
	}
	if len(rep.Mismatches) > 0 {
		return fmt.Errorf("%d mismatch(es) with the legacy database", len(rep.Mismatches))
	}
	return nil
}

// checkDownTo validates -down-to: given explicitly it must be ≥ 0 (a negative value would otherwise fall through to
// the Up path and apply migrations, the opposite of what was asked) and alone (no -down-service, -seed,
// -backfill-event-state or -create-databases).
func checkDownTo(set bool, n int64, others bool) error {
	if !set {
		return nil
	}
	if n < 0 {
		return fmt.Errorf("-down-to=%d: the target version must be 0 or more", n)
	}
	if others {
		return errors.New("-down-to cannot be combined with -down-service, -seed, -backfill-event-state or -create-databases")
	}
	return nil
}

// backfillEventState runs catalog.BackfillEventState on catalog's tables (a pool on catalogURL with search_path
// catalog: catalog's event / show / ticket_type and the outbox cmd/catalog relays), applying each snapshot to
// commerce's projection (a pool on commerceURL with search_path commerce). Both as the owner. In legacy mode the
// two URLs are the monolith's; in per-service mode (verify) each pool must be on its own database (catalog,
// commerce: platform.VerifyDatabase), so swapped owner DSNs are refused before any write.
func backfillEventState(ctx context.Context, catalogURL, commerceURL string, verify bool) (int, error) {
	pool := func(url, sp string) (*pgxpool.Pool, error) {
		cfg, err := pgxpool.ParseConfig(url)
		if err != nil {
			return nil, err
		}
		cfg.ConnConfig.RuntimeParams["search_path"] = sp
		p, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil || !verify {
			return p, err
		}
		if err := platform.VerifyDatabase(ctx, p, sp, false); err != nil {
			p.Close()
			return nil, err
		}
		return p, nil
	}
	cpool, err := pool(catalogURL, "catalog")
	if err != nil {
		return 0, err
	}
	defer cpool.Close()
	mpool, err := pool(commerceURL, "commerce")
	if err != nil {
		return 0, err
	}
	defer mpool.Close()
	return catalog.BackfillEventState(ctx, cpool, 0, func(ctx context.Context, st *eventsv1.EventState) error {
		_, err := saleproj.ApplyEventState(ctx, mpool, st)
		return err
	}, slog.Default())
}

// seedAllowed: the dev seed only runs with APP_ENV=development or test (never with NODE_ENV=production).
func seedAllowed(env map[string]string) error {
	if strings.TrimSpace(env["NODE_ENV"]) == "production" {
		return errors.New("-seed is refused when NODE_ENV=production (dev seed data)")
	}
	switch app := strings.TrimSpace(env["APP_ENV"]); app {
	case "development", "test":
		return nil
	default:
		return fmt.Errorf("-seed needs APP_ENV=development or test (APP_ENV=%q): dev seed data", app)
	}
}
