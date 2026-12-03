# metrics-server (dev-hpa only)

OrbStack's k3s ships without metrics-server, so every HPA would show `<unknown>`. `components.yaml` is the upstream
release manifest, vendored unchanged except for two lines:

- Source: https://github.com/kubernetes-sigs/metrics-server/releases/download/v0.8.0/components.yaml
- Image pinned by tag and digest: `registry.k8s.io/metrics-server/metrics-server:v0.8.0@sha256:89258156d0e9af60403eafd44da9676fd66f600c7934d468ccc17e42b199aee2`
- Added `--kubelet-insecure-tls`: the k3s kubelet's serving certificate is self-signed (dev cluster only).

`tools/dev/autoscale/up.sh` applies it only when the Metrics API (`v1beta1.metrics.k8s.io`) is missing; `down.sh`
leaves it in place (cluster add-on, not a dticket object). GKE (prod-gcp) has its own metrics-server: never apply this there.
