// Command migrate applies the embedded goose migrations to DATABASE_URL.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/dticket/backend/migrations"
)

func main() {
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		url = "postgres://dticket:dticket@localhost:5432/dticket"
	}
	if err := migrations.Up(context.Background(), url); err != nil {
		fmt.Fprintln(os.Stderr, "migrate:", err)
		os.Exit(1)
	}
	fmt.Println("migrations applied")
}
