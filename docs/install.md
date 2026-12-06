# Install the operator

This page installs the manager and its CRDs with the Helm chart.

## Requirements

- Helm 3.
- A Kubernetes cluster.
  The operator is tested against Kubernetes 1.36.2, the `ENVTEST_K8S_VERSION` in `Taskfile.yaml`.
  Older versions are not claimed.
- The manager image `ghcr.io/ostendorf-cloud/valkey-operator`.
  The chart value `image.tag` defaults to the chart `appVersion`.
- Optional: cert-manager, for `spec.tls.issuerRef`.
- Optional: the Prometheus operator CRDs, for `spec.metrics.serviceMonitor`.

The operator never installs cert-manager or the Prometheus operator.
When a spec asks for one and its CRD is missing, the operator reports it in the status.
It does not fail the reconcile.
The reason is `CustomResourceDefinitionMissing`, see [monitoring](monitoring.md).

## Install the chart

```sh
helm install valkey-operator charts/valkey-operator --namespace valkey-operator --create-namespace
```

The chart renders no namespace.
The release decides it.

The chart values are not repeated here.
Read the table in [the chart README](../charts/valkey-operator/README.md).

## What the chart deploys

- The manager `Deployment`, with leader election on.
- A service account.
- A `ClusterRole` and `ClusterRoleBinding` for the manager.
- A namespaced `Role` and `RoleBinding` for the leader election lease and events.
- A metrics `Service`.
- The four CRDs.

## RBAC

The manager `ClusterRole` is generated from the Kubebuilder markers in `internal/controller`.
It covers these resources.

| API group | Resources |
| --- | --- |
| `valkey.ostendorf.cloud` | The four kinds, their `status` and their `finalizers` |
| `apps` | `statefulsets` |
| `batch` | `cronjobs`, `jobs` |
| `core` | `pods`, `secrets`, `services`, `configmaps` |
| `policy` | `poddisruptionbudgets` |
| `networking.k8s.io` | `networkpolicies` |
| `cert-manager.io` | `certificates` |
| `monitoring.coreos.com` | `servicemonitors` |
| `authentication.k8s.io` | `tokenreviews`, verb `create` |
| `authorization.k8s.io` | `subjectaccessreviews`, verb `create` |

The last two rows serve the authenticated metrics endpoint of the manager.
The chart ClusterRole carries the same rules.

The role is cluster wide.
The `--watch-namespaces` flag narrows the manager cache only.
It does not narrow the role.

## Manager flags

| Flag | Purpose | Default |
| --- | --- | --- |
| `--metrics-bind-address` | Address of the metrics endpoint, `0` disables it | `0` |
| `--metrics-secure` | Serve metrics over HTTPS with authentication | `true` |
| `--health-probe-bind-address` | Address of the health and readiness endpoints | `:8081` |
| `--leader-elect` | Elect a leader so one replica reconciles | `false` |
| `--watch-namespaces` | Comma separated namespaces, empty watches all | empty |
| `--log-level` | `debug`, `info`, `warn` or `error` | `info` |
| `--log-format` | `json` or `text` | `json` |

No flag is required.
The chart sets most of them through its values.

## Upgrade the chart

Helm installs the CRDs on install only.
It never updates a CRD on upgrade.
Apply the CRDs of the new chart version first.

```sh
kubectl apply --server-side -f charts/valkey-operator/crds
```

Then run `helm upgrade`.

## Next steps

- [Standalone quick start](quickstart-standalone.md)
- [Sentinel quick start](quickstart-sentinel.md)
- [Cluster quick start](quickstart-cluster.md)
- [Uninstall](uninstall.md)
