# Upgrades and failover

This page covers rolling restarts, version changes and the failover behaviour of each kind.

## Supported versions

- The operator manages the Valkey 8 and 9 lines.
- `spec.version` must be `major.minor` or `major.minor.patch` with major 8 or 9, such as `9.1` or `9.1.2`.
  The API server rejects anything else.
- The default image is `docker.io/valkey/valkey:<version>`.
  `spec.image` overrides it, including its tag.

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
2. When only the primary is left, the operator has the role handed over.
   The command depends on the kind, see Failover by kind below.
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

| Kind | Who decides | Behaviour |
| --- | --- | --- |
| `ValkeyStandalone` | The operator | Promotes the replica with the highest replication offset when no member holds the primary role. A rollout hands over with the coordinated `FAILOVER` command. |
| `ValkeySentinel` | The sentinels | The operator promotes no member. A rollout asks a sentinel to fail over with `SENTINEL FAILOVER`. |
| `ValkeyCluster` | The cluster members | The operator leaves failovers to the members. A rollout runs `CLUSTER FAILOVER` on an in sync replica of the shard. |

### Standalone

- A new set starts with the lowest ordinal as primary.
- A member that holds nothing attaches to the primary.
- With `spec.persistence.appendOnly` on, a restarted member asks the other members first.
  It starts as a replica when exactly one of them is a live primary.
  A primary is live when it was promoted or when a replica synced from it since it started.
  With the append only file off, a restarted member starts as a primary.
- A restarted replica rejoins its primary.
  A rollout restarts the replicas first, so it does not split the set.
- A restarted primary waits when a replica still follows it.
  The operator promotes that replica, and the restarted member follows it.
  Writes the replica had not received are lost, as in any failover.
  The wait ends after 120 seconds.
  Without a promotion, for example while the operator is down, the member starts as a primary.
  The startup probe allows for the wait on top of the time to load the data.
- After a restart of every member, no member is live.
  Each one starts as a primary, and the operator reports `SplitPrimary`.
- During a reported `SplitPrimary`, a restarted member that is not live follows the live one.
  It discards its own writes. The operator itself still re-attaches no member.
- When two members hold data and both claim the primary role, the operator reports `SplitPrimary`.
  It removes the primary label from every pod, so the client Service selects none.
  It promotes, demotes and re-attaches no member until a person resolves the split.

### Sentinel

- Failover is the sentinels' decision.
  The operator does not promote behind their back, and it does not align replicas.
- `spec.sentinel.quorum` is how many sentinels must agree the primary is unreachable before a
  failover starts.
  The default is 2.
- `spec.sentinel.downAfterMilliseconds` is how long a member must be unreachable before a sentinel
  counts it as down.
  The default is 5000.
  `spec.sentinel.failoverTimeoutMilliseconds` bounds one failover attempt.
  The default is 60000.
- `status.lastFailoverTime` is set when the operator sees the primary change from one member to
  another.
- During a rollout, the handover goes through the sentinels.
  It does not run when fewer sentinels are ready than the quorum.
  It does not run when the sentinels name another member than the rollout targets.
  In both cases the error is `SentinelDisagrees`.
- The client Service follows the primary through the role label.
  The operator sets the label from what the members report.

### Cluster

- The operator forms the cluster and moves slots when the shard count changes.
  It leaves failovers to the cluster members.
- The rollout runs after the slots have settled, so no member restarts while a slot migrates.
- The operator rolls the shards in order and stops at the first shard that is not done.
  One shard rolls at a time.
- Inside a shard, the rules above apply.
  The handover needs a replica that follows the primary with its link up.
  A shard without one fails the handover with `MembersUnreachable`.

## Disruption budgets

With `spec.placement.podDisruptionBudget: true`, the default, the operator creates budgets.

- The member budget allows one unavailable member.
  It exists only with two or more members, because a single pod would block every drain.
  Its name is the instance name.
- The sentinel budget keeps `spec.sentinel.quorum` sentinels available.
  It exists only with two or more sentinels.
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
