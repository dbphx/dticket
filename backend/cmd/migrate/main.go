// Command migrate applies the embedded goose migrations to DATABASE_URL; with -seed it then loads the
// idempotent dev seed data, only with APP_ENV=development or test.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/dticket/backend/migrations"
)

func main() {
	seed := flag.Bool("seed", false, "dev: also load migrations/seed/dev.sql (idempotent)")
	flag.Parse()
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
	if err := migrations.Up(context.Background(), url); err != nil {
		fmt.Fprintln(os.Stderr, "migrate:", err)
		os.Exit(1)
	}
	fmt.Println("migrations applied")
	if *seed {
		if err := migrations.Seed(context.Background(), url); err != nil {
			fmt.Fprintln(os.Stderr, "migrate:", err)
			os.Exit(1)
		}
		fmt.Println("seed applied")
	}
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
