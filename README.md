# valkey-operator

A Kubernetes operator for Valkey.

Status: the code is being ported from an earlier version of this operator. There is no release yet.

## What it does

The operator runs Valkey on Kubernetes from custom resources.
It creates the workloads, publishes the primary through a Service, rolls version upgrades and
handles failover.
It is for platform engineers who run Valkey in their own clusters.

The custom resources live in the API group `valkey.ostendorf.cloud`:

| Kind | What it runs |
| --- | --- |
| `ValkeyStandalone` | One primary and optional replicas. The operator decides the primary. |
| `ValkeySentinel` | Data members and a sentinel StatefulSet. The sentinels decide the primary. |
| `ValkeyCluster` | Sharded cluster mode with replicas per shard. |
| `ValkeyUser` | An ACL account applied to every member of a target instance. |

The CRDs ship in the Helm chart.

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
