// Command migrate applies the embedded goose migrations to DATABASE_URL; with -seed it then loads the
// idempotent dev seed data (never use against production).
package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"github.com/dticket/backend/migrations"
)

func main() {
	seed := flag.Bool("seed", false, "dev: also load migrations/seed/dev.sql (idempotent)")
	flag.Parse()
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
