# Persistence

Persistence decides whether data survives a pod reschedule.
The fields live under `spec.persistence`.

## Off by default

With `spec.persistence.enabled: false` the data directory is an `emptyDir`.
Every member starts empty after a reschedule.
That suits a pure cache.
It does not suit anything else.

`status.persistent` mirrors the setting.

## Turn it on

```yaml
spec:
  persistence:
    enabled: true
    size: 10Gi
    storageClassName: fast
```

| Field | Default | Meaning |
| --- | --- | --- |
| `enabled` | `false` | Gives every member a `PersistentVolumeClaim`. |
| `size` | none | Volume size per member. Required when `enabled` is true. |
| `storageClassName` | cluster default | Set it explicitly for anything that matters. |
| `accessModes` | `ReadWriteOnce` | Access modes of the claim. |
| `appendOnly` | `true` | Enables the append only file. Effective only while `enabled` is true. |
| `appendFsync` | `everysec` | AOF flush policy: `always`, `everysec` or `no`. |
| `snapshotRules` | none | RDB save points, each as `<seconds> <changes>`. |

The API server rejects `enabled: true` without `size`.

## Snapshot rules

The operator renders the save points into `valkey.conf`.
With no rules it renders `save ""`, which disables RDB snapshots.
That is safe only with `appendOnly` on.

```yaml
spec:
  persistence:
    enabled: true
    size: 10Gi
    snapshotRules:
      - "900 1"
      - "300 100"
```

## Resizing

Treat `size` as fixed once the instance has volumes.
The operator only renders the volume claim template.
It never patches or resizes an existing claim.
Kubernetes does not change a StatefulSet claim template in place.

## Memory

The operator sets `maxmemory` to 80 percent of the container memory limit.
Without a memory limit in `spec.resources` it sets no `maxmemory`.
The `spec.maxmemoryPolicy` applies only when `maxmemory` is set.
The default `noeviction` turns a full instance into write errors.
Choose an eviction policy such as `allkeys-lru` for a cache.

## Related

- [Backup and restore](backup-and-restore.md)
- [Limits](limits.md)
