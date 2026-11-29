// Package catalog embeds the goose migrations of schema catalog (goose table catalog.goose_db_version), applied by
// migrations.UpAll after the legacy chain.
package catalog

import "embed"

// Schema is the PG schema these migrations own; its role is svc_catalog.
const Schema = "catalog"

//go:embed *.sql
var FS embed.FS
