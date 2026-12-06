package main

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/testkit/k8senv"
)

// TestK8sOverlaysStart: every overlay gives catalog an environment its startup validation (api.LoadCatalogConfig)
// accepts, with the Secret dticket-catalog as placeholders (deploy/k8s/README.md).
func TestK8sOverlaysStart(t *testing.T) {
	secrets := k8senv.Secrets{"dticket-catalog": k8senv.With(map[string]string{
		"CATALOG_DATABASE_URL":           "postgres://svc_catalog:PASSWORD@10.0.0.1:6432/dticket?search_path=catalog",
		"CATALOG_SALE_LOCK_DATABASE_URL": "postgres://svc_catalog:PASSWORD@10.0.0.1:5432/dticket?search_path=catalog",
		"S3_ACCESS_KEY":                  "placeholder-access-key",
		"S3_SECRET_KEY":                  "placeholder-secret-key",
	})}
	for _, overlay := range k8senv.Overlays(t) {
		t.Run(overlay, func(t *testing.T) {
			w := k8senv.Require(t, overlay, secrets, "catalog")[0]
			_, err := api.LoadCatalogConfig(w.Env)
			require.NoError(t, err, "overlay %s: catalog would crash-loop at startup", overlay)
		})
	}
}
