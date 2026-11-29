// Package ticketing embeds the goose migrations of schema ticketing (goose table ticketing.goose_db_version), applied by
// migrations.UpAll after the legacy chain.
package ticketing

import "embed"

// Schema is the PG schema these migrations own; its role is svc_ticketing.
const Schema = "ticketing"

//go:embed *.sql
var FS embed.FS
