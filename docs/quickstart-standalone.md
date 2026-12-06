# Quick start: standalone

A `ValkeyStandalone` is one primary and zero to sixteen read replicas.
Use it when one node holds the data set.
The operator promotes a replica when no member holds the primary role.
Use [sentinel](quickstart-sentinel.md) when sentinels should own the failover.

## Create the instance

The sample runs Valkey 9.1 as a cache with one replica and a 512Mi memory limit.
It has no volume, and a full instance evicts keys instead of rejecting writes.

```sh
kubectl apply -f config/samples/valkey_v1alpha1_valkeystandalone.yaml
kubectl wait --for=condition=Ready valkeystandalone/valkeystandalone-sample --timeout=300s
```

## Read the status

```sh
kubectl get valkeystandalone valkeystandalone-sample
kubectl get valkeystandalone valkeystandalone-sample -o jsonpath='{.status.primary}'
```

The short name is `vks`.

| Status field | Meaning |
| --- | --- |
| `status.primary` | The pod that holds the primary role |
| `status.readyReplicas` | Read replicas in sync with the primary |
| `status.authSecretName` | The Secret that holds the password |
| `status.persistent` | Whether the members use a volume |
| `status.members` | Each member with its role, version and readiness |
| `status.conditions` | `Ready` and the other conditions, see [monitoring](monitoring.md) |

The status is for display.
The operator reads the members, not the status, to decide what to do.

## What the operator created

For an instance named `valkeystandalone-sample`:

| Object | Name | Purpose |
| --- | --- | --- |
| `StatefulSet` | `valkeystandalone-sample` | The members. Pods are `valkeystandalone-sample-0` and up. |
| `Service` | `valkeystandalone-sample` | The client Service. It selects the primary only. |
| `Service` | `valkeystandalone-sample-replicas` | Reads across the replicas. Exists while replicas exist. |
| `Service` | `valkeystandalone-sample-headless` | Stable DNS names for the members. |
| `Secret` | `valkeystandalone-sample-auth` | The generated password, key `password`. |
| `Secret` | `valkeystandalone-sample-config` | The rendered `valkey.conf`. |

The client Service port is `6379`, named `valkey`.
With TLS on, the Service also lists port `6380`, named `valkey-tls`.
See [TLS](tls.md).

The client Service selects the pod label `valkey.ostendorf.cloud/role=primary`.
The operator maintains that label.
A failover moves the endpoint without a change to the Service.

## Connect

Authentication is on by default.
Read the password from the Secret named in the status.
The command below puts it in a shell variable and prints nothing.

```sh
PASSWORD="$(kubectl get secret valkeystandalone-sample-auth -o jsonpath='{.data.password}' | base64 -d)"
```

Inside the cluster, point a client at `valkeystandalone-sample.<namespace>.svc:6379`.

From a workstation, forward the client Service and connect with `valkey-cli`.

```sh
kubectl port-forward service/valkeystandalone-sample 6379:6379
```

```sh
VALKEYCLI_AUTH="$PASSWORD" valkey-cli -p 6379 PING
```

The Valkey container in each pod is named `valkey`.
Use `kubectl exec -c valkey` to run a command in it.

## Next steps

- [Persistence](persistence.md)
- [Authentication](authentication.md)
- [TLS](tls.md)
- [Upgrades and failover](upgrades-and-failover.md)
