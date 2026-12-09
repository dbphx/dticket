package main

import (
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/testkit/k8senv"
)

// TestK8sOverlaysStart: every overlay gives identity an environment its startup accepts (loadConfig, then the
// signer from IDENTITY_PRIVATE_JWK), with the Secret dticket-identity as placeholders (deploy/k8s/README.md). Production
// overlays still fail on the missing OTP provider (asserted below, so the gap stays visible).
func TestK8sOverlaysStart(t *testing.T) {
	secrets := k8senv.Secrets{"dticket-identity": k8senv.With(map[string]string{
		"IDENTITY_DATABASE_URL": "postgres://svc_identity:PASSWORD@10.0.0.1:6432/identity?search_path=identity",
		"REDIS_URL":             "rediss://:AUTH@10.0.0.2:6378",
		"IDENTITY_PRIVATE_JWK":  k8senv.Ed25519JWK(),
		"OTP_PEPPER":            "placeholder-otp-pepper",
	})}
	for _, overlay := range k8senv.Overlays(t) {
		t.Run(overlay, func(t *testing.T) {
			w := k8senv.Require(t, overlay, secrets, "identity")[0]
			cfg, err := loadConfig(w.Env)
			if platform.IsProduction(w.Env) {
				// Known gap (deploy/k8s/README.md "Not complete for a production launch"): no OTP provider exists, so
				// identity refuses production at its last own check. When a provider lands this assertion fails:
				// set its OTP_MODE in base/identity/configmap.yaml and drop this branch.
				require.ErrorContains(t, err, "OTP_MODE=log prints OTP codes", "overlay %s: identity", overlay)
				return
			}
			require.NoError(t, err, "overlay %s: identity would crash-loop at startup", overlay)
			_, err = NewSigner(cfg.Config, slog.New(slog.NewTextHandler(io.Discard, nil)))
			require.NoError(t, err, "overlay %s: identity signer", overlay)
		})
	}
}
