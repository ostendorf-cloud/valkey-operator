# Upgrades and failover

This page covers rolling restarts, version changes and the failover behaviour of each kind.

## Supported versions

- The operator manages the Valkey 8 and 9 lines.
- `spec.version` takes `8.x`, `9.x` or a full `x.y.z`.
  The API server rejects anything else.
- The default image is `docker.io/valkey/valkey:<version>`.
  `spec.image` overrides it, including its tag.
- A floating tag can run different builds on different nodes.
  Pin `spec.image` by digest where every member must run the same build.

## How a rollout works

The member StatefulSets use `OnDelete`.
Kubernetes never restarts a member by itself.
`kubectl rollout restart` does nothing.
The operator deletes pods itself.

A pod runs the previous revision after any change to the pod template.
A new version, a new image, a changed resource limit, a changed `spec.config`
and a changed password all count.

Under `spec.upgradeStrategy: RollingFailover`, the default, each pass does one move.

1. The operator restarts a replica that runs the previous revision.
   It waits until every other member is in sync first.
2. When only the primary is left, the operator asks it to hand over.
   It uses the coordinated `FAILOVER` command, which waits for a replica to catch up.
3. The former primary is now a replica on the previous revision.
   The operator restarts it like any other replica.
4. A lone member has nobody to hand over to.
   The operator restarts it, and the downtime is inherent.

The operator never takes a member down while another is missing.
A rollout waits while members do not answer, while members disagree about the primary
and while a member is out of sync.
The `UpgradeComplete` condition then reads `False` with the reason `Upgrading`.
Its message gives the number of members on the previous revision and what blocks the next step.

Under `spec.upgradeStrategy: OnDelete`, the operator restarts nothing.
Delete the pods yourself, one at a time.

```sh
kubectl get pods -l app.kubernetes.io/instance=<instance>
kubectl delete pod <instance>-1
```

## Downgrades

The operator refuses a downgrade.
Valkey does not support an older binary on a newer data directory.
The `Ready` reason is `DowngradeRefused`.
A spec such as `9.1` names a series.
A member on `9.1.2` does not count as downgraded by it.
A spec that names a patch, such as `9.1.2`, is compared in full.

## Failover by kind

| Kind | Who fails over | Behaviour |
| --- | --- | --- |
| `ValkeyStandalone` | The operator | Promotes the replica with the highest replication offset when no member holds the primary role. |
| `ValkeySentinel` | The sentinels | A replica is promoted when enough sentinels agree the primary is down. |
| `ValkeyCluster` | Each shard | A shard elects a new primary on its own. |

### Standalone

- A new set starts with the lowest ordinal as primary.
- A member that holds nothing attaches to the primary.
- When two members hold data and both claim the primary role, the operator reports `SplitPrimary`.
  It removes the primary label from every pod, so the client Service selects none.
  It promotes, demotes and re-attaches no member until a person resolves the split.

### Sentinel

- Failover is the sentinels' decision.
  The operator does not promote behind their back.
- `spec.sentinel.quorum` sentinels must agree before a failover starts.
- A sentinel counts a member as down after `spec.sentinel.downAfterMilliseconds`, default 5000.
  One failover attempt is bounded by `spec.sentinel.failoverTimeoutMilliseconds`, default 60000.
- `status.lastFailoverTime` records the last promotion.
- During a rollout, the handover goes through the sentinels.
  When they watch another member than the rollout targets, or too few are up,
  the reason is `SentinelDisagrees`.
- The client Service follows the primary through the role label.
  The operator refreshes the label on every pass.

### Cluster

- A shard elects its own primary.
- The operator restarts one shard at a time, after slot moves have settled.
- A rollout never runs while slots migrate.

## Disruption budgets

With `spec.placement.podDisruptionBudget: true`, the default, the operator creates budgets.

- The member budget allows one unavailable member.
  It exists only with two or more members, because a single pod would block every drain.
  Its name is the instance name.
- The sentinel budget keeps `spec.sentinel.quorum` sentinels available.
  Its name is `<instance>-sentinel`.

## Placement

`spec.placement.antiAffinity` takes `Required`, `Preferred` or `None`.
The default is `Preferred` over the `kubernetes.io/hostname` topology key.
`spec.placement.topologyKey` changes the key.
`nodeSelector`, `tolerations` and `topologySpreadConstraints` pass through to the pods.
A spread constraint without a label selector gets the instance selector.

## Shutdown

The member pods have a termination grace period of 60 seconds.
The sentinel pods have 30 seconds.
