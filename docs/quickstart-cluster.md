# Quick start: cluster

A `ValkeyCluster` splits the keyspace into 16384 slots over several shards.
Each shard is one primary with its own replicas.
Choose it when the data set or the throughput exceeds one node.
Clients must speak the cluster protocol.

## Create the instance

The sample runs three shards with one replica each.
Each member has a 20Gi volume.
That is six Valkey pods.

```sh
kubectl apply -f config/samples/valkey_v1alpha1_valkeycluster.yaml
kubectl wait --for=condition=Ready valkeycluster/valkeycluster-sample --timeout=600s
```

`spec.shards` defaults to 3 and takes 3 to 64.
`spec.replicasPerShard` defaults to 1 and takes 0 to 5.

## Read the status

```sh
kubectl get valkeycluster valkeycluster-sample
```

The short name is `vkc`.
The columns show version, shards, slots, resharding, persistence and readiness.

| Status field | Meaning |
| --- | --- |
| `status.shards` | Per shard: index, primary pod, slot ranges and ready replicas |
| `status.slotsAssigned` | Slots currently served. Below 16384 means part of the keyspace is down. |
| `status.reshardInProgress` | True while slots move |
| `status.pendingShards` | A shard count change that waits for approval |
| `status.authSecretName` | The Secret that holds the password |
| `status.conditions` | `Ready` and the other conditions, see [monitoring](monitoring.md) |

## What the operator created

For an instance named `valkeycluster-sample`:

| Object | Name | Purpose |
| --- | --- | --- |
| `StatefulSet` | `valkeycluster-sample-shard-<n>` | One per shard. Pods are `valkeycluster-sample-shard-<n>-<m>`. |
| `Service` | `valkeycluster-sample` | The client Service. It selects every member. |
| `Service` | `valkeycluster-sample-headless` | Stable DNS names and the cluster bus port. |
| `Secret` | `valkeycluster-sample-auth` | The generated password, key `password`. |

The client Service port is `6379`, named `valkey`.
With TLS on, the Service also lists `6380`, named `valkey-tls`.
The cluster bus port is the client port plus 10000.
It is `16379`, or `16380` with TLS.
A cluster has no read Service, because a cluster aware client reaches every member.

## Connect

The client Service selects every member, so a cluster aware client can discover the topology.

```text
valkeycluster-sample.<namespace>.svc:6379
```

Read the password and connect through a port forward.
The `-c` flag makes `valkey-cli` follow redirects.
A redirect names a member address, which a port forward may not reach.
Run the client inside the cluster for a full test.

```sh
PASSWORD="$(kubectl get secret valkeycluster-sample-auth -o jsonpath='{.data.password}' | base64 -d)"
kubectl port-forward service/valkeycluster-sample 6379:6379
```

```sh
VALKEYCLI_AUTH="$PASSWORD" valkey-cli -c -p 6379 CLUSTER INFO
```

## Change the shard count

Edit `spec.shards`.
Under `reshardPolicy: Automatic`, the operator moves the slots on its own.
Raising the count moves slots onto the new shards.
Lowering it drains slots off the removed shards first.

Under `reshardPolicy: Manual`, the change waits.
The `Ready` reason is `ReshardPending`.
Approve it with an annotation that carries the new shard count.

```sh
kubectl annotate valkeycluster valkeycluster-sample valkey.ostendorf.cloud/approve-shards=4
```

A shard whose slots cannot be drained is not removed.
The reason is `ScaleInBlocked`.
Setting `spec.allowDataLossOnScaleIn: true` permits the removal and drops keys.

### A scale in that loses the majority of primaries

Valkey marks a node `fail` only when a majority of the primaries that own slots report it.
The majority is `size / 2 + 1`.
Primaries that are gone still count in `size`.
A scale in that removes more than half of the primaries leaves too few voters to reach it.
Six shards scaled in to three is an example.

The removed nodes then stay `fail?` and never turn `fail`.
The operator reclaims their slots only after a confirmed `fail`, so it waits.
The `Ready` reason is `SlotsIncomplete`.
The message ends with `waiting for fail on` and the ids of those nodes.
No keys are at risk while it waits.
The slots stay unserved.

#### Avoid it

Keep a majority of the slot owning primaries reachable while the removed ones go.
That means removing fewer than half of the shards in one change.

#### Cheaper option

Bring the removed primaries back so they vote again.
`fail` can then be confirmed, or the nodes answer and keep their slots.
No keys are lost.
This is not a documented Valkey repair.
It follows from the rule above.

#### Manual repair

The repair discards data.
The removed primaries held the keys of the unserved slots.
Those keys are lost.
The operator does not run this repair.
The owner of the data decides.

The steps:

1. Forget every removed node on every remaining member.
   Run it on all members within the 60 second ban, so gossip does not bring a node back.
2. Assign the freed slots to a remaining primary.

```sh
# For each removed node id and each remaining member.
valkey-cli -h <member> -p <port> CLUSTER FORGET <removed-node-id>

# On one remaining primary, for each unserved slot or range.
valkey-cli -h <primary> -p <port> CLUSTER ADDSLOTS <slot> [<slot> ...]
valkey-cli -h <primary> -p <port> CLUSTER ADDSLOTSRANGE <start-slot> <end-slot> [<start-slot> <end-slot> ...]
```

Add the TLS and authentication options your instance needs to every call.
`CLUSTER NODES` on a remaining member lists the removed node ids and the unserved slots.

Verified by reading Valkey 9.2.1, `src/cluster_legacy.c`:

- `CLUSTER FORGET` has no check for a failure flag.
  It refuses only the node itself and the own primary.
- `clusterDelNode()` unassigns every slot the forgotten node owned.
- `CLUSTER ADDSLOTS` refuses a slot that is still assigned, so it works only after the forget.
- `CLUSTER ADDSLOTS` and `CLUSTER ADDSLOTSRANGE` assign the slots to the member that receives the call.
  `ADDSLOTSRANGE` takes pairs of a start and an end slot.
- `clusterUpdateState()` rebuilds `size` from the nodes table, so a forgotten primary no longer counts.

Not tested end to end:

- No test ran on a live cluster.
- How the other members accept the new slot owner is not verified.
- Whether the config epochs settle is not verified.
- Whether forgetting on every member within the ban keeps gossip from adding the node back is not verified.
- `valkey-cli --cluster fix` for this case is not verified.
- Other Valkey versions than 9.2.1 are not verified.

Sources: `markNodeAsFailingIfNeeded()`, `clusterUpdateState()` and `clusterDelNode()` in
`src/cluster_legacy.c` of Valkey, and the cluster specification at
<https://valkey.io/topics/cluster-spec/>.

## Next steps

- [Upgrades and failover](upgrades-and-failover.md)
- [Backup and restore](backup-and-restore.md)
- [Limits](limits.md)
