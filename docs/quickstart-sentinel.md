# Quick start: sentinel

A `ValkeySentinel` is one primary with replicas and a quorum of sentinel processes.
The sentinels own the failover.
The data set still has to fit on one node.
Use [cluster](quickstart-cluster.md) when it does not.

## Create the instance

The sample runs three Valkey members and three sentinels with a quorum of two.
Each member has a 10Gi volume.

```sh
kubectl apply -f config/samples/valkey_v1alpha1_valkeysentinel.yaml
kubectl wait --for=condition=Ready valkeysentinel/valkeysentinel-sample --timeout=300s
```

Persistence needs a default storage class, or set `spec.persistence.storageClassName`.

## Read the status

```sh
kubectl get valkeysentinel valkeysentinel-sample -o yaml
```

The short name is `vksn`.

| Status field | Meaning |
| --- | --- |
| `status.primary` | The pod sentinel reports as primary |
| `status.readyReplicas` | Replicas in sync with that primary |
| `status.readySentinels` | Sentinels that currently answer |
| `status.quorumReachable` | Whether enough sentinels answer to start a failover |
| `status.lastFailoverTime` | When the operator last saw the primary change |
| `status.sentinelPrimaryAddress` | The primary address the sentinels report |
| `status.authSecretName` | The Secret that holds the password |
| `status.conditions` | `Ready` and the other conditions, see [monitoring](monitoring.md) |

`spec.replicas` is the total number of Valkey members, the primary included.
It defaults to 3 and takes 2 to 16.
`spec.sentinel.replicas` defaults to 3 and takes 1 to 9.
`spec.sentinel.quorum` defaults to 2 and must be a majority of the sentinels.

## What the operator created

For an instance named `valkeysentinel-sample`:

| Object | Name | Purpose |
| --- | --- | --- |
| `StatefulSet` | `valkeysentinel-sample` | The Valkey members. |
| `StatefulSet` | `valkeysentinel-sample-sentinel` | The sentinels. |
| `Service` | `valkeysentinel-sample` | The client Service. It selects the primary only. |
| `Service` | `valkeysentinel-sample-replicas` | Reads across the replicas. |
| `Service` | `valkeysentinel-sample-headless` | Stable DNS names for the members. |
| `Service` | `valkeysentinel-sample-sentinel` | Headless. One DNS name per sentinel. |
| `Secret` | `valkeysentinel-sample-auth` | The generated password, key `password`. |

The Services expose these ports.

| Port | Number | Service |
| --- | --- | --- |
| `valkey` | 6379 | The client Service |
| `valkey-tls` | 6380 | The client Service, with TLS on |
| `sentinel` | 26379 | The sentinel Service |
| `sentinel` | 26380 | The sentinel Service, with TLS on |

The sentinels monitor the primary under the group name `valkeysentinel-sample`.
The group name equals the instance name.

## Connect

Two ways work.

A plain client uses the client Service.
It always points at the current primary.

```text
valkeysentinel-sample.<namespace>.svc:6379
```

A sentinel aware client resolves the sentinel Service and asks for the group.

```text
valkeysentinel-sample-sentinel.<namespace>.svc:26379
```

Read the password and test the client Service through a port forward.

```sh
PASSWORD="$(kubectl get secret valkeysentinel-sample-auth -o jsonpath='{.data.password}' | base64 -d)"
kubectl port-forward service/valkeysentinel-sample 6379:6379
```

```sh
VALKEYCLI_AUTH="$PASSWORD" valkey-cli -p 6379 PING
```

## Next steps

- [Upgrades and failover](upgrades-and-failover.md)
- [Users](users.md)
- [Persistence](persistence.md)
