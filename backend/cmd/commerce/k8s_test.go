package main

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/commerce/app"
	"github.com/dticket/backend/internal/testkit/k8senv"
)

// TestK8sOverlaysStart: every overlay gives commerce an environment its startup validation (app.LoadConfig)
// accepts, with the Secret dticket-commerce as placeholders (deploy/k8s/README.md: VNPay as the gateway).
func TestK8sOverlaysStart(t *testing.T) {
	secrets := k8senv.Secrets{"dticket-commerce": k8senv.With(map[string]string{
		"COMMERCE_DATABASE_URL": "postgres://svc_commerce:PASSWORD@10.0.0.1:6432/commerce?search_path=commerce",
		"REDIS_URL":             "rediss://:AUTH@10.0.0.2:6378",
		"TURNSTILE_SECRET":      "placeholder-turnstile-secret",
		"PAYMENT_METHODS":       "VNPAY",
		"VNPAY_TMN_CODE":        "PLACEHOLD",
		"VNPAY_HASH_SECRET":     "placeholder-hash-secret",
		"VNPAY_PAY_URL":         "https://pay.vnpay.example.invalid/paymentv2/vpcpay.html",
		"VNPAY_API_URL":         "https://api.vnpay.example.invalid/merchant_webapi/api/transaction",
	})}
	for _, overlay := range k8senv.Overlays(t) {
		t.Run(overlay, func(t *testing.T) {
			w := k8senv.Require(t, overlay, secrets, "commerce")[0]
			_, err := app.LoadConfig(w.Env)
			require.NoError(t, err, "overlay %s: commerce would crash-loop at startup", overlay)
		})
	}
}
