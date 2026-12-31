# OpenEverest Plugin Hub

The Hub plugin for [OpenEverest](https://github.com/openeverest/openeverest). It surfaces every plugin, provider and integration published in the [official catalog](https://github.com/openeverest/hub) and shows which ones are currently installed on your cluster.

- **Sidebar entry + dedicated route** registered as an OpenEverest generic plugin.
- **Provider catalog link.** The Plugin CR declares a `providerCatalog` extension point (label "Plugin Hub", path `/providers`), so OpenEverest can link to the hub's provider list, for example from the Databases page when no provider is installed, without loading the hub's bundle or naming the hub.
- **Searchable, filterable table** of all catalog entries (plugins, providers and integrations) with install status, default-channel version, categories, and a per-entry detail drawer.
- **Deep-linkable URLs** under `/plugins/plugin-hub/`:

  | Path | Shows |
  | --- | --- |
  | `/` | All extensions |
  | `/plugins` · `/providers` · `/integrations` | Only plugins · only providers · only integrations |
  | `/plugins/<name>` · `/providers/<name>` · `/integrations/<name>` | That list with the entry's detail drawer open |

  An unknown entry name opens a "not found" drawer over the list; any other unknown path shows an in-plugin "Page not found" view.
- **Integrations** connect OpenEverest to an external system (today: monitoring). Their drawer shows the area, the MonitoringClass names the chart installs, how it runs (rendered by the provider or via its own controller), what providers must expose, and the external system's prerequisites.
- **Backend-side join**: a single `/api/summary` call merges the hub catalog with the providers and plugins installed in the cluster, which core lists (`GET /v1/clusters/{cluster}/providers` and `GET /v1/clusters/{cluster}/plugins`), so the UI does one round-trip.
- **Stale-tolerant**: the upstream catalog is cached in-memory; if GitHub becomes unreachable the last successful response is served with an `X-Hub-Stale: true` header. A failed fetch is remembered for a minute, so an install without internet access waits on upstream at most once a minute rather than on every request.
- **Install from the UI.** OpenEverest admins get one-click install, upgrade and uninstall (on by default; operators can opt out) — see [One-click install, upgrade & uninstall](#one-click-install-upgrade--uninstall). Every catalog entry also shows a copy-pasteable `helm install …` / `helm upgrade …` command.
- **Compatibility-aware.** Each release is checked against the OpenEverest running in the cluster, and the hub offers the newest release that works with it rather than the newest release — see [Compatibility](#compatibility).
- **Guided solutions.** Product-level recipes compose ordinary provider/plugin/integration releases without an umbrella chart. Administrators can choose a discovered prerequisite: ready `Instance` objects, or existing `BackupStorage` objects (whose API has no separate readiness condition); each Helm action remains individually retryable.

Built from the [`openeverest/generic-plugin-template`](https://github.com/openeverest/generic-plugin-template) and following the [Generic Plugins spec (003)](https://github.com/openeverest/specs/blob/main/specs/003-generic-plugins.md).

## Install

```bash
helm install plugin-hub oci://ghcr.io/openeverest/charts/plugin-hub \
  -n openeverest-system
```

Install it into the namespace OpenEverest runs in (`openeverest-system` by default; `everest-system` for installs migrated from v1), or [tell it where OpenEverest is](#finding-openeverest). The OpenEverest chart bundles plugin-hub, so most clusters already run it.

Open the OpenEverest UI — **Plugin Hub** appears in the sidebar.

### Prerequisites

- An OpenEverest v2+ cluster with the `Plugin` CRD installed.
- Helm 3.
- `kubectl` configured to access the cluster.

### Verify

```bash
kubectl get plugins
kubectl get pods -n openeverest-system -l app.kubernetes.io/name=plugin-hub
```

## Configuration

Edit `charts/plugin-hub/values.yaml` (or pass `--set` flags):

| Key | Description | Default |
|---|---|---|
| `image.repository` | Container image | `ghcr.io/openeverest/plugin-hub` |
| `image.tag` | Image tag | chart `appVersion` |
| `replicaCount` | Replicas | `1` |
| `service.port` | Service port | `8080` |
| `plugin.displayName` | Display name in the UI | `Plugin Hub` |
| `plugin.enabled` | Enable/disable the plugin | `true` |
| `openeverest.url` | Base URL of the OpenEverest API server, scheme included — see [Finding OpenEverest](#finding-openeverest) | `http://openeverest-server.<namespace>.svc:8080` when empty |
| `openeverest.namespace` | Namespace OpenEverest runs in | the release's namespace when empty |
| `hubIndexURL` | Override the catalog index URL | official hub when empty |
| `cacheTTLSeconds` | Catalog cache TTL (seconds) | `300` when empty |
| `clusterName` | Cluster the backend lists installed extensions in (env `OPENEVEREST_CLUSTER_NAME`) | `main` when empty |
| `installer.enabled` | One-click install/upgrade/uninstall from the UI (grants the plugin cluster-wide rights — see below). Set to `false` to opt out | `true` |
| `installer.clusterRole` | ClusterRole bound to the plugin's ServiceAccount when the installer is enabled | `cluster-admin` |
| `installer.coreChartRepository` | Repository (`https://` or `oci://`) the hub pulls the OpenEverest chart from to [update itself](#updating-plugin-hub-itself) when bundled in it | When empty, `oci://ghcr.io/openeverest/charts`, where core's release publishes the chart; for the previews released before that (2.0.0-dev.1 to dev.4, 2.0.0-alpha.1, 2.0.0-alpha.2), `https://openeverest.github.io/helm-charts` |
| `openshift.requiredSCC` | SCC pinned via the `openshift.io/required-scc` pod annotation (OpenShift ≥ 4.14; ignored elsewhere). `""` drops it | `restricted-v2` |
| `extraEnv` | Extra environment variables for the container. Don't repeat one the chart sets; use its value instead | `[]` |
| `extraVolumes` | Extra volumes for the pod | `[]` |
| `extraVolumeMounts` | Extra volume mounts for the container | `[]` |

The pod meets the `restricted` Pod Security Standard and OpenShift's `restricted-v2` SCC with no cluster detection: the image runs as `USER 65532:65532` and the chart sets no fixed UID/GID, so OpenShift can assign one from the namespace range.

### Finding OpenEverest

OpenEverest publishes nothing for extensions to discover: plugin-hub is told where it is, through the two values of the OpenEverest extension contract, like any other extension.

- `openeverest.url` (env `OPENEVEREST_URL`): the base URL of the API server, which the backend calls to list what is installed and to check who is an admin. Empty means `http://openeverest-server.<namespace>.svc:8080`, the core chart's default Service and port, in OpenEverest's namespace.
- `openeverest.namespace` (env `OPENEVEREST_NAMESPACE`): the namespace OpenEverest runs in. Empty means the release's own namespace.

Bundled in the OpenEverest chart, plugin-hub runs in OpenEverest's namespace, so the defaults work unless `server.service.name`, `server.service.port` or `server.tls.enabled` changed. Then set `plugin-hub.openeverest.url` in the OpenEverest chart's values. The backend reaches OpenEverest by the Service's DNS name, never by the `*_SERVICE_HOST` variables Kubernetes injects, which go stale when the Service is recreated; the chart turns them off (`enableServiceLinks: false`).

plugin-hub 0.5 refuses `everestAPIURL`, which 0.4 read as a deprecated name of `openeverest.url`: set `openeverest.url` instead, or nothing when the defaults work.

**OpenEverest with TLS on its server.** plugin-hub trusts only the system's certificate authorities, and no public authority issues certificates for `*.svc` names, so it cannot call `https://<service>.<namespace>.svc`. With `server.tls.enabled`, set `openeverest.url` to a URL with a publicly trusted certificate, such as the Ingress hostname, or disable plugin-hub (`plugins.hub.enabled=false` in the core chart). Support for a private CA may come later; until then, a cluster that runs one can mount its CA certificate with `extraVolumes` and `extraVolumeMounts` and point `SSL_CERT_DIR` at the directory with `extraEnv` (the example is in `values.yaml`), as long as the server's certificate is valid for the host in `openeverest.url`. When the backend cannot reach OpenEverest, or does not trust its certificate, its error names `openeverest.url`.

## One-click install, upgrade & uninstall

On by default. OpenEverest admins get **Install now**, **Upgrade to &lt;version&gt;** and **Uninstall** buttons in the entry drawer; everyone else sees the copy-paste Helm commands.

### Opting out

Disabling the installer removes its ClusterRoleBinding and makes the hub browse-only (copy-paste Helm commands for everyone):

```bash
# Standalone plugin-hub release
helm upgrade plugin-hub oci://ghcr.io/openeverest/charts/plugin-hub \
  -n openeverest-system --reuse-values --set installer.enabled=false

# plugin-hub bundled with the OpenEverest chart (use your release's name,
# namespace and version)
helm upgrade openeverest oci://ghcr.io/openeverest/charts/openeverest \
  -n openeverest-system --version <version> --reuse-values --set plugin-hub.installer.enabled=false
```

For local development, set `INSTALLER_ENABLED=false` in `dev/.env` (this repo's Tilt setup) or `enablePluginHubInstaller: false` in `dev/config.yaml` (OpenEverest core's Tilt setup).

### How it is gated

- **Operator switch.** Only with `installer.enabled=true` (the default) does the chart create a ServiceAccount bound to `installer.clusterRole`. With it off, the pod has no Kubernetes rights to install anything and the endpoints refuse every request.
- **Admins only.** Every request asks OpenEverest core, which validates the caller's token, whether the caller may install any plugin in the cluster: a self-access review (`POST /v1/self-access-reviews`) of the `createPlugin` operation for the cluster, with no plugin name. Only a `scope: all` answer — the `admin` role by default — lets the caller install, upgrade or uninstall. Core passes the backend a delegated user token narrowed to the permissions the Plugin CR declares, so the chart declares `create` on `plugins` (`spec.access.delegated.permissions`) for that token to carry it, besides the `read` on `providers` and on `plugins` that the lists of what is installed need. When OpenEverest RBAC is disabled, every authenticated user counts as an admin, matching core. Cores without `createPlugin` (the endpoint missing, or the operation answered `NotImplemented` or `InvalidRequest`) are asked `GET /v1/permissions` instead; a core that serves neither authorizes nobody.
- **Catalog-only.** The UI sends `{type, name}` and, optionally, a version that must be a release of the entry's default channel in the hub catalog. The chart reference, release name and namespace come from the catalog too, so arbitrary charts cannot be deployed or removed.

### Behavior

- Install runs `helm install` with the formula's `install.helm.releaseName` / `namespace`; Upgrade runs `helm upgrade` on that release, keeping user-supplied values while picking up new chart defaults. Both first [check](#compatibility) that the chart works with the OpenEverest in the cluster.
- A formula without `install.helm.namespace` installs into the namespace OpenEverest runs in (`openeverest.namespace`, else the hub's own namespace), so the same catalog works for a fresh install (`openeverest-system`), one migrated from v1 (`everest-system`) or any other namespace.
- Install and every upgrade pass the chart `openeverest.url` and `openeverest.namespace`, the values of the OpenEverest extension contract, set to where the hub [finds OpenEverest](#finding-openeverest). The hub owns these two keys on the releases it manages: they win over the catalog's `defaultValues`, and an upgrade refreshes them, replacing what the release had, so an extension follows OpenEverest when it moves. To point extensions elsewhere, set the hub's own `openeverest.url`. Every other value of the release is kept. Charts that don't read the keys ignore them; a chart whose values schema rejects unknown keys under `openeverest` breaks the contract and fails to install.
- The copy-paste `helm install` command in the drawer does the same: the namespace OpenEverest runs in, and `--set openeverest.url=… --set openeverest.namespace=…` after the catalog's `defaultValues`. The hub reports where it finds OpenEverest in `GET /api/installer` (`openeverest.url`, `openeverest.namespace`), to every user; when it cannot say, the command shows `<openeverest-namespace>`. The `helm upgrade` command passes no values, so Helm keeps the release's.
- A catalog coordinate is modified only when its existing Helm release contains the expected chart. An unrelated release at that name and namespace blocks the plan with an explicit **manage it with Helm directly** fallback.
- A release whose first install failed can be installed again (**Retry install**): the new attempt replaces it, as Helm otherwise refuses to install over it and cannot upgrade it either.
- When a Helm hook Job or Pod fails, the error shows the last lines of its logs (or why its container never started), not just `BackoffLimitExceeded`.
- Upgrade availability is computed from the Helm release's chart version, so it is accurate even when a chart's `appVersion` differs.
- Uninstall runs `helm uninstall` on that release after a confirmation dialog. If **instances still use a provider** (matched on `spec.providerRef.name` across all namespaces, under the provider's name or, until GA, its pre-rename name `provider-<name>`), the dialog lists them and the admin must type `UNINSTALL`; the backend enforces the same phrase, so the warning can't be skipped via the API. Helm keeps CRDs, so database resources are not deleted — they just stop being managed until the provider is reinstalled.
- plugin-hub recognises its own catalog entry by chart, so it also does when it runs as a subchart of the OpenEverest chart (in the core release). It shows as installed, with the version it runs rather than the release's chart, offers no install or uninstall, and [updates itself](#updating-plugin-hub-itself) its own way.
- Solution planning discovers matching `Instance` and S3 `BackupStorage` objects across namespaces and requires a concrete existing object when **existing** is selected. It supports both `spec.type` and `spec.backupStorageClassRef.name` BackupStorage contracts. Instances must be `Provisioned`; BackupStorage is ready when its optional current `Accepted` condition is true, or when the older shape has no such condition. Selected prerequisites must share a namespace. Installing a satisfier provider and provisioning its resource are intentionally separate steps; the UI preserves the selected resource identity while actions are retried or plans are rebuilt.
- Not handled by guided installs: arbitrary extension prerequisites (for example cert-manager), resource provisioning, CRD updates on upgrade or removal on uninstall (Helm limitation), releases installed under a non-default name, and a server-side resumable executor — use the individual one-click actions or Helm directly as shown.

### Updating plugin-hub itself

An admin can update plugin-hub from its own drawer (**Update to &lt;version&gt;**, `POST /api/self-update`). How depends on how it is deployed:

- **Bundled in the OpenEverest chart** (the default): a subchart cannot be upgraded on its own, so the hub upgrades the release it runs in with the chart that release already runs, keeping its values (`--reuse-values`) and changing only `plugin-hub.image.tag`. Helm does not store subcharts in a release, so the hub pulls that chart, at the release's version, from `installer.coreChartRepository` (by default `oci://ghcr.io/openeverest/charts`, or `https://openeverest.github.io/helm-charts` for a preview released before core published the chart), and refuses unless its templates are the stored ones and it bundles the plugin-hub chart that is running; the drawer shows the equivalent `helm upgrade` command for that case.
- **Its own release**: the hub upgrades that release to the new plugin-hub chart, like any other extension.
- **No Helm release** (Argo CD, OLM): the hub changes nothing and shows the value to set where it is deployed.

An image-only update runs the new release on the chart already deployed, so the hub offers only releases that chart can run. Each plugin-hub chart names the oldest chart that runs its image in the `openeverest.io/min-chart-version` annotation, which the release workflow sets: the previous release's minimum when `charts/plugin-hub` did not change since, else the release itself. The catalog copies it into the release's `minChartVersion`; a release that does not name one needs its own chart. A newer release that needs a newer chart is shown as needing an OpenEverest upgrade. Releases that do not work with the OpenEverest in the cluster are not offered.

The upgrade does not wait for the rollout, which replaces the pod running it; the Deployment keeps the old pod until the new one is ready, and the server finishes in-flight requests on `SIGTERM`. Reload the page once the new version runs.

> **Security note.** With the installer enabled (the default), plugin-hub effectively holds cluster-admin. Anyone who can change its image or its `hubIndexURL` can use those rights — treat the catalog URL as a root of trust.
>
> On OpenShift, cluster-admin may `use` any SCC, so the pod's hardening must not rely on SCC enforcement. The chart pins `restricted-v2` with `openshift.io/required-scc` so the pod can't fall back to a broader SCC (OpenShift ≥ 4.14; older releases ignore the annotation). Charts the installer deploys are rendered by the Helm SDK against the live cluster, so their own OpenShift detection (`.Capabilities.APIVersions.Has`) works.

## Compatibility

OpenEverest publishes the range of extension builds it accepts as annotations on its CRDs (`openeverest.io/min-contract-version` and `openeverest.io/contract-version`, with the release in the `openeverest.io/version` label). Every extension chart built with the provider SDK is stamped with the version of OpenEverest it was built against, in the `openeverest.io/contract-version` annotation of its `Chart.yaml`, and the hub index copies that stamp into each release it lists. A release works with the cluster when the range contains its stamp. Nobody writes version ranges by hand.

The hub reads the range from the CRDs of the kinds the extension creates (Provider and BackupClass for providers, MonitoringClass for integrations, Plugin for plugins; the intersection when there are several) and, for each entry:

- offers the **newest release that works** with the cluster, which may be older than the newest release;
- shows releases that do not work with what they need (**Needs OpenEverest X**), says when none works (**No release of X supports OpenEverest Y yet**), and lets admins install them anyway after a confirmation;
- treats a release that declares no stamp, every chart published before stamping existed, as **built for an older OpenEverest**: it predates every range an OpenEverest publishes, as OpenEverest's own tooling also decides, so it is shown as incompatible, never offered as the release that works, and installs only when acknowledged. plugin-hub's own entry is the exception, since its chart is not stamped yet, and so is the head of an index that does not list releases yet, whose stamp the index does not know: both show **Compatibility not declared**. Installing such a head still refuses it when the pulled chart carries no stamp.

Before running Helm, install and upgrade pull the chart and check the stamp in its `Chart.yaml`, which is authoritative. An incompatible release is refused with the version of OpenEverest it needs and the newest release that works. Installing it anyway sets `compatibility.acknowledge.coreVersion` to the running OpenEverest release (the `openeverest.io/version` label of its CRDs), which the chart's own check and OpenEverest accept for as long as the acknowledgement holds: while the acknowledged release is no older than the `openeverest.io/contract-version` of the CRDs and no newer than their `openeverest.io/version`. It thus survives the OpenEverest releases that keep the same `openeverest.io/contract-version`, patch releases typically, which would otherwise teach admins to acknowledge again without reading, and the check applies again with the first upgrade that moves it.

OpenEverest can also acknowledge extensions itself: the `openeverest.io/acknowledged-extensions` annotation on its CRDs lists `<name>@<release>` entries, where `<name>` is the extension's Provider, MonitoringClass or Plugin name (the hub takes it from the index: `provider.providerName`, `integration.monitoring.classes`, or the entry name). An entry that holds by the same rule makes the hub offer and install that extension's incompatible releases with a notice instead of refusing them; a list that does not parse acknowledges nothing. The `openeverest.io/incompatible-plugins: continue` policy is not an acknowledgement: OpenEverest then keeps a plugin built for an older OpenEverest installed but does not load it, so the hub does not offer one.

An OpenEverest whose CRDs carry no range predates the check: stamped releases then need a newer OpenEverest, and unstamped ones are allowed with a notice (**Compatibility not declared**). The chart grants the installer's ServiceAccount `get` on those CRDs by name (the `-crd-reader` ClusterRole), so the check does not depend on `installer.clusterRole`. With the installer disabled the pod relies on OpenEverest granting that read to authenticated identities; when it cannot read them, the hub offers each channel's newest release, as before.

## Local development

```bash
# Frontend
npm install
npm run dev                 # Vite dev server on http://localhost:3001
npm test                    # Vitest (jsdom) behaviour tests
npm run typecheck           # tsc --noEmit

# Backend (in another terminal)
npm run build               # produces dist/main.js for the backend to embed
cp src/icon.png backend/dist/icon.png
cp dist/main.js backend/dist/main.js
cd backend && OPENEVEREST_URL=http://localhost:8081 go run .   # serves on :8080
```

Outside a pod the backend has no namespace to build OpenEverest's default URL from: set `OPENEVEREST_URL` to where your OpenEverest API is (for example a `kubectl port-forward` to `svc/openeverest-server`).

Then:

```bash
curl -s http://localhost:8080/api/catalog | jq '.extensions | length'
curl -s http://localhost:8080/api/summary | jq '.extensions[] | {name, type, installed}'
curl -s http://localhost:8080/api/compatibility | jq '.extensions | map_values(.recommended)'
```

Point your OpenEverest dev environment at `http://localhost:3001/main.js` for hot-reload during frontend work.

## Build the Docker image

```bash
npm install && npm run build
cd backend && go mod tidy && cd ..
docker build -t plugin-hub:dev .
```

## Architecture

```
                      ┌────────────────────┐
                      │  OpenEverest UI    │
                      │  (React shell)     │
                      └────────┬───────────┘
                               │ dynamic import
                               ▼
                      ┌────────────────────┐
                      │  plugin-hub bundle │
                      │  (main.js)         │
                      └────────┬───────────┘
                               │ pluginFetch('/api/summary')
                               │ → host proxy adds the delegated token
                               ▼
            ┌──────────────────────────────────────┐
            │  plugin-hub backend (Go)             │
            │                                      │
            │  /api/summary  ──┬─► catalog cache   │
            │                  │   (5 min TTL)     │
            │                  │       │           │
            │                  │       ▼           │
            │                  │   GitHub raw      │
            │                  │   hub/index.json  │
            │                  │                   │
            │                  └─► OpenEverest API │
            │                      /v1/clusters/…/ │
            │                      providers,      │
            │                      plugins         │
            └──────────────────────────────────────┘
```

## License

Apache-2.0
