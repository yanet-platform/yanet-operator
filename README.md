# yanet-operator

[![GitHub Container Registry](https://img.shields.io/badge/GHCR-latest-blue?logo=github)](https://github.com/yanet-platform/yanet-operator/pkgs/container/yanet-operator)
[![Helm Chart](https://img.shields.io/badge/Helm-OCI-0f1689?logo=helm)](https://github.com/yanet-platform/yanet-operator/releases)

Kubernetes operator for YANET2 workloads: component palettes, named strategic-merge
patches, box-type presets, multi-node installations and per-NUMA controlplanes.

**Operator and chart 4.0.0** use one API, `yanet.yanet-platform.io/v1alpha1`,
with `Yanet` and `YanetConfig` resources. Managed gateways use persistent file
policy and upstream reload. See the [breaking release notes](release-notes/v4.0.0.md)
before replacing an existing managed installation.

## Features

- Per-node Deployments selected through `nodeSelector`.
- Shared box-type Services with node-local traffic policy.
- Explicit NUMA fan-out and per-installation NUMA exclusions.
- Declarative native sidecars and standalone multi-container operators.
- Typed Multus attachments with matching device resource requests/limits.
- Admission validation, drift reporting, conditions, events and Prometheus metrics.
- Ownership-aware cleanup and guarded role/network transitions.
- Opt-in cert-manager issuance with role-scoped persistent credential delivery;
  see [managed certificates](MANAGED_CERTIFICATES.md) for prerequisites and limits.
  Replacing an existing managed installation requires stopping its workloads,
  retiring its offline startup definitions and creating a clean installation.

## Installation

Requires Kubernetes **1.33+** for named Service target ports on native sidecars.
After release publication, install into a cluster with the new CRDs:

```bash
helm install yanet-operator \
  oci://ghcr.io/yanet-platform/charts/yanet-operator \
  --version 4.3.0 \
  --namespace yanet-system \
  --create-namespace
```

When moving a managed installation from 3.x to 4.x, follow the
[gateway policy replacement procedure](release-notes/v4.0.0.md#clean-replacement).
Set `image.repository` to the published GHCR repository or a verified site mirror
accessible to the cluster.
Use `--set metrics.serviceMonitor.enabled=false` without Prometheus Operator.
Set the Grafana dashboard namespace or disable it with
`--set grafana.dashboards.enabled=false` when no Grafana sidecar consumes it.

The [chart README](deploy/charts/yanet-operator/README.md) describes all values.
Helm does not upgrade or delete CRDs in `crds/`. For installations predating the
3.0 API reset, see the [legacy CRD replacement procedure](release-notes/v3.0.0.md#installation-and-replacement).

## API

| Kind | Resource | Scope |
| --- | --- | --- |
| `YanetConfig` | `yanetconfigs.yanet.yanet-platform.io` | Cluster; singleton `config` |
| `Yanet` | `yanets.yanet.yanet-platform.io` | Namespaced |

`YanetConfig.spec` contains three layers:

1. `components`: available controlplane/dataplane/birdAdapter, ordered dataplane
   `sidecars[]` and standalone `operators[].containers[]`.
2. `patches`: named strategic-merge Deployment fragments.
3. `boxTypes`: named presets selecting components and their ordered patches.

An installation selects a box type and nodes, with narrow image, enablement, NUMA
and hugepage/network overrides. General resources, annotations and extra mounts belong in
the palette's patches.

### Configure the palette

```yaml
apiVersion: yanet.yanet-platform.io/v1alpha1
kind: YanetConfig
metadata:
  name: config
spec:
  components:
    controlplane:
      image: {name: controlplane, tag: example}
      numa: 2
      config:
        hostPath: /etc/yanet2
        args: [-c, "/etc/yanet2/controlplane.d/numa{numa}.yaml"]
    dataplane:
      image: {name: dataplane, tag: example}
      config:
        hostPath: /etc/yanet2
        args: [/etc/yanet2/dataplane.yaml]
  boxTypes:
    - name: release
      components:
        controlplane: {}
        dataplane: {}
```

This illustrates the schema, not a hardware-qualified configuration. Use the
[full example](deploy/examples/v1alpha1-yanetconfig-full.yaml) for sidecars,
resource/mount patches and typed networks. Replace example images with compatible
releases and prepare host configuration before enabling workloads.
Helm can manage this singleton through `yanetconfig.spec`; it is omitted by default.

### Select an installation

```yaml
apiVersion: yanet.yanet-platform.io/v1alpha1
kind: Yanet
metadata:
  name: worker-1
  namespace: yanet
spec:
  boxType: release
  nodeSelector:
    kubernetes.io/hostname: worker-1
  autoSync: true
```

`boxType` is immutable. `autoSync` defaults to false (report-only).
`enabled: false` with `autoSync: true` scales Deployments to zero; `stop: true` on
the palette freezes reconciliation, including finalizer cleanup, without draining Pods.
Each node has one installation owner; an existing workload owner takes precedence
over a new overlapping selector.
Node names must fit Kubernetes label values (at most 63 characters), since workload
labels contain the node name. The scheduler pin uses required affinity on
`metadata.name`, independently of the hostname label. Unsupported names
fail resource preflight before workloads or certificates are written.

### Inspect running workloads

`kubectl get yanets -A` shows `AutoSync`, the running dataplane image tags
(`Version`) and the `Announcer` column (`status.announcer`). The operator checks
the primary container of the standalone `announcer` role or the corresponding
native dataplane sidecar. A running helper in the same Pod does not count.

| Announcer | Meaning |
| --- | --- |
| `Running` | An announcer is running and no requested node is missing one. This includes a still-running process after a report-only disable. |
| `Partial` | An announcer is running, but at least one requested node lacks one. |
| `Stopped` | At least one node requires an announcer and none is running. |
| `Off` | No announcer is requested or running. |
| `Unknown` | The controller could not read the workload state or identify the primary container of an older Pod. |

Terminating Pods do not count. `stop: true` freezes status too. Container state
does not establish BGP advertisements or forwarding. `Available` and `Ready`
describe reconciliation; see [rollout limits](ARCHITECTURE.md#rollout-limits).

For an [upgrade from 4.2.x](release-notes/v4.3.0.md#upgrading-from-42x), sync
the `yanets.yanet.yanet-platform.io` CRD in place before upgrading the controller.
Helm does not update `crds/` on upgrade.

## Runtime contract

All runtime Pods use private networking; `hostNetwork: true` and nonzero
`hostPort` are rejected after patches. Sidecar index `i` reserves ports
`8080+2*i` / `8081+2*i` before selection/enablement. Standalone Pods use 8080/8081.
Shared Services `yanet-<boxType>-<role>[-numa<N>]` expose 8080/8081 with
`internalTrafficPolicy: Local`; they remain present for disabled roles.

Managed HostPath config receives runtime bind/advertise and indexed gateway endpoint
environment after patches. Inline ConfigMap data stays opaque and receives no
automatic environment. Optional `config.mountPath` selects the container directory
(default `/etc/yanet2`); inline data is mounted as `<mountPath>/config`.
Only `{numa}` in controlplane arguments is substituted; all other arguments are literal.

Configure [gateway listeners](MANAGED_CERTIFICATES.md#gateway-listeners)
explicitly for every active node and NUMA instance, including the Service's
transport and reachable bind address.

Controlplane configs use the native `gateway.server.grpc` section. Without a managed
controlplane server certificate profile, configure either `grpc.endpoint` or
`grpc.tls.endpoint` on `[::]:8080` in the host file or explicit palette environment.
The operator preserves that transport choice and does not infer plaintext from
the absence of managed certificates. Configure the HTTP bind in the file on
`[::]:8081`; the corresponding environment variable is ambiguous with the
deprecated HTTP key and is not injected.

Gateway endpoints use standard `xcfg.WithEnv()` variables
`YANET_GATEWAYS_<index>_ENDPOINT`. Host configs already define the correct active
gateways in ascending physical NUMA order; indices are list positions, not NUMA IDs.
Names, TLS and list membership stay in the config. No runtime-specific gateway
selection parser is required. See the [environment contract](ARCHITECTURE.md#listener-endpoint-configuration).

For managed certificates, render native TLS/authentication fields in the host
configuration generator and align their paths with the role mounts. See the
[native application configuration contract](MANAGED_CERTIFICATES.md#native-application-configuration).

Typed `components.dataplane.networks` couples existing NADs to device resources.
An installation list replaces the palette, `[]` clears it, and omission/null
inherits. The operator does not provision NICs or NADs. See the
[network configuration](deploy/charts/yanet-operator/README.md).

Runtime probe readiness and full packet forwarding require target-cluster
qualification. Pod Ready and operator conditions alone do not establish them.

## Development

Use Make + Docker as required by [AGENTS.md](AGENTS.md):

```bash
make generate manifests helm-crds
make fmt
make test-docker
make test-docker-race
make lint vet
make helm-lint
make docker-build
```

## Documentation

- [Architecture](ARCHITECTURE.md) and [YANET2 runtime topology](YANET2_ARCH.md)
- [Testing](README_TESTS.md)
- [Admission webhooks](README_WEBHOOKS.md)
- [Prometheus metrics](README_METRICS.md)
- [Release process](README_RELEASES.md)
- [Contributing](CONTRIBUTING.md)

## License

Copyright 2023-2026 YANDEX LLC. Licensed under the [Apache License 2.0](LICENSE).
