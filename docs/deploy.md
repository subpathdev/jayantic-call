# Deployment

Three artifacts, none applied anywhere from this repo:

| Path | What |
| :--- | :--- |
| `Dockerfile` | Static binary on `scratch` plus the CA bundle, user 65532, about 11 MB. `docker build --build-arg VERSION=1.2.3 .` sets the version the service logs. |
| `charts/jayantic-call/` | Helm chart: Deployment (one replica, `Recreate`), Service (call port only), optional NetworkPolicy and PodMonitor. |
| `grafana/dashboards/jayantic-call.json` | Grafana dashboard (`dashboard.grafana.app/v1`, UID `jayantic-call`), synced by Grafana Git Sync from this repository. |

## Releases

Every push to `main` can release: `svu` reads the conventional commits since the last tag (`feat:` minor, `fix:` patch; `docs:`, `ci:`, `chore:` release nothing; `v0: true` in `.svu.yml` keeps breaking changes at minor while the version is 0.x). A new version publishes `ghcr.io/subpathdev/jayantic-call:<version>` and the chart `oci://ghcr.io/subpathdev/charts/jayantic-call`, creates the tag and the GitHub release. Make the two ghcr packages public once, after the first release.

## Image

Two ports: **8080** is the WebSocket (`/voice/v1/call`, `/v1/call`), **9090** is the admin port (`/metrics`, `/healthz`, `/readyz`). The image has no shell, so probes are HTTP probes.

## Chart

- **One replica, strategy `Recreate`.** A call lives in the memory of one pod and a resume has to reach the same pod. A rollout ends the calls with `bye` and close 1001 (`CALL_SHUTDOWN_GRACE`, kept below `terminationGracePeriodSeconds`); clients reconnect and start a new call.
- **Only the call port is in the Service.** The gateway route targets Service port 8080; the admin port is reached by the PodMonitor and the probes directly, so a route can never expose `/metrics`.
- **Keys come from Secrets that already exist** (`backendKey.existingSecret`, `devKey.existingSecret`), mounted read-only as files. The chart never holds a key. Without `backendKey` and `tools.shopping.key` the service sends each caller's own login token. Leave `devKey` empty in production: it switches on the development validator.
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

## Dashboard and Grafana Git Sync

The dashboard is a `dashboard.grafana.app/v1` resource in `grafana/dashboards/`, the same format as the dashboards of the cluster repo. Grafana picks it up through Git Sync **from this repository**; nothing is copied to another repo.

Git Sync is set up in Grafana (not in Kubernetes), as a *repository* resource. The cluster repo registers it in Git (`clusters/smart-home/monitoring/grafana-git-sync/`: a JSON spec and a Job that PUTs it to Grafana's provisioning API), next to the existing `smart-home` repository:

| Setting | Value |
| :--- | :--- |
| `type` / `github.url` / `github.branch` / `github.path` | `github` / `https://github.com/subpathdev/jayantic-call` / `main` / `grafana/dashboards` |
| `sync.target` | `folder`: the dashboards land in their own Grafana folder named after the repository title. (Only one repository may use the whole instance as target; with `folder` several repositories coexist.) |
| `sync.intervalSeconds` | 60 (polling) |
| `workflows` | `["branch"]`: saving in the Grafana UI opens a pull request; merged changes flow back |
| `webhook.disabled` | `true` when Grafana is LAN-only (GitHub could not deliver it) |
| Token | A GitHub token is needed even though the repository is public: fine-grained, only this repository, Contents and Pull requests read/write (read-only if the UI should never open PRs). Stored in a Secret in Grafana's namespace and sent in the registration call (`secure.token.create`). No webhook permission. |
| Limit | Grafana allows 10 repositories by default (`[provisioning] max_repositories`), 0 means unlimited. |

By hand in the Grafana UI instead: *Administration → General → Provisioning → Connect to repository*: choose GitHub, paste the token, repository `subpathdev/jayantic-call`, branch `main`, path `grafana/dashboards`, sync target *folder*, workflow *branch*, save. The Git route is preferred: the cluster repo's audit job reports every dashboard that is not managed by a Git Sync repository, so the cluster repo has to know both repositories.

The queries are checked in CI (`scripts/dashboard-rules.py` + `promtool check rules`). A dashboard UID that already exists in Grafana as an unmanaged dashboard is skipped by Git Sync; there is none for `jayantic-call`.
