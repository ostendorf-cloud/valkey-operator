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

1. The `dump` container runs `valkey-cli --rdb` against a member.
   It asks the member for a fresh snapshot over the network.
   It prefers a replica, so the primary does not serve the sync on top of its write load.
   The image is the instance image and must provide a shell.
   The dump uses TLS and the instance password when they are on.
2. The `upload` container writes the file with the aws CLI.
   The key is `<prefix>/<UTC timestamp>.rdb`, such as `orders/20260101T020000Z.rdb`.
   A cluster shard writes under `<prefix>/shard-<n>/`.
   An empty dump is never uploaded.
3. After a successful upload only, the job prunes old snapshots down to `retain`.
   Only timestamped keys directly under the schedule prefix count.
   Named snapshots, shard sub prefixes and foreign objects are never pruned.

A failing backup never deletes the last good snapshot.

## Request a snapshot now

Set the annotation `valkey.ostendorf.cloud/snapshot` to a new value.
The value must be a DNS label of at most 16 characters.
A Unix timestamp fits.

```sh
kubectl annotate valkeystandalone valkeystandalone-sample \
  valkey.ostendorf.cloud/snapshot="$(date +%s)"
```

- The operator takes one snapshot per value.
  To snapshot again, set a new value.
- The Job is named `<instance>-snapshot-<value>`.
- The key is `<prefix>/snapshot-<value>.rdb`.
  Retention never prunes it.
- It requires `spec.backup.enabled: true`.

## Read the backup status

- The condition `BackupReady` is `True` when the schedules are applied.
- `status.backup.lastSuccessTime` is the last successful CronJob run.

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

- An init container downloads the snapshot into the data directory before Valkey starts.
- Only the first member, ordinal 0, restores.
  The other members start empty and sync from it.
- The init container does nothing when the data directory holds anything.
  A restart never overwrites live data.
  Restore only seeds an empty volume.
- With the append only file on, the snapshot is placed as the base file of an append only manifest.
  With it off, it becomes `dump.rdb`.
- The init container stays in the pod template after the restore.
  Leave `spec.restore` in place.
  Removing it rolls every member for no gain.
- Without persistence, the data directory is empty after every reschedule.
  The restore then runs again on each fresh pod.

Use persistence for a restore that you want to happen once.
See [persistence](persistence.md).

## Limits

- Restore for `ValkeyCluster` is not described here.
  The code builds one snapshot per shard, and the restore key and the shard layout are not settled.
  See [limits](limits.md).
- `status.backup.lastSnapshotKey` and `lastFailureMessage` exist in the API.
  The operator does not fill them today.
