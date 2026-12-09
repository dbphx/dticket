// Package notification embeds the goose chain of database notification (schema notification, goose table notification.goose_db_version):
// 00001_baseline.sql, generated from the legacy chains (migrations/legacy), then forward migrations. Applied by
// migrations.UpService.
package notification

import "embed"

// Schema is the PG schema (and database) these migrations own; its role is svc_notification.
const Schema = "notification"

//go:embed *.sql
var FS embed.FS
