# Yanet Operator Helm Chart

Kubernetes operator for managing YANET (Yet Another Network) deployments on worker nodes.

Requires Kubernetes 1.33+ for named Service target ports on native sidecars.

## Installation

```bash
helm install yanet-operator \
  oci://ghcr.io/yanet-platform/charts/yanet-operator \
  --version 4.3.0 \
  --namespace yanet-system \
  --create-namespace
```

Managed installations moving from 3.x to 4.x require
[clean replacement](../../../release-notes/v4.0.0.md#clean-replacement).
For in-place upgrades from 4.2.x, update the `Yanet` CRD before upgrading Helm.
See the [4.3.0 upgrade notes](../../../release-notes/v4.3.0.md#upgrading-from-42x).

## Configuration

`manageCertificates` is an optional boolean, default `false`. It enables the
manager's cert-manager Certificate watch and Certificate-only RBAC. Configure
`yanetconfig.spec.certificates` as described in [managed workload certificates](../../../MANAGED_CERTIFICATES.md).
Install cert-manager CRDs and the constrained issuer/approver before enabling it.
The chart includes a pinned, optional cert-manager dependency. Set
`cert-manager.enabled=true` only when this release should own cert-manager;
the default is `false` for clusters with an existing installation. Its CRDs are
enabled and retained on uninstall. The dependency does not create a workload
issuer, CA private key, public trust bundle or approval policy.

For gateway SSH certificate authentication, supply an OpenSSH public CA ConfigMap
through `extraManifests` and reference it with
`yanetconfig.spec.certificates.sshTrustBundle: {name: gateway-ssh-trust, key: ssh-ca.pub}`.
Declare RPC grants under `yanetconfig.spec.certificates`:

- `additionalGatewayAccounts` grants explicit RPC methods to local logins.
- `profiles[].gatewayPermissions` grants explicit RPC methods to the UID-bound
  identity of a client profile wired into the `boxType`, even when it is disabled.

The operator combines these grants per installation and delivers the gateway
policy persistently along with the configured trust. A trust bundle authenticates
identities; membership in that bundle does not grant RPC access. See the managed
certificate guide for the schema, native authenticator and restart contract.

On a fresh cluster, bootstrap the dependency before enabling its consumers:

```bash
helm upgrade --install yanet-operator ./yanet-operator.tgz \
  --namespace yanet-system --create-namespace --wait --timeout 5m \
  --set cert-manager.enabled=true --set webhook.enabled=false \
  --set manageCertificates=false --set metrics.serviceMonitor.enabled=false \
  --set grafana.dashboards.enabled=false
```

After cert-manager's CRDs, controller, webhook and CA injector are ready,
upgrade the same release with `cert-manager.enabled=true`, enable
`webhook.certManager.enabled=true` / `webhook.enabled=true`, and enable
`manageCertificates` after provisioning the constrained workload issuer/trust.
This two-stage install is necessary because Helm resolves custom resources
before applying dependency CRD templates. Do not switch an existing release's
webhook certificate provider without the handover described below.

For source builds, run `helm dependency build deploy/charts/yanet-operator`
before rendering or packaging. CI uses the committed `Chart.lock`; packaged
charts include the dependency and do not need to download it on the target.

### Metrics and Monitoring

Enable Prometheus metrics collection:

```yaml
metrics:
  enabled: true
  serviceMonitor:
    enabled: true
    interval: 30s
    release: kube-prometheus-stack
```

### Grafana Dashboard

Enable automatic Grafana dashboard deployment:

```yaml
grafana:
  dashboards:
    enabled: true
    namespace: kube-mon  # Namespace where Grafana is installed
    labels:
      grafana_dashboard: "1"  # Label for Grafana sidecar discovery
```

The dashboard will be automatically discovered if you're using Grafana with sidecar enabled:

```yaml
# Grafana Helm values
sidecar:
  dashboards:
    enabled: true
    label: grafana_dashboard
```

### Webhooks

Enable validation webhooks:

```yaml
webhook:
  enabled: true
  port: 9443
  certManager:
    enabled: false  # true requires cert-manager v1 and its CA injector
```

The default uses certgen install/upgrade hooks. With `certManager.enabled: true`,
the chart creates a namespaced self-signed Issuer and Certificate, mounts its TLS
Secret and configures CA injection. cert-manager handles renewal. Wait for the
Certificate, operator and CA injection before relying on admission. Switching an
existing release between providers requires coordinated certificate/Secret handover;
it is not an automatic migration. `webhook.port` configures both the container port
and the manager listener (default 9443).

The chart creates `serviceAccount.name` (default `controller-manager`) and binds
operator RBAC to it. Set `serviceAccount.create: false` to use an existing account;
the chart still binds its RBAC but does not create/delete that account.

### Runtime resources

Optionally manage the cluster-scoped `YanetConfig/config` singleton through
`yanetconfig.spec`. The default `{}` omits it. This minimal palette illustrates
the component schema; supply qualified images, host configs and resource patches
before enabling workloads:

```yaml
yanetconfig:
  annotations:
    example.com/owner: platform
  spec:
    images:
      tag: example
    components:
      controlplane:
        image: {name: controlplane}
      dataplane:
        image: {name: dataplane}
    boxTypes:
      - name: release
        components:
          controlplane: {}
          dataplane: {}
yanets:
  example:
    annotations:
      example.com/owner: edge
    spec:
      boxType: release
      enabled: false
```

`yanets` maps resource names to `Yanet` definitions in the Helm release namespace.
Its default `{}` leaves installations unmanaged by the chart. Both `yanetconfig`
and each `yanets` entry accept an optional `annotations` map of string values,
rendered as `metadata.annotations` on the resource.

Chart 0.2.0 / operator 3.0.0 uses only `yanet.yanet-platform.io/v1alpha1`, kinds
`Yanet` and `YanetConfig`. The former component-based API has these short names;
the legacy single-node implementation is removed. Existing installations require
a clean CRD replacement and recreated resources; `helm upgrade` does not update
CRDs or convert old objects. See the [release notes](../../../release-notes/v3.0.0.md).

Declare native sidecars as the ordered
atomic `components.dataplane.sidecars[]` list, one container per entry; select them
through box-type sidecar maps and override them through installation
`components.dataplane.sidecars.<name>`. Standalone groups remain in `operators[]`;
announcer is an ordinary operator. Remove old placement/host-network fields and
intermediate endpoint patches. All Pods require private networking and reject hostPort.

Sidecar index `i` reserves `8080+2*i` / `8081+2*i` even when disabled or unselected.
External Service ports stay 8080/8081. `listeners: []` disables the Service, not the
slot or host-config env. Metrics requires explicit `[http]`. Managed HostPath
configs receive runtime bind, advertise and `YANET_GATEWAYS_<index>_ENDPOINT` env
after patches; ConfigMap content stays opaque. Runtime images use standard
`xcfg.WithEnv()`. Host configs already contain the correct active gateways in
ascending physical NUMA order, with their names and TLS settings. Env indices are
positions in that list, not physical NUMA IDs; only endpoints are changed.

Optional `config.mountPath` is available for every configuration source.
It selects an absolute container directory and defaults to `/etc/yanet2`.
HostPath source directories are unchanged; inline data appears as `config` in the
chosen directory. Supply matching `config.args` explicitly. Patches remain available
for additional inputs, sockets and permissions; no component name implies a mount.
The full example uses a generated ConfigMap to select netconfig's Netplan mode and
mounts only the host `/etc/netplan/00-interfaces.yaml` file as its network input.

With `webhook.enabled: true` and `webhook.failurePolicy: Fail`, chart-managed
runtime resources require `webhook.certManager.enabled: true`. The certgen CA
patch hooks run after Helm submits ordinary resources; with certgen, manage the
runtime resources separately.

On a new cluster, first deploy the operator without runtime resources. Before
enabling them, verify that both webhook entries have an injected CA bundle and
that the API server can reach the webhook and enforce its validation. Apply
`YanetConfig` before `Yanet` resources that use its palette. Deployment tools can
use annotations to order submissions, but ordering alone does not establish
webhook readiness. Coordinate ownership and pruning when moving existing objects
into the release.

Drain workloads before changing networking or moving a role between standalone
and dataplane. Use installation `enabled: false` and `autoSync: true`, then wait for
observed scale-down and terminated Pods. `stop: true` only pauses reconciliation.
Preflight retains producer and shared-Service cutover guards using live
Deployments, ReplicaSets and Pods. It no longer allocates node-wide ports.

In `yanetconfig.spec.components`, each image's `registry` and `prefix`
independently inherit `spec.images` when omitted; `""` explicitly clears that
part. These fields are not installation container overrides. Controlplane
`config.args` substitutes `{numa}` only; all other arguments remain literal.
Set `yanetconfig.spec.components.controlplane.numa` explicitly for multi-NUMA
hosts before upgrading. It defaults to 1 and does not depend on node labels.
Per-installation `disabledNuma` excludes domains without renumbering the rest.

Set `Yanet.spec.imageTag` to a plain OCI tag to override the palette tags for
one installation. It replaces both inherited and explicitly set palette tags,
including digest pins. It applies to all declared component images, including
native sidecars and all declared operator containers. An explicit container or
sidecar tag in the same `Yanet` wins. Use those overrides for any components
that need a separate version, such as BIRD or netconfig.

For example, set the installation tag to `v2.1.0` and give the dataplane a hotfix:

```yaml
spec:
  boxType: release
  imageTag: v2.1.0
  components:
    dataplane:
      containers:
        dataplane:
          tag: v2.1.0-hotfix
```

When `imageTag` is omitted or empty, existing image resolution is unchanged:
omitted or empty palette tags inherit `YanetConfig.spec.images.tag`. The shared
override leaves images added or substituted by patches unchanged. On existing
clusters, apply the updated CRD from the chart before using `imageTag`;
`helm upgrade` does not update installed CRDs.

Explicit installation image overrides are applied after palette patches, using
the effective palette registry/prefix and inherited image fields. Component
`enabled: true` forces one replica even if a preset patch specifies standby;
`enabled: false` and installation-wide disable force zero. When component
enablement is omitted, the preset's replicas remain unchanged. Native sidecar
enablement controls composition, and their explicit images also win later
dataplane patches. Network ownership checks still reject competing typed NAD
annotations and device reservations.

Dataplane hugepages use node `status.allocatable`, not raw capacity or free
scheduler resources. Omitted `hugepages` selects a single positive page-size pool;
multiple positive pools require an explicit size. `hugepages: {size: 2Mi}` reserves
the allocatable pool of that size, while `{size: 2Mi, count: 1024}` explicitly
reserves 2Gi. A missing selected pool fails preflight before workload writes.
The operator does not provision hugepages or modify the host dataplane config.

An installation may set `Yanet.spec.components.dataplane.hugepages`. Omitted/null
inherits the palette; a supplied object replaces it, including its page size.
For example, `{size: 2Mi}` selects the node pool even if the palette has an explicit
count, and `{size: 1Gi, count: 4}` reserves 4Gi. The precedence is installation,
palette, then node-derived defaults. Final hugepage requests and limits match
the resolved reservation after patches, without stale page-size resource keys;
CPU, ordinary memory and unrelated resource patches remain intact.

Runtime Pods tolerate all `NoSchedule` and `NoExecute` taints by default; custom
Deployment patches can replace or clear those tolerations. The top-level Helm
`tolerations` value applies only to the controller, not the runtime Pods.

Keep BIRD's host socket directory separate from host-package `/run/bird` cleanup.
The full example maps host `/run/yanet2/bird` to `/run/bird` in BIRD and its clients,
so existing runtime configs/arguments keep the same container socket path.

There is no `autoDiscovery`, `config.url`, or container-level `hostIPC` field.
Use explicit Deployment patches for config downloaders, Pod IPC and agent
shared-memory mounts.

### Device-backed Multus attachments

Declare the default ordered list in `yanetconfig.spec.components.dataplane.networks`:

```yaml
yanetconfig:
  spec:
    components:
      dataplane:
        networks:
          - name: yanet-pf
            interface: eth2
            resourceName: yanet-platform.io/pf
          - name: yanet-pf
            interface: eth4
            resourceName: yanet-platform.io/pf
```

This is a fragment of the palette, not a complete installation. Each entry adds
one Multus attachment and one device request/limit to the primary dataplane
container. The two entries above produce two attachments of the same NAD and
`yanet-platform.io/pf: "2"`. An omitted `namespace` uses the installation's
namespace. Interface names must be unique, at most 15 characters, and cannot be
`eth0` or `lo`.

An installation can replace the complete list:

```yaml
apiVersion: yanet.yanet-platform.io/v1alpha1
kind: Yanet
metadata:
  name: custom-node
  namespace: yanet
spec:
  boxType: firewall
  nodeSelector:
    kubernetes.io/hostname: worker-1
  components:
    dataplane:
      networks:
        - name: custom-pf
          namespace: yanet
          interface: eth2
          resourceName: yanet-platform.io/custom_pf
```

Omitted/null `networks` inherits the palette; `networks: []` removes the typed
attachments and their reservations. This override applies to every node matched
by the installation. Requests are explicit integer counts, not an automatic
"all devices on this node" selection.

NADs and device-plugin pools remain externally managed. `resourceName` must equal
the referenced NAD's resource annotation. The operator does not discover NICs,
configure PF/VF drivers, or read node-local device-plugin JSON. A standalone
device-plugin DaemonSet and common NAD can be deployed with `extraManifests`.

When adopting typed networks, remove the Multus annotation and corresponding
device quantities from dataplane/sidecar patches. Conflicts are rejected before
workload changes, including stale default-pool reservations after an override.
CPU, memory and unrelated device-resource patches are retained. Hugepages follow
the resolved typed reservation described above. If
typed networks are omitted everywhere, existing patch-based networking remains
supported.

Before changing live PF attachments, disable the installation with
`Yanet.spec.enabled: false` and wait for its Pods to terminate. Update the host
configuration, device-plugin selection and attachment list together, then enable
the installation. This does not resolve the separate dataplane/controlplane
shared-memory startup-lifecycle requirement.

## Values

| Parameter | Description | Default |
|-----------|-------------|---------|
| `replicaCount` | Number of operator replicas | `2` |
| `image.repository` | Operator image repository | `ghcr.io/yanet-platform/yanet-operator` |
| `image.pullPolicy` | Image pull policy | `IfNotPresent` |
| `metrics.enabled` | Enable Prometheus metrics | `true` |
| `metrics.serviceMonitor.enabled` | Create ServiceMonitor | `true` |
| `metrics.serviceMonitor.interval` | Scrape interval | `30s` |
| `metrics.serviceMonitor.release` | Prometheus Operator release label | `kube-prometheus-stack` |
| `grafana.dashboards.enabled` | Deploy Grafana dashboard | `true` |
| `grafana.dashboards.namespace` | Dashboard ConfigMap namespace | `kube-mon` |
| `grafana.dashboards.labels` | Labels for dashboard discovery | `{"grafana_dashboard": "1"}` |
| `webhook.enabled` | Enable validation webhooks | `true` |
| `webhook.port` | Webhook server port | `9443` |
| `webhook.certManager.enabled` | Use cert-manager for certificates | `false` |
| `resources.limits.cpu` | CPU limit | `4` |
| `resources.limits.memory` | Memory limit | `4Gi` |
| `resources.requests.cpu` | CPU request | `2` |
| `resources.requests.memory` | Memory request | `2Gi` |

## Examples

### Minimal Installation

```bash
helm install yanet-operator \
  oci://ghcr.io/yanet-platform/charts/yanet-operator \
  --namespace yanet-system \
  --create-namespace
```

### With Custom Namespace for Grafana

```bash
helm install yanet-operator \
  oci://ghcr.io/yanet-platform/charts/yanet-operator \
  --namespace yanet-system \
  --create-namespace \
  --set grafana.dashboards.namespace=monitoring
```

### Disable Metrics and Dashboard

```bash
helm install yanet-operator \
  oci://ghcr.io/yanet-platform/charts/yanet-operator \
  --namespace yanet-system \
  --create-namespace \
  --set metrics.enabled=false \
  --set grafana.dashboards.enabled=false
```

### With cert-manager

```bash
helm install yanet-operator \
  oci://ghcr.io/yanet-platform/charts/yanet-operator \
  --namespace yanet-system \
  --create-namespace \
  --set webhook.certManager.enabled=true
```

## Upgrading

```bash
helm upgrade yanet-operator \
  oci://ghcr.io/yanet-platform/charts/yanet-operator \
  --namespace yanet-system
```

## Uninstalling

```bash
helm uninstall yanet-operator --namespace yanet-system
```

## Documentation

- [Prometheus Metrics](../../README_METRICS.md)
- [Validation Webhooks](../../README_WEBHOOKS.md)
- [Testing Guide](../../README_TESTS.md)
- [Architecture](../../ARCHITECTURE.md)
