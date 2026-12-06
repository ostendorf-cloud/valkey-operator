# Limits

This page lists what the operator does not do and where its behaviour has bounds.

## API stability

- The API version is `v1alpha1`.
  It may change between 0.x releases.
- The group `valkey.ostendorf.cloud` and the four kinds are stable.

## Versions

- Valkey 8 and 9 only.
  The API server rejects other versions.
- A version downgrade is refused.
- Kubernetes: the test suite runs against 1.36.2.
  Older versions are not claimed.

## Sizes

| Setting | Range |
| --- | --- |
| `ValkeySentinel` members | 2 to 16, default 3 |
| `ValkeySentinel` sentinels | 1 to 9, default 3 |
| `ValkeyCluster` shards | 3 to 64 |
| `ValkeyCluster` replicas per shard | 0 to 5 |

## Not supported

- Volume resize.
  `spec.persistence.size` cannot change after creation.
- A read Service for `ValkeyCluster`.
  The client Service selects every member.
- A rollout under `OnDelete` without your action.
  You delete the pods.
- Automatic resolution of a split primary.
  The operator reports `SplitPrimary` and leaves the choice to you.
- Automatic reclaim of slots held by a member that is gone.
  The operator reports `SlotsIncomplete`.
- Volume deletion.
  Deleting an instance leaves its volume claims.
  See [uninstall](uninstall.md).
- A cluster domain other than `cluster.local` in generated certificates.
- Watching a user owned password Secret.
  The operator notices a change on its next pass, within about 30 seconds.

## Behaviour to know

- A password or configuration change restarts every member, one at a time.
- A lone member restarts with downtime.
- With TLS on, the plain port stays open until `requireClientCerts` is set.
- A restore runs on an empty data directory only.
- The `QuorumLost` and `BackupFailed` reasons are defined and no code path sets them.
  `status.backup.lastSnapshotKey` and `lastFailureMessage` stay empty.

## Not settled by the code

These points are open.
Check them in your cluster before you rely on them.

- How a running member picks up a renewed certificate.
- How a restore into a `ValkeyCluster` maps the snapshot onto the shards.
