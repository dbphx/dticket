// Package commerce embeds the goose chain of database commerce (schema commerce, goose table commerce.goose_db_version):
// 00001_baseline.sql, generated from the legacy chains (migrations/legacy), then forward migrations. Applied by
// migrations.UpService.
package commerce

import "embed"

// Schema is the PG schema (and database) these migrations own; its role is svc_commerce.
const Schema = "commerce"

//go:embed *.sql
var FS embed.FS
