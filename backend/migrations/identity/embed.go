// Package identity embeds the goose migrations of schema identity (goose table identity.goose_db_version), applied by
// migrations.UpAll after the legacy chain.
package identity

import "embed"

// Schema is the PG schema these migrations own; its role is svc_identity.
const Schema = "identity"

//go:embed *.sql
var FS embed.FS
