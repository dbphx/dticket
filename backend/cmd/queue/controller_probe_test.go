package main

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The controller serves no traffic; its WR_CONTROLLER_METRICS_PORT listener is what the k8s probes (deploy/k8s)
// and Prometheus reach: /healthz, /readyz and /metrics all answer 200.
func TestControllerMetricsServesProbes(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	serveControllerMetrics(ctx, map[string]string{"WR_CONTROLLER_METRICS_PORT": strconv.Itoa(port)}, slog.New(slog.DiscardHandler))
	for _, path := range []string{"/healthz", "/readyz", "/metrics"} {
		require.Eventually(t, func() bool {
			r, err := http.Get("http://127.0.0.1:" + strconv.Itoa(port) + path)
			if err != nil {
				return false
			}
			_, _ = io.Copy(io.Discard, r.Body)
			_ = r.Body.Close()
			return r.StatusCode == http.StatusOK
		}, 3*time.Second, 50*time.Millisecond, path)
	}
}
