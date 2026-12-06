# Monitoring

This page covers the metrics exporter, the `ServiceMonitor` and the status conditions.

## Instance metrics

`spec.metrics.enabled: true` adds an exporter sidecar to every member.
The sidecar is `redis_exporter`.
Its container is named `metrics`, and it serves `/metrics` on port `9121`.

| Field | Default | Meaning |
| --- | --- | --- |
| `enabled` | `false` | Adds the exporter sidecar. |
| `image` | pinned `redis_exporter` | Exporter image. Set it for a mirror or a private registry. |
| `serviceMonitor` | `false` | Creates a `ServiceMonitor`. Needs the Prometheus operator CRDs. |
| `resources` | none | Resources of the sidecar. |

```yaml
spec:
  metrics:
    enabled: true
    serviceMonitor: true
```

With metrics on, the operator creates a headless Service `<instance>-metrics`.
It resolves to every member and exposes only the port named `metrics`.
The client Services never carry that port.

With `serviceMonitor: true`, the operator creates a `ServiceMonitor` named `<instance>`.

- It selects the metrics Service by the label `valkey.ostendorf.cloud/service=metrics`.
- It scrapes `/metrics` on the `metrics` port every 30 seconds.
- It copies the pod labels instance, component, role and shard onto each series.

When the Prometheus operator CRDs are missing, the operator does not fail.
It sets the condition `MetricsReady` to `False` with the reason `CustomResourceDefinitionMissing`.

With `spec.networkPolicy.enabled`, the exporter port accepts only the namespaces that match
`spec.networkPolicy.monitoringNamespaceSelector`.
See [security](security.md).

## Operator metrics

The manager serves its own metrics.
The chart enables them on port `8443` over HTTPS by default.
See [the chart README](../charts/valkey-operator/README.md) for the values.

## Conditions

Read the conditions of any kind.

```sh
kubectl get valkeystandalone <name> -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}: {.message}{"\n"}{end}'
```

| Condition | Meaning |
| --- | --- |
| `Ready` | The summary. `True` only when every phase that matters succeeded. |
| `Configured` | The rendered configuration is applied. |
| `TLSReady` | The certificate was requested from cert-manager. |
| `MetricsReady` | The `ServiceMonitor` is applied. |
| `BackupReady` | The backup schedules are applied. |
| `UpgradeComplete` | Every member runs the current revision. |

A `ValkeyUser` reports `Ready` only.
Each condition records `observedGeneration`.
The transition time moves only when the status changes.

The status is for display.
The operator reads the members and not the status to decide what to do.

## Ready reasons

| Reason | Applies to | Meaning and action |
| --- | --- | --- |
| `Reconciled` | All | `Ready` is `True`. Nothing to do. |
| `Progressing` | All | The operator is converging. Wait. Examples: a certificate is not issued yet, slots are being assigned or moved, or a user target has no password Secret yet. |
| `WaitingForMembers` | All | Not every member is ready. The message gives the count. A sentinel instance adds the check that holds `Ready` back after `held back by`, for example members that did not answer, replicas out of sync, a missing sentinel quorum, sentinels that name another primary than the members, or a rollout in progress. Check the pods and their events. |
| `MembersUnreachable` | All | A member did not answer. Check the pod, its network policy and its TLS settings. |
| `SplitPrimary` | Standalone, sentinel | Two members hold data and claim the primary role. The operator reports it and changes nothing. A person decides which member keeps its data. |
| `SentinelDisagrees` | Sentinel | A handover cannot happen safely. The sentinels watch another member than the rollout targets, or too few are up. |
| `SlotsIncomplete` | Cluster | The cluster has slots that nobody serves. The operator does not claim them, because their keys may still exist on a member that is gone. After a scale in with `allowDataLossOnScaleIn`, the message can end with `waiting for fail on` and node ids. Valkey sets `fail` only with a majority of the slot owning primaries, see [Scale in](quickstart-cluster.md#a-scale-in-that-loses-the-majority-of-primaries). |
| `ReshardPending` | Cluster | A shard count change waits for approval under `reshardPolicy: Manual`. Set the annotation `valkey.ostendorf.cloud/approve-shards` to the new count. |
| `ScaleInBlocked` | Cluster | A shard due for removal cannot drain its slots. `allowDataLossOnScaleIn: true` removes it and drops keys. |
| `DowngradeRefused` | All instances | `spec.version` is older than a running member. Set a version that is not lower. |
| `InvalidSpec` | All | The spec is refused. Edit the resource. Retrying changes nothing. |
| `CustomResourceDefinitionMissing` | Optional conditions | cert-manager or the Prometheus operator is not installed. Install it, or turn the field off. |
| `ApplyFailed` | All | Any other error while applying an object or reading a Secret. The message carries the error. |
| `TargetNotFound` | `ValkeyUser` | The `targetRef` names nothing. Create the target. |
| `UsernameConflict` | `ValkeyUser` | Another `ValkeyUser` manages the same username on that target. |
| `Upgrading` | `UpgradeComplete` | Members still run the previous revision. The message names what blocks the next step. |

Two reasons are defined and no code path sets them in this version.

- `QuorumLost`
- `BackupFailed`

The condition type `PersistenceReady` is defined in the API as well.
No code path sets it, so it never appears in the conditions.

A failing backup shows in the CronJob and its Jobs.
Read them with `kubectl get cronjob,job`.

## Requeue timing

An instance that is converging looks again after 5 seconds.
A settled instance looks again after 30 seconds.
A failover that Kubernetes does not see reaches the status within that time.
