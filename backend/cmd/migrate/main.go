// Command migrate applies the embedded goose migrations to DATABASE_URL: the legacy chain (public), then the
// service schemas' chains (-service=all, the default, or one schema). With -seed it then loads the
// idempotent dev seed data, only with APP_ENV=development or test; with SVC_DB_PASSWORD also set, the seed
// gives the svc_* roles LOGIN with that password (seed/roles-dev.sql).
//
// -backfill-event-state (after the migrations and the seed) writes the current catalog.event.state snapshot of
// every event to the outbox (no version bump; the relay publishes them to the compacted topic) and applies
// each one to commerce's sale projection at once (plan services-split Task 9). Idempotent: run it on deploy.
//
// -down-service=<schema> rolls that schema's chain back to version 0 and exits (nothing is applied). Rolling
// the legacy chain below 00018 needs it first for every schema with a migration past 00001_init: 00018's
// Down refuses otherwise, and it also refuses while any service-schema table has a row (it never drops data).
//
// -down-to=N rolls one chain back to version N, newest first, printing each step, and exits: the legacy chain
// without -service (or -service=public), one service chain with -service=<schema>. It refuses N above the
// chain's current version. The order across chains is the operator's (docs/system/operations.md, "Rollback
// schema"): roll a service chain back before the legacy migration its tables depend on.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/catalog"
	"github.com/dticket/backend/internal/orders/saleproj"
	"github.com/dticket/backend/migrations"
)

func main() {
	seed := flag.Bool("seed", false, "dev: also load migrations/seed/dev.sql (idempotent)")
	service := flag.String("service", "all", "all, or one service schema (identity, catalog, commerce, waitingroom, ticketing, notification): legacy chain first, then that schema")
	downService := flag.String("down-service", "", "roll one service schema's chain back to 0 and exit")
	backfill := flag.Bool("backfill-event-state", false, "then write every event's catalog.event.state snapshot and apply it to commerce's sale projection")
	downTo := flag.Int64("down-to", 0, "roll one chain back to this version and exit: the legacy chain (no -service), or -service=<schema>")
	flag.Parse()
	serviceSet, downToSet := false, false
	flag.Visit(func(f *flag.Flag) {
		serviceSet = serviceSet || f.Name == "service"
		downToSet = downToSet || f.Name == "down-to"
	})
	if err := checkDownTo(downToSet, *downTo, *downService != "" || *seed || *backfill); err != nil {
		fmt.Fprintln(os.Stderr, "migrate:", err)
		os.Exit(2)
	}
	if *seed {
		// refuse before touching the database at all
		if err := seedAllowed(map[string]string{"APP_ENV": os.Getenv("APP_ENV"), "NODE_ENV": os.Getenv("NODE_ENV")}); err != nil {
			fmt.Fprintln(os.Stderr, "migrate:", err)
			os.Exit(1)
		}
	}
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		url = "postgres://dticket:dticket@localhost:5432/dticket"
	}
	if downToSet {
		schema := ""
		if serviceSet && *service != "all" {
			schema = *service
		} else if serviceSet {
			fmt.Fprintln(os.Stderr, "migrate: -down-to takes no -service (legacy chain) or -service=<one schema>, not all")
			os.Exit(2)
		}
		if err := migrations.RetryLockTimeout(context.Background(), nil, func(f string, a ...any) { fmt.Fprintf(os.Stderr, f+"\n", a...) },
			func() error {
				return migrations.DownTo(context.Background(), url, schema, *downTo, func(line string) { fmt.Println(line) })
			}); err != nil {
			fmt.Fprintln(os.Stderr, "migrate:", err)
			os.Exit(1)
		}
		return
	}
	if *downService != "" {
		if err := migrations.RetryLockTimeout(context.Background(), nil, func(f string, a ...any) { fmt.Fprintf(os.Stderr, f+"\n", a...) },
			func() error { return migrations.DownService(context.Background(), url, *downService) }); err != nil {
			fmt.Fprintln(os.Stderr, "migrate:", err)
			os.Exit(1)
		}
		fmt.Printf("schema %s rolled back to 0\n", *downService)
		return
	}
	// a step that times out on a hot table's lock (lock_timeout) is retried: the run is idempotent
	if err := migrations.RetryLockTimeout(context.Background(), nil, func(f string, a ...any) { fmt.Fprintf(os.Stderr, f+"\n", a...) },
		func() error { return migrations.UpAll(context.Background(), url, *service) }); err != nil {
		fmt.Fprintln(os.Stderr, "migrate:", err)
		os.Exit(1)
	}
	fmt.Printf("migrations applied (service=%s)\n", *service)
	if *seed {
		if err := migrations.Seed(context.Background(), url); err != nil {
			fmt.Fprintln(os.Stderr, "migrate:", err)
			os.Exit(1)
		}
		fmt.Println("seed applied")
		if pw := os.Getenv("SVC_DB_PASSWORD"); pw != "" {
			if err := migrations.SeedRoles(context.Background(), url, pw); err != nil {
				fmt.Fprintln(os.Stderr, "migrate:", err)
				os.Exit(1)
			}
			fmt.Println("service roles: LOGIN (password from SVC_DB_PASSWORD)")
		} else {
			fmt.Println("service roles: NOLOGIN (SVC_DB_PASSWORD not set)")
		}
	}
	if *backfill {
		n, err := backfillEventState(context.Background(), url)
		if err != nil {
			fmt.Fprintln(os.Stderr, "migrate: event state backfill:", err)
			os.Exit(1)
		}
		fmt.Printf("event state backfill: %d events\n", n)
	}
}

// checkDownTo validates -down-to: given explicitly it must be ≥ 0 (a negative value would otherwise fall through to
// the Up path and apply migrations, the opposite of what was asked) and alone (no -down-service, -seed or
// -backfill-event-state).
func checkDownTo(set bool, n int64, others bool) error {
	if !set {
		return nil
	}
	if n < 0 {
		return fmt.Errorf("-down-to=%d: the target version must be 0 or more", n)
	}
	if others {
		return errors.New("-down-to cannot be combined with -down-service, -seed or -backfill-event-state")
	}
	return nil
}

// backfillEventState runs catalog.BackfillEventState on catalog's tables (search_path catalog: catalog's event /
// show / ticket_type and the outbox cmd/catalog relays), applying each snapshot to commerce's projection (a
// second pool with search_path commerce). Both as the owner (the migration DSN).
func backfillEventState(ctx context.Context, url string) (int, error) {
	pool := func(sp string) (*pgxpool.Pool, error) {
		cfg, err := pgxpool.ParseConfig(url)
		if err != nil {
			return nil, err
		}
		cfg.ConnConfig.RuntimeParams["search_path"] = sp
		return pgxpool.NewWithConfig(ctx, cfg)
	}
	cpool, err := pool("catalog")
	if err != nil {
		return 0, err
	}
	defer cpool.Close()
	mpool, err := pool("commerce")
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
