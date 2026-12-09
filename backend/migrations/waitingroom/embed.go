// Package waitingroom embeds the goose chain of database waitingroom (schema waitingroom, goose table waitingroom.goose_db_version):
// 00001_baseline.sql, generated from the legacy chains (migrations/legacy), then forward migrations. Applied by
// migrations.UpService.
package waitingroom

import "embed"

// Schema is the PG schema (and database) these migrations own; its role is svc_waitingroom.
const Schema = "waitingroom"

//go:embed *.sql
var FS embed.FS
