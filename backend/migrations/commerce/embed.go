// Package commerce embeds the goose migrations of schema commerce (goose table commerce.goose_db_version), applied by
// migrations.UpAll after the legacy chain.
package commerce

import "embed"

// Schema is the PG schema these migrations own; its role is svc_commerce.
const Schema = "commerce"

//go:embed *.sql
var FS embed.FS
