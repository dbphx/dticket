// Package tcdump runs pg_dump inside a testcontainers postgres container (tests only: it imports testcontainers,
// which cmd/migrate must not link, so it is apart from package schemadump).
package tcdump

import (
	"context"
	"fmt"
	"io"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/exec"

	"github.com/dticket/backend/migrations/schemadump"
)

// User is the role Dump connects as inside the container (the testkit owner).
const User = "dticket"

// Dump runs `pg_dump --schema-only --no-owner -n <schema> -U dticket -d <db>` inside c and returns its
// Normalize'd output.
func Dump(ctx context.Context, c testcontainers.Container, db, schema string) (string, error) {
	out, err := DumpRaw(ctx, c, db, schema)
	if err != nil {
		return "", err
	}
	return schemadump.Normalize(out), nil
}

// DumpRaw is Dump without Normalize: pg_dump's plain output, TOC comments included (Baseline's input).
func DumpRaw(ctx context.Context, c testcontainers.Container, db, schema string) (string, error) {
	code, r, err := c.Exec(ctx, []string{
		"pg_dump", "--schema-only", "--no-owner", "-n", schema, "-U", User, "-d", db,
	}, exec.Multiplexed())
	if err != nil {
		return "", fmt.Errorf("pg_dump %s/%s: %w", db, schema, err)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		return "", fmt.Errorf("pg_dump %s/%s: read: %w", db, schema, err)
	}
	if code != 0 {
		return "", fmt.Errorf("pg_dump %s/%s: exit %d: %s", db, schema, code, out)
	}
	return string(out), nil
}
