// Package identity embeds the goose chain of database identity (schema identity, goose table identity.goose_db_version):
// 00001_baseline.sql, generated from the legacy chains (migrations/legacy), then forward migrations. Applied by
// migrations.UpService.
package identity

import "embed"

// Schema is the PG schema (and database) these migrations own; its role is svc_identity.
const Schema = "identity"

//go:embed *.sql
var FS embed.FS
