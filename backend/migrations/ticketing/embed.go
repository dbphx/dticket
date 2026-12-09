// Package ticketing embeds the goose chain of database ticketing (schema ticketing, goose table ticketing.goose_db_version):
// 00001_baseline.sql, generated from the legacy chains (migrations/legacy), then forward migrations. Applied by
// migrations.UpService.
package ticketing

import "embed"

// Schema is the PG schema (and database) these migrations own; its role is svc_ticketing.
const Schema = "ticketing"

//go:embed *.sql
var FS embed.FS
