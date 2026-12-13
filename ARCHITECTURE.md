# yanet-operator architecture

The operator manages YANET2 runtime workloads through a single Kubernetes API.
For the runtime process topology, see [YANET2_ARCH.md](YANET2_ARCH.md).

## API identity

Both CRDs serve/store only `yanet.yanet-platform.io/v1alpha1`:

| Kind | CRD | Scope |
| --- | --- | --- |
| `Yanet` | `yanets.yanet.yanet-platform.io` | Namespaced |
| `YanetConfig` | `yanetconfigs.yanet.yanet-platform.io` | Cluster; name `config` |

Types and validators live in `api/v1alpha1`. There is no legacy implementation,
version dispatcher or conversion webhook. Release 3.0.0 reuses the short API
names for the component-based model; see [replacement notes](release-notes/v3.0.0.md).
The YANET2 runtime name, image paths and `/etc/yanet2` configuration are independent
of the operator API version.

## Three-tier composable model

`YanetConfig.spec` separates:

1. `components`: palette of controlplane, dataplane, optional birdAdapter,
   ordered atomic dataplane `sidecars[]` and standalone `operators[].containers[]`.
2. `patches`: named strategic-merge `appsv1.Deployment` fragments.
3. `boxTypes`: named wiring presets with ordered patch references.

Every sidecar entry describes exactly one native container (`name`, `image`,
`config`, `listeners`). Box types select sidecars by name. BIRD, neighbour-sidecar,
netconfig and announcer are ordinary declared roles, not implicit name-based
dependencies. Shared mounts and permissions are explicit palette patches.

`Yanet.spec` selects an immutable `boxType` and `nodeSelector`. Its overrides are
limited to image name/tag per rendered container, enablement, controlplane
`disabledNuma` and the complete dataplane `networks` list. Sidecar overrides live
under `components.dataplane.sidecars.<name>`; standalone container overrides use
`components.operators.<name>.containers.<container>`.

Palette images independently inherit `registry`/`prefix` from `spec.images`.
Explicit empty strings clear a segment; installation overrides do not expose
these fields. The default image pull policy is `IfNotPresent`.

## Controllers and palette

`cmd/main.go` registers one scheme and two reconcilers:

- `YanetReconciler` manages installation Deployments, inline ConfigMaps and status.
- `YanetConfigReconciler` owns shared Services declared by the palette.

Both reconcilers read `YanetConfig/config` from the same manager informer cache.
Planning reads receive independent copies. The cache processes updates even
when a reconcile is blocked, and an in-progress reconcile never republishes
its old copy. An existing singleton is loaded even with no box types.

| Watch | Mapping |
| --- | --- |
| `Yanet` | Installation reconcile; also enqueue the config singleton |
| `YanetConfig` | Enqueue all installations |
| `Node` | Installations whose `nodeSelector` matches |
| `Pod` | Owning installation from the managed label, including label-removal updates |
| Owned Deployments/ConfigMaps | Installation owner |
| Owned Services | Config singleton owner |

## Reconcile and ownership

```text
palette and stop check → finalizer lifecycle → box/override resolution
→ matching nodes and ownership claims → render every workload
→ patch/compose/validate all plans and producer transitions
→ apply inline ConfigMaps and Deployments (or report drift)
→ preflight shared Service names → prune orphans → aggregate status

YanetConfig reconcile → aggregate namespace × boxType roles
→ create/update shared Services → prune obsolete shared Services
```

One installation may own a node. The incumbent workload owner wins; before any
workload exists, the oldest CR wins, with namespace/name as a stable tie-breaker.
A deleting installation retains its claim until cleanup finishes.

During a handoff, changing a Deployment's node pin does not move its existing
Pods. The controller checks the owning Deployment, ReplicaSets and Pods, including
terminating bound Pods and old ReplicaSets that could still start a Pod on the
target. A legacy hostname shared by two Nodes can therefore delay handoff even
when neither has a pending Pod. Possible placement alone does not authorize
deleting a workload on the other Node.

For a planned transfer, keep selection and hostname labels stable while draining
the old installation. Verify its Deployments and ReplicaSets have observed zero
replicas, its Pods have terminated, and its offline workloads cannot restart on
the target. Then give the new installation exclusive selection. The controller's
API reads do not lock out scheduler activity or concurrent label changes.

