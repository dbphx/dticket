// Package catalog embeds the goose chain of database catalog (schema catalog, goose table catalog.goose_db_version):
// 00001_baseline.sql, generated from the legacy chains (migrations/legacy), then forward migrations. Applied by
// migrations.UpService.
package catalog

import "embed"

// Schema is the PG schema (and database) these migrations own; its role is svc_catalog.
const Schema = "catalog"

//go:embed *.sql
var FS embed.FS
