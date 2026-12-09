package main

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/testkit/k8senv"
)

// TestK8sOverlaysStart: every overlay gives notification an environment its startup validation (loadConfig)
// accepts, with the Secret dticket-notification as placeholders (deploy/k8s/README.md).
func TestK8sOverlaysStart(t *testing.T) {
	secrets := k8senv.Secrets{"dticket-notification": k8senv.With(map[string]string{
		"NOTIFICATION_DATABASE_URL": "postgres://svc_notification:PASSWORD@10.0.0.1:6432/notification?search_path=notification",
		"SMTP_HOST":                 "smtp.example.invalid",
		"SMTP_USER":                 "placeholder-smtp-user",
		"SMTP_PASSWORD":             "placeholder-smtp-password",
		"SMTP_FROM":                 "DTicket <no-reply@example.invalid>",
	})}
	for _, overlay := range k8senv.Overlays(t) {
		t.Run(overlay, func(t *testing.T) {
			w := k8senv.Require(t, overlay, secrets, "notification")[0]
			_, err := loadConfig(w.Env)
			require.NoError(t, err, "overlay %s: notification would crash-loop at startup", overlay)
		})
	}
}