Owner references include the API kind/group, controller bit and UID. Matching
labels or a reused name do not authorize adoption/deletion. Finalizer cleanup
requests foreground Deployment deletion and waits for its completion before
releasing the node claim. Label drift does not hide owned resources from cleanup.

`YanetConfig.spec.stop: true` freezes writes, including status, finalizers and
deletion. It does not stop running Pods. Both reconcilers recheck the cached
flag at write boundaries; an API request already in flight is unaffected.

### Enablement and drift

| `enabled` | `autoSync` | Workload behavior |
| --- | --- | --- |
| true | true | Apply desired workload state |
| true | false | Report drift; preserve existing workload edits |
| false | true | Apply rendered workloads with replicas forced to zero |
| false | false | Report drift; existing replicas remain unchanged |

Defaults are `enabled=true`, `autoSync=false`. Component enablement affects that
component; installation disablement overrides every Deployment's replicas after
patching. Shared Services have a separate palette-owned lifecycle and remain
available for declared box-type roles.

Apparent Deployment drift is normalized through a real API-server dry-run update
before deciding whether to persist an update or consume the global `updateWindow`.
This also occurs in report-only mode, without a persisted write. Conflict retries
re-read ownership. Removed patch fields return to server defaults. Shared Service
read-before-write uses the direct API reader because the informer cache can miss
a Service created earlier in the same reconcile.

### Rollout limits

`YanetConfig/config.spec.updateWindow` is measured in seconds and defaults to
`0` (disabled). A positive value spaces updates to existing runtime Deployments
on **different nodes**, across all `Yanet` objects handled by the leader. On the
same node, multiple components can update together. The timer is in memory:
one leader change can admit another node immediately. The next update does not
wait for Pod readiness or traffic recovery.

Set and verify the window **before** a shared image or template change. Both the
window and `autoSync` are inputs to a reconcile plan; changes do not cancel a
plan already being applied. Check the actual Deployments and traffic between
batches if an explicit readiness gate is required.

The window does not serialize creation, orphan removal, explicit credential
drains or the separate policy writer. For example, reducing the NUMA count or
removing nodes from a selector can delete Deployments across the fleet in a
single pass. Stage topology changes separately from image updates.

## NUMA and configuration sources

`components.controlplane.numa` explicitly sets the number of physical NUMA
domains (default 1). Each selected node gets one controlplane Deployment per
enabled domain. `disabledNuma` excludes domains without renumbering the survivors.
An installation's non-nil exclusion list replaces the palette; an empty list
re-enables all domains.

`config.args` replaces only `{numa}`, for example
`/etc/yanet2/controlplane.d/numa{numa}.yaml`. The host must supply corresponding
configs with matching physical instance identities. No filename suffix is inferred.

`ConfigSource` has exactly two alternatives:

- `hostPath`: existing host directory mounted read-only.
- `inline`: opaque data delivered through a generated ConfigMap.

`mountPath` optionally selects the absolute container directory; the default is
`/etc/yanet2`. Inline data appears in `<mountPath>/config`. Arguments are literal
except for the controlplane NUMA placeholder. Extra files, sockets and download
init containers use explicit patches; there is no URL placeholder API.

## Listener endpoint configuration

Every final Pod uses private networking. `hostNetwork: true` and nonzero
`hostPort` are rejected after patches, including init containers.

- Standalone workloads listen on 8080/8081.
- Dataplane sidecar index `i` reserves `8080+2*i` / `8081+2*i` in the full ordered
  palette before enablement/selection. Disabling a sidecar does not compact slots.
- Omitted listeners default to `[grpc]`; HTTP-only roles explicitly select `[http]`.
  `[]` suppresses the Service, not the slot or managed host-config environment.
- Shared Services `yanet-<boxType>-<role>[-numa<N>]` expose 8080/8081 using named
  target ports and `internalTrafficPolicy: Local`. Selectors contain the box/role
  and physical NUMA identity, not the installation or node name.

Only a managed HostPath config remaining after patches enables automatic runtime
bind/Service-FQDN advertise and indexed gateway endpoint environment.
Inline or externally patched ConfigMaps are opaque and get no automatic network
environment. Managed environment values override conflicting patches.

