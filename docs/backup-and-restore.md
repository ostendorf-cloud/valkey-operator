# Backup and restore

The operator writes RDB snapshots to S3 compatible object storage on a schedule.
It restores a snapshot into a new instance.
The fields live under `spec.backup` and `spec.restore`.

## Enable backups

```yaml
spec:
  backup:
    enabled: true
    schedule: "0 2 * * *"
    retain: 7
    s3:
      bucket: valkey-backups
      region: eu-central-1
      prefix: orders
      credentialsSecretRef:
        name: valkey-s3
```

| Field | Default | Meaning |
| --- | --- | --- |
| `enabled` | `false` | Installs the backup CronJob. |
| `schedule` | `0 2 * * *` | Cron schedule. |
| `retain` | `7` | Snapshots to keep. The minimum is 1. |
| `s3.bucket` | none | Target bucket. |
| `s3.region` | unset | Region. Set it for AWS S3. |
| `s3.endpoint` | AWS S3 | Endpoint of an S3 compatible service. It must start with `https://`. |
| `s3.prefix` | none | Key prefix. Required when backups are on. |
| `s3.credentialsSecretRef.name` | none | A Secret with the keys `accessKeyId` and `secretAccessKey`. |
| `uploaderImage` | pinned aws CLI image | Image that provides the aws CLI. Set it for a mirror. |

The API server rejects a backup without `s3`, without a prefix and with a plain `http://` endpoint.
A snapshot holds the whole data set, so it must not travel in clear.

Create the credentials Secret in the instance namespace.

```sh
kubectl create secret generic valkey-s3 \
  --from-literal=accessKeyId=<access key id> \
  --from-literal=secretAccessKey=<secret access key>
```

## What a run does

The CronJob is named `<instance>-backup`.
A cluster gets one CronJob per shard, named `<instance>-backup-shard-<n>`.

1. The init container `dump` runs `valkey-cli --rdb`.
   It asks a member for a fresh snapshot over the network.
   The instance image provides `valkey-cli`.
   The dump uses TLS and the instance password when they are on.
   The member it asks depends on the kind.
   - Standalone and sentinel with more than one member: the `<instance>-replicas` Service,
     so the primary does not serve the sync on top of its write load.
   - Standalone and sentinel with one member: the client Service.
   - Cluster: the pod with the highest ordinal of each shard.
     That pod is a replica when the shard has one.
2. The container `upload` writes the file with the aws CLI.
   The key is `<prefix>/<UTC timestamp>.rdb`, such as `orders/20260101T020000Z.rdb`.
   A cluster shard writes under `<prefix>/shard-<n>/`.
   A missing or empty dump fails the job and nothing is uploaded.
3. After a successful upload only, the job prunes old snapshots down to `retain`.
   Only timestamped keys directly under the schedule prefix count.
   Named snapshots, shard sub prefixes and foreign objects are never pruned.

A failing backup never deletes the last good snapshot.
The CronJob forbids concurrent runs and keeps three successful and three failed Jobs.

## Request a snapshot now

Set the annotation `valkey.ostendorf.cloud/snapshot` to a new value.
The value must be a DNS label of at most 16 characters:
lower case letters, digits and dashes, starting and ending with a letter or digit.
A Unix timestamp fits.
Another value is refused with the reason `InvalidSpec`.

```sh
kubectl annotate valkeystandalone valkeystandalone-sample \
  valkey.ostendorf.cloud/snapshot="$(date +%s)"
```

- The operator takes one snapshot per value.
  To snapshot again, set a new value.
- The Job is named `<instance>-snapshot-<value>`.
  A cluster gets one Job per shard, named `<instance>-snapshot-shard-<n>-<value>`.
- The key is `<prefix>/snapshot-<value>.rdb`, and `<prefix>/shard-<n>/snapshot-<value>.rdb` for a shard.
  Retention never prunes it.
- It requires `spec.backup.enabled: true`.
- The Job prunes timestamped snapshots to `retain` after it uploads, like a scheduled run.

## Read the backup status

- The condition `BackupReady` is `True` when the schedules are applied.
  Its message names the number of schedules and a requested snapshot.
- `status.backup.lastSuccessTime` is the last successful CronJob run.
  For a cluster it is the oldest of the shard times.
  It stays empty until every shard schedule has succeeded once.
- `status.backup.lastFailureMessage` is set for a `ValkeyCluster` only.
  It names the shard schedules without a successful run yet.

```sh
kubectl get valkeystandalone valkeystandalone-sample -o jsonpath='{.status.backup}'
kubectl get cronjob,job -l app.kubernetes.io/instance=valkeystandalone-sample
```

## Restore into a new instance

Set `spec.restore` on a new resource.
`snapshotKey` is relative to `s3.prefix`.

```yaml
spec:
  persistence:
    enabled: true
    size: 10Gi
  restore:
    snapshotKey: 20260101T020000Z.rdb
    s3:
      bucket: valkey-backups
      region: eu-central-1
      prefix: orders
      credentialsSecretRef:
        name: valkey-s3
```

A named snapshot restores with its own key, `snapshot-<value>.rdb`.

How it works:

- The init container is named `restore`.
  It downloads the snapshot into the data directory before Valkey starts.
- Only the member with ordinal 0 restores.
  The other members start empty and sync from it.
- The init container does nothing when the data directory holds anything.
  A restart never overwrites live data.
- With `persistence.enabled` and `persistence.appendOnly`, the snapshot is placed as the base file
  of an append only manifest.
  Otherwise it becomes `dump.rdb`.
- The init container stays in the pod template after the restore.
  Removing `spec.restore` later changes the template and rolls every member.

See [persistence](persistence.md).

## Limits

- A `ValkeyCluster` restore gives every shard the same `snapshotKey`.
  The first pod of each shard downloads that one object.
  Backups write one snapshot per shard, under `<prefix>/shard-<n>/`.
  The code has no per shard key.
  The code does not settle how one snapshot maps onto the slots of several shards.
  See [limits](limits.md).
- `status.backup.lastSnapshotKey` exists in the API.
  The operator does not fill it today.
