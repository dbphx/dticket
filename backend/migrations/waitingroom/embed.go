// Package waitingroom embeds the goose migrations of schema waitingroom (goose table waitingroom.goose_db_version), applied by
// migrations.UpAll after the legacy chain.
package waitingroom

import "embed"

// Schema is the PG schema these migrations own; its role is svc_waitingroom.
const Schema = "waitingroom"

//go:embed *.sql
var FS embed.FS
