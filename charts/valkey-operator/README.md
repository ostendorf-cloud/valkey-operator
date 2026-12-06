# valkey-operator

Deploys the Valkey operator and ships its CRDs.

## Prerequisites

- Helm 3.
- A Kubernetes cluster.
- The manager image `ghcr.io/ostendorf-cloud/valkey-operator`, tagged with the chart `appVersion`.
- Optional: cert-manager and the Prometheus operator CRDs. The operator uses them only when an
  instance asks for a certificate or a `ServiceMonitor`.

## Install

```sh
helm install valkey-operator charts/valkey-operator --namespace valkey-operator --create-namespace
```

The chart renders no namespace. The release decides it.

## What the chart deploys

- The manager `Deployment`, with leader election on.
- A service account.
- A `ClusterRole` and `ClusterRoleBinding` for the manager.
- A namespaced `Role` and `RoleBinding` for the leader election lease and events.
- A metrics `Service`.
- The four CRDs, from the `crds/` directory.

## Values

| Key | Default | Description |
| --- | --- | --- |
| `replicaCount` | `1` | Manager replicas. More than one needs `leaderElection.enabled`. |
| `image.repository` | `ghcr.io/ostendorf-cloud/valkey-operator` | Manager image. |
| `image.tag` | `""` | Image tag. Empty uses the chart `appVersion`. |
| `image.pullPolicy` | `IfNotPresent` | Image pull policy. |
| `imagePullSecrets` | `[]` | Registry credential secrets. |
| `nameOverride` | `""` | Replaces the chart name in resource names. |
| `fullnameOverride` | `""` | Replaces the resource name prefix. |
| `serviceAccount.create` | `true` | Create the service account. |
| `serviceAccount.name` | `""` | Service account name. Required when `create` is false. |
| `serviceAccount.annotations` | `{}` | Service account annotations. |
| `manager.logLevel` | `info` | Flag `log-level`: `debug`, `info`, `warn` or `error`. |
| `manager.logFormat` | `json` | Flag `log-format`: `json` or `text`. |
| `manager.watchNamespaces` | `[]` | Flag `watch-namespaces`. Empty watches every namespace. |
| `manager.extraArgs` | `[]` | Extra manager arguments. |
| `leaderElection.enabled` | `true` | Flag `leader-elect`, and the lease `Role`. |
| `healthProbe.port` | `8081` | Flag `health-probe-bind-address`. |
| `metrics.enabled` | `true` | Serve metrics and render the `Service`. False passes `0`. |
| `metrics.port` | `8443` | Flag `metrics-bind-address`. |
| `metrics.secure` | `true` | Flag `metrics-secure`. |
| `metrics.service.type` | `ClusterIP` | Metrics `Service` type. |
| `metrics.service.annotations` | `{}` | Metrics `Service` annotations. |
| `resources` | 50m, 64Mi requests, 500m, 256Mi limits | Manager resources. |
| `podSecurityContext` | non root 65532, `RuntimeDefault` seccomp | Pod security context. |
| `securityContext` | read only root, no escalation, drop `ALL` | Container security context. |
| `terminationGracePeriodSeconds` | `30` | Shutdown grace. |
| `podAnnotations`, `podLabels` | `{}` | Extra pod metadata. |
| `priorityClassName` | `""` | Pod priority class. |
| `nodeSelector`, `tolerations`, `affinity` | empty | Pod scheduling. |

Helm merges map values key by key. An override of `resources.limits.memory` keeps the default
`resources.limits.cpu`. Set a key to `null` to drop its default.

Watching a subset of namespaces narrows the manager cache only. The `ClusterRole` stays
cluster wide.

## Generated files

The chart carries copies of generated files. Never edit them by hand.

- `crds/` is copied from `config/crd/bases`.
- `files/manager-role-rules.yaml` is copied from `config/rbac/role.yaml`.
- `files/leader-election-rules.yaml` is copied from `config/rbac/leader_election_role.yaml`.

Run `task chart:sync` after `task manifests` or `task rbac`. `task chart:drift` fails when the
rendered roles or the CRDs differ from the generated ones.

## Upgrade

Helm installs the `crds/` directory on install only. It never updates a CRD on upgrade. Apply
the CRDs of the new chart version first:

```sh
kubectl apply --server-side -f charts/valkey-operator/crds
```

## Uninstall

- `helm uninstall` removes the manager and its RBAC.
- The CRDs stay, because Helm never deletes a CRD. The custom resources stay with them.
- The Valkey workloads and Secrets the operator created stay and are no longer reconciled.
- Remove the CRDs by hand to delete every instance:

```sh
kubectl delete -f charts/valkey-operator/crds
```
