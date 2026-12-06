# valkey-operator

A Kubernetes operator for Valkey.

## What it does

The operator runs Valkey on Kubernetes from custom resources.
It is for platform engineers who run Valkey in their own clusters.

The custom resources live in the API group `valkey.ostendorf.cloud`.
Only `ValkeyStandalone` has a controller. The other kinds have a CRD and no controller yet.

| Kind | State |
| --- | --- |
| `ValkeyStandalone` | Runs. One primary and optional replicas. |
| `ValkeySentinel` | CRD only. |
| `ValkeyCluster` | CRD only. |
| `ValkeyUser` | CRD only. |

For `ValkeyStandalone` the operator does the following:

- Creates the member StatefulSet and the Services.
- Points the client Service at the primary through a role label on the pods.
- Promotes the replica with the highest replication offset when no member is primary.
- Reports a split when two members hold data and both claim the primary role.
  It removes the primary label from every pod, so the client Service selects none.
  It promotes, demotes and re-attaches no member until a person resolves the split.
- Attaches a member that holds nothing to the primary, and picks the lowest ordinal as primary
  for a new set.
- By default rolls a version change one pod at a time and fails the primary over first.
  With `upgradeStrategy: OnDelete` the operator restarts nothing.

Supported Valkey versions are the 8 and 9 lines.
The CRD rejects any other `spec.version`, and `ValidateVersion` in `internal/valkey/image.go`
enforces the same range.

## Install

There is no release or container image yet.
The Helm chart in `charts/valkey-operator` deploys the manager and ships the CRDs.
Until an image is published, apply the CRDs and run the manager from a checkout against the
cluster in your kubeconfig:

```sh
kubectl apply -k config/crd
go run ./cmd/valkey-operator
```

## Use

Create a `ValkeyStandalone` from the sample:

```sh
kubectl apply -f config/samples/valkey_v1alpha1_valkeystandalone.yaml
kubectl get valkeystandalone
```

The sample runs Valkey 9.1 as a cache with one replica and a 512Mi memory limit.
Authentication is on by default. The operator generates a password Secret and reports its name
in `status.authSecretName`.
The `spec` fields are described in the CRDs under `config/crd/bases`.
Operations pages for install, quick starts, upgrades, backups and security live in [docs](docs/README.md).

## Configuration

The manager takes these flags.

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

## Images

- A floating Valkey tag in `spec.version` or `spec.image` can run different builds on different nodes.
  Pin `spec.image` by digest where every member must run the same build.

## Development

Install the pinned tools, then run every check:

```sh
mise install
task check
```

`task --list` shows the individual targets.
Every commit carries a DCO sign-off, use `git commit -s`.
Commits follow Conventional Commits, which decide the next version.
release-me owns the version, the changelog and the tag.
Never edit `CHANGELOG.md` by hand.

## License

Apache-2.0, see [LICENSE](LICENSE).
