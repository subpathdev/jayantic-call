# Deployment

Three artifacts, none applied anywhere from this repo:

| Path | What |
| :--- | :--- |
| `Dockerfile` | Static binary on `scratch` plus the CA bundle, user 65532, about 11 MB. `docker build --build-arg VERSION=1.2.3 .` sets the version the service logs. |
| `charts/jayantic-call/` | Helm chart: Deployment (one replica, `Recreate`), Service (call port only), optional NetworkPolicy and PodMonitor. |
| `grafana/jayantic-call.json` | Grafana dashboard (`dashboard.grafana.app/v1`, UID `jayantic-call`). |

## Image

Two ports: **8080** is the WebSocket (`/voice/v1/call`, `/v1/call`), **9090** is the admin port (`/metrics`, `/healthz`, `/readyz`). The image has no shell, so probes are HTTP probes.

## Chart

- **One replica, strategy `Recreate`.** A call lives in the memory of one pod and a resume has to reach the same pod. A rollout ends the calls with `bye` and close 1001 (`CALL_SHUTDOWN_GRACE`, kept below `terminationGracePeriodSeconds`); clients reconnect and start a new call.
- **Only the call port is in the Service.** The gateway route targets Service port 8080; the admin port is reached by the PodMonitor and the probes directly, so a route can never expose `/metrics`.
- **Keys come from Secrets that already exist** (`backendKey.existingSecret`, `devKey.existingSecret`), mounted read-only as files. The chart never holds a key. Leave `devKey` empty in production: it switches on the development validator.
- **NetworkPolicy** (off by default): ingress to the call port from `networkPolicy.from` (the gateway's proxy), to the admin port from `metricsFrom` (Prometheus); egress to DNS, the backends (`backend.to/ports`) and Pocket ID (`idp.to/ports`, 443). Settings the chart has no field for go in `env` as `CALL_*` variables.
- `helm lint` and `helm template` with `ci-values.yaml` pass (run with `docker.io/alpine/helm`).

An example `HelmRelease` for the cluster repo (not applied from here; the OCI chart exists only once CI publishes it):

```yaml
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: jayantic-call
spec:
  interval: 1h
  releaseName: jayantic-call
  chartRef: {kind: OCIRepository, name: jayantic-call}
  values:
    config:
      backendURL: https://ollama.home.subpath.de
      allowSubjects: "<pocket-id-subject-of-jan>"
    backendKey: {existingSecret: jayantic-call-backend-key}
    networkPolicy:
      enabled: true
      from:   # the home Gateway's proxy
        - namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: home-gateway}}
          podSelector: {matchLabels: {gateway.networking.k8s.io/gateway-name: home}}
      metricsFrom:
        - namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: monitoring}}
          podSelector: {matchLabels: {app.kubernetes.io/name: prometheus}}
      backend: {to: [{ipBlock: {cidr: <ollama-host>/32}}], ports: [{port: 443, protocol: TCP}]}
      idp:     {to: [{ipBlock: {cidr: <id.subpath.de>/32}}]}
    podMonitor: {enabled: true, labels: {release: kube-prometheus-stack}}
```

The gateway route (a WebSocket route to Service port 8080 with the Pocket ID JWT policy) belongs to the cluster repo; see `docs/protocol.md` for what the gateway has to let through (subprotocol `jayantic.call.v1`, no idle timeout shorter than a call).

## Dashboard

The file is a Git-synced resource like the ones in the cluster repo's `grafana/dashboards/`: copy it there (the cluster repo's rules say every dashboard lives in Git and uses only provisioned datasources; this one uses the datasource UID `prometheus`). The `job` variable picks the scrape job; it filters only the process panels. All 30 queries pass `promtool check rules`. It has not been loaded into a Grafana yet.
