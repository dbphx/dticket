// Command identity is the identity service's binary (plan services-split). Until Task 8 extracts the service,
// identity runs inside cmd/api and this binary only carries its operator tasks:
//
//	identity -backfill-customer-state   one identity.customer.state outbox row per customer (batches of
//	                                    1000), so that the compacted topic and commerce's customer_proj know
//	                                    every customer that existed before the state events
//
// Configuration: DATABASE_URL (the database that holds identity's customer table and the outbox the relay
// publishes; today the monolith's). With -envfile (dev only) the repo's .env.example, .env and .env.local are
// loaded first (process env wins).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/dticket/backend/internal/identity"
	"github.com/dticket/backend/internal/platform"
)

func main() {
	envfile := flag.Bool("envfile", false, "dev: load <root>/.env.example, .env, .env.local (process env wins)")
	root := flag.String("root", "", "repo root for -envfile (default: nearest ancestor of the cwd with .env.example)")
	backfill := flag.Bool("backfill-customer-state", false, "write one identity.customer.state outbox row per customer, then exit")
	batch := flag.Int("batch", identity.BackfillBatch, "customers per backfill transaction")
	flag.Parse()
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if *envfile {
		if err := loadEnvFiles(*root); err != nil {
			fmt.Fprintln(os.Stderr, "[identity] env files:", err)
			os.Exit(1)
		}
	}
	if !*backfill {
		fmt.Fprintln(os.Stderr, "identity: the service runs inside cmd/api until its extraction; available: -backfill-customer-state")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	n, err := runBackfill(ctx, os.Getenv("DATABASE_URL"), *batch, log)
	if err != nil {
		log.Error("customer state backfill failed", "written", n, "err", err.Error())
		os.Exit(1)
	}
	log.Info("customer state backfill done", "written", n)
}

func runBackfill(ctx context.Context, url string, batch int, log *slog.Logger) (int, error) {
	if url == "" {
		return 0, errors.New("DATABASE_URL is required")
	}
	pool, err := platform.NewPGPool(ctx, url, 2, 0)
	if err != nil {
		return 0, fmt.Errorf("postgres: %w", err)
	}
	defer pool.Close()
	return identity.BackfillState(ctx, pool, batch, log)
}

func loadEnvFiles(root string) error {
	if root == "" {
		dir, err := os.Getwd()
		if err != nil {
			return err
		}
		for {
			if _, err := os.Stat(filepath.Join(dir, ".env.example")); err == nil {
				root = dir
				break
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				return errors.New("no .env.example in the working directory or its ancestors; pass -root")
			}
			dir = parent
		}
	}
	return platform.LoadEnvFiles(filepath.Join(root, ".env.local"), filepath.Join(root, ".env"), filepath.Join(root, ".env.example"))
}
