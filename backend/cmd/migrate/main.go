// Command migrate applies the embedded goose migrations to DATABASE_URL; with -seed it then loads the
// idempotent dev seed data (never use against production).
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

// seedAllowed refuses the dev seed when APP_ENV or NODE_ENV is production.
func seedAllowed(env map[string]string) error {
	for _, k := range []string{"APP_ENV", "NODE_ENV"} {
		if strings.TrimSpace(env[k]) == "production" {
			return errors.New("-seed is refused when " + k + "=production (dev seed data)")
		}
	}
	return nil
}
