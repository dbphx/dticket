package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/testkit/k8senv"
	"github.com/dticket/backend/internal/wr/config"
)

// queueSecret is the placeholder Secret dticket-queue-http / dticket-queue-controller (deploy/k8s/README.md).
func queueSecret(t *testing.T) map[string]string {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	adm, err := json.Marshal([]map[string]any{{"kid": "a1", "privateJwk": map[string]string{"kty": "OKP", "crv": "Ed25519",
		"x": base64.RawURLEncoding.EncodeToString(pub), "d": base64.RawURLEncoding.EncodeToString(priv.Seed())}}})
	require.NoError(t, err)
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	tk, err := json.Marshal(map[string]string{"t1": base64.StdEncoding.EncodeToString(b)})
	require.NoError(t, err)
	return k8senv.With(map[string]string{
		"WAITINGROOM_DATABASE_URL": "postgres://svc_waitingroom:PASSWORD@10.0.0.1:6432/waitingroom?search_path=waitingroom",
		"REDIS_URL":                "rediss://:AUTH@10.0.0.2:6378",
		"INTERNAL_TOKEN":           "placeholder-internal-token-0123456789",
		"WR_TICKET_KEYS":           string(tk), "WR_TICKET_ACTIVE_KID": "t1",
		"WR_ADMISSION_KEYS": string(adm), "WR_ADMISSION_ACTIVE_KID": "a1",
		"TURNSTILE_SECRET": "placeholder-turnstile-secret",
	})
}

// TestK8sOverlaysStart: every overlay gives queue-http and queue-controller an environment their startup
// validation (config.Load: adapters, keys, production checks) accepts, with the platform's Secrets as placeholders.
func TestK8sOverlaysStart(t *testing.T) {
	s := queueSecret(t)
	secrets := k8senv.Secrets{"dticket-queue-http": s, "dticket-queue-controller": s}
	for _, overlay := range k8senv.Overlays(t) {
		t.Run(overlay, func(t *testing.T) {
			for _, w := range k8senv.Require(t, overlay, secrets, "queue-http", "queue-controller") {
				_, err := config.Load(w.Env)
				require.NoError(t, err, "overlay %s Deployment %s would crash-loop at startup", overlay, w.Deployment)
			}
		})
	}
}