Runtime images use the existing `xcfg.WithEnv()` YAML-path contract:
`YANET_SERVER_ENDPOINT`, `YANET_SERVER_ADVERTISE_ENDPOINT` and
`YANET_GATEWAYS_<index>_ENDPOINT`. Host configs already contain the correct active
gateways in ascending physical NUMA order. The index is the position in that list,
not the NUMA ID: a config containing only `numa1` uses
`YANET_GATEWAYS_0_ENDPOINT` pointing to the `controlplane-numa1` Service.
Only endpoints are overridden; list membership, names and TLS remain in the host
config. The operator neither reads nor rewrites application configuration.
Without a managed controlplane server certificate profile, the host file or
explicit palette environment owns the native `gateway.server.grpc` listener.
Configure plaintext `grpc.endpoint` or TLS `grpc.tls.endpoint` on `[::]:8080` to match
the Service port; the operator does not synthesize a plaintext endpoint or replace
explicit listener environment in this mode. Its HTTP listener must be configured
in the host file on `[::]:8081`: `YANET_GATEWAY_SERVER_HTTP_ENDPOINT` is ambiguous
between `gateway.server.http.endpoint` and deprecated `gateway.server.http_endpoint`
and the runtime loader rejects it. The operator does not inject that variable.
Without a native gRPC section or an explicit legacy endpoint, the public runtime
defaults to `[::1]:8080`, which does not serve the Service's Pod IP target.
See [gateway listeners](MANAGED_CERTIFICATES.md#gateway-listeners) for explicit
transport configuration.
With a managed controlplane server certificate profile, the same reserved gRPC
port is assigned through `YANET_GATEWAY_SERVER_GRPC_TLS_ENDPOINT` and the plaintext
gRPC endpoint is cleared. Native key-pair/authentication configuration stays in
the host file. UID-bound gateway account policy and offline loading are
described in [MANAGED_CERTIFICATES.md](MANAGED_CERTIFICATES.md).
Every managed gateway uses independent file-policy polling. A stable per-Node
ConfigMap feeds `policy-sync`, which replaces public identity, permission and
optional SSH CA files in a persistent directory separate from TLS generations.
Account changes preserve existing Deployment specs. Identity and permission
reloads are independent and affect new RPCs; open streams continue. Startup uses
the last delivered local files without the API. There is no policy revision or
checkpoint acknowledgment protocol; existing installations require a clean reset.
Other YAML schemas, such as an ACL's nested `operator.instances`, require explicit
schema-specific env in palette patches through the same runtime loader.

Before moving a role between standalone and dataplane, drain its current
producers. Deployment/ReplicaSet/Pod guards prevent overlapping producers, and
shared-Service cutover waits for the scope to drain. `stop` is not a substitute
for `enabled:false` with `autoSync:true` and observed Pod termination.

## Device-backed network attachments

`components.dataplane.networks` declares an ordered list of existing NADs and
matching extended resources. Each entry adds one Multus attachment and one
request/limit to the primary dataplane container. Repeated NAD/resource entries
sum their quantities; interface names must be unique.

Per-installation omission/null inherits the palette; a list replaces it; `[]`
clears it. Patches must not also set the managed Multus annotation or reservation
quantities, including stale quantities from the replaced default network list.
The operator does not discover/provision NICs, manage device-plugin JSON or create
NADs. Device allocation and hardware behavior require target-cluster checks.

## Patches and generated artifacts

`ApplyPatches` applies named strategic-merge Deployment fragments in order.
Validators check references and dry-run fragments; the renderer validates the
complete effective Pod, identities, ports, sidecars and networks before writes.
The dataplane/controlplane intrinsic security and shared-memory baseline is built
by `internal/manifests/builder.go`; optional settings remain explicit patches.

API definitions drive `controller-gen` DeepCopy, CRDs, RBAC and admission
configuration. `make helm-crds` bundles CRDs with kustomize. Helm's handwritten
RBAC and webhook templates must match those generated contracts.

See [webhook documentation](README_WEBHOOKS.md), [testing](README_TESTS.md),
[metrics](README_METRICS.md) and [release process](README_RELEASES.md).
