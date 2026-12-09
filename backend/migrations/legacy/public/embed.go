// Package public embeds the legacy goose chain (schema public, table public.goose_db_version), applied by
// legacy.Up before the service schemas' chains.
package public

import "embed"

//go:embed *.sql
var FS embed.FS
