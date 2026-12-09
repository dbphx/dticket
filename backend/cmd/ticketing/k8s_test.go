package main

import (
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/internal/testkit/k8senv"
	"github.com/dticket/backend/internal/tickets"
)

// TestK8sOverlaysStart: every overlay gives ticketing an environment its startup accepts (loadConfig, then the
// ticket signer), with the Secret dticket-ticketing as placeholders (deploy/k8s/README.md).
func TestK8sOverlaysStart(t *testing.T) {
	s := k8senv.With(testkit.TicketSigningEnv())
	s["TICKETING_DATABASE_URL"] = "postgres://svc_ticketing:PASSWORD@10.0.0.1:6432/ticketing?search_path=ticketing"
	secrets := k8senv.Secrets{"dticket-ticketing": s}
	for _, overlay := range k8senv.Overlays(t) {
		t.Run(overlay, func(t *testing.T) {
			w := k8senv.Require(t, overlay, secrets, "ticketing")[0]
			cfg, err := loadConfig(w.Env)
			require.NoError(t, err, "overlay %s: ticketing would crash-loop at startup", overlay)
			_, err = tickets.LoadSigner(func(k string) string { return w.Env[k] }, cfg.dev, slog.New(slog.NewTextHandler(io.Discard, nil)))
			require.NoError(t, err, "overlay %s: ticketing signer", overlay)
		})
	}
}
