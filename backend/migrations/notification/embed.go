// Package notification embeds the goose migrations of schema notification (goose table notification.goose_db_version), applied by
// migrations.UpAll after the legacy chain.
package notification

import "embed"

// Schema is the PG schema these migrations own; its role is svc_notification.
const Schema = "notification"

//go:embed *.sql
var FS embed.FS
